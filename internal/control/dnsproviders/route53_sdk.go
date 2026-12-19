// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"

	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// SDK retries would spend requests outside the gate. Give each operation a
// single-use permit, and keep its lane through SDK error deserialization.
type awsPermit struct {
	send        Doer
	headers     func(http.Header) error
	retryHeader http.Header
}
type awsTransport struct{}

func (awsTransport) Do(r *http.Request) (*http.Response, error) {
	p, ok := r.Context().Value(gateMark{}).(*awsPermit)
	if !ok || p.send == nil {
		return nil, errUngated
	}
	send := p.send
	p.send = nil
	res, err := send.Do(r)
	if err == nil {
		p.retryHeader = res.Header
	}
	if err == nil && res.StatusCode == http.StatusTooManyRequests {
		if err = p.headers(res.Header); err != nil {
			_ = res.Body.Close()
			return nil, err
		}
	}
	return res, err
}

func awsCode(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

type awsLane struct {
	gate
	cache *route53Cache
}

func awsCall[I, O, T any](ctx context.Context, g *awsLane, call func(context.Context, *I, ...func(*T)) (*O, error), in *I) (*O, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, scopes, err := g.enter(ctx, request{})
	if err != nil {
		return nil, err
	}
	defer release()
	var hold error
	refused := func(h http.Header) error {
		after := g.cache.backoff(g.meter.lane, true)
		if h.Get("Retry-After") != "" {
			after = retryAfter(h)
		}
		hold = g.budget.Refused(ctx, scopes, after)
		if hold == nil {
			hold = &BudgetError{Provider: g.display, Until: g.budget.now().Add(after), Refused: true}
		}
		return hold
	}
	permit := &awsPermit{send: g.http.client, headers: refused}
	out, err := call(context.WithValue(ctx, gateMark{}, permit), in)
	if hold != nil {
		return nil, hold
	}
	switch awsCode(err) {
	case "Throttling", "ThrottlingException", "RequestLimitExceeded":
		return nil, refused(permit.retryHeader)
	case "InvalidClientTokenId", "SignatureDoesNotMatch", "InvalidAccessKeyId", "ExpiredToken":
		return nil, fmt.Errorf("AWS refused the access key. Check the access key ID and secret access key: %w", ErrBadToken)
	}
	if err == nil {
		g.cache.backoff(g.meter.lane, false)
	}
	return out, err
}

func (cache *route53Cache) lane(b *Budget, client Doer, scope string) awsLane {
	plan := func(context.Context, *store.Tx, Share, string, request) ([]store.QuotaLimit, []string, error) {
		window := limit(scope, route53AccountClass, "second", time.Second, route53PerSecond)
		if strings.HasPrefix(scope, "sts:") {
			// STS has its own limits. Its requests never spend Route 53's
			// account window, including the wildcard bound after a restore.
			window.Also = nil
		}
		return []store.QuotaLimit{window}, []string{scope}, nil
	}
	return awsLane{cache: cache, gate: gate{http: rest{client: client}, budget: b, share: ShareOther, display: "Route 53", meter: meter{lane: scope, plan: plan}}}
}

// RootKeyError lets an admin see which principal was refused, without
// exposing any credential or sending even a read to Route 53.
type RootKeyError struct{ Principal string }

func (e *RootKeyError) Error() string {
	return e.Principal + ": " + MakesTokensReason(dnsprovider.Route53)
}
func (*RootKeyError) Unwrap() error { return ErrBadToken }

// NewRoute53 authenticates a fixed key before opening the account's lane.
func NewRoute53(ctx context.Context, c Credentials, e Endpoint, b *Budget) (*Route53, error) {
	return new(route53Cache).open(ctx, c, e, b, false)
}

func (cache *route53Cache) open(ctx context.Context, c Credentials, e Endpoint, b *Budget, check bool) (*Route53, error) {
	if b == nil {
		b = &Budget{}
	}
	k := c.Spec.GetRoute53()
	if k.GetAccessKeyId() == "" || k.GetSecretAccessKey() == "" {
		return nil, errors.New("enter an IAM user's access key ID and secret access key")
	}
	if isTestProcess() && e.Base == "" {
		return nil, errors.New("a Route 53 test needs a local endpoint")
	}
	if e.Client == nil {
		e.Client = netguard.Client(netguard.Options{MaxBody: 8 << 20, Timeout: 15 * time.Second})
	}
	creds := aws.Credentials{AccessKeyID: k.AccessKeyId, SecretAccessKey: k.SecretAccessKey}
	cfg := aws.Config{
		Region:      "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil }),
		HTTPClient:  awsTransport{},
		Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
		APIOptions: []func(*middleware.Stack) error{func(s *middleware.Stack) error {
			// Neither Lambda tracing nor execution-environment metadata belongs on
			// the request. Remove both before the SDK builds and signs it.
			for _, id := range []string{"RecursionDetection", "UserAgent"} {
				if _, err := s.Build.Remove(id); err != nil {
					return err
				}
			}
			return nil
		}},
	}
	if e.Base != "" {
		cfg.BaseEndpoint = aws.String(e.Base)
	}
	// NewFromConfig checks AWS_ENDPOINT_URL even with a BaseEndpoint. Pass
	// only our explicit configuration to the service constructors.
	fp := dnsprovider.CredentialFingerprint(c.Spec)
	entry := cache.identity(fp)
	// Serialize cold starts for this key only. The admin check always
	// asks STS again and starts with fresh delegation evidence.
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if check || entry.arn == "" {
		if err := cache.identify(ctx, entry, fp, cfg, e, b); err != nil {
			if errors.Is(err, ErrBadToken) {
				entry.arn, entry.account, entry.zones = "", "", nil
			}
			return nil, err
		}
	}
	client := route53.New(route53.Options{Region: cfg.Region, Credentials: cfg.Credentials, HTTPClient: cfg.HTTPClient, BaseEndpoint: cfg.BaseEndpoint, Retryer: cfg.Retryer(), APIOptions: cfg.APIOptions})
	return &Route53{api: client, entry: entry, g: cache.lane(b, e.Client, route53AccountClass+entry.account), ids: k.HostedZoneIds, names: c.Spec.Zones, principal: entry.arn, probeName: probeLabel}, nil
}

func (cache *route53Cache) identify(ctx context.Context, entry *route53Identity, fp string, cfg aws.Config, e Endpoint, b *Budget) error {
	identity := sts.New(sts.Options{Region: cfg.Region, Credentials: cfg.Credentials, HTTPClient: cfg.HTTPClient, BaseEndpoint: cfg.BaseEndpoint, Retryer: cfg.Retryer(), APIOptions: cfg.APIOptions})
	bootstrap := cache.lane(b, e.Client, "sts:identity:"+fp)
	who, err := awsCall(ctx, &bootstrap, identity.GetCallerIdentity, &sts.GetCallerIdentityInput{})
	if err != nil {
		return fmt.Errorf("AWS couldn't confirm the IAM user: %w", err)
	}
	arn, account := aws.ToString(who.Arn), aws.ToString(who.Account)
	if account == "" || !strings.HasPrefix(arn, "arn:aws:iam::"+account+":") {
		return fmt.Errorf("AWS didn't identify an IAM user. Use an IAM user's access key: %w", ErrBadToken)
	}
	if strings.HasSuffix(arn, ":root") {
		return &RootKeyError{Principal: arn}
	}
	if !strings.HasPrefix(arn, "arn:aws:iam::"+account+":user/") {
		return fmt.Errorf("use an IAM user's access key: %w", ErrBadToken)
	}
	entry.arn, entry.account, entry.zones = arn, account, make(map[string]route53Delegation)
	return nil
}
