// SPDX-License-Identifier: AGPL-3.0-only

// Package auth decides who may use the panel and the API: the claim that
// makes the first owner, passkeys (WebAuthn), codes from an authenticator
// app (TOTP) with recovery codes, one-time sign-in links, and sessions.
//
// The design and its threat model are in docs/adr/0011-claim-and-sign-in.md
// and docs/security/sign-in.md. In brief:
//   - Only a claim link printed on the server can create the owner. It is
//     256 random bits, stored as a hash, works once, and expires in 24 h.
//     Spending it and creating the owner happen in one transaction, and the
//     schema allows one owner, so racing claims can't make two.
//   - Passkeys require user verification and are bound to the address
//     (relying party ID) they were made on: localhost, or the domain.
//   - Codes follow RFC 6238. Each works once, the secret is sealed at rest,
//     wrong codes slow down per account and per source, and ten wrong codes
//     in a row lock code sign-in until the owner unlocks it.
//   - A session is an opaque random token in an HttpOnly, SameSite=Strict
//     cookie, stored as a hash, bound to its address, with idle and
//     absolute limits.
//   - An API token is a 256-bit secret with a recognisable prefix, stored as
//     a hash, for scripts and the CLI. Its scope allows reads, or reads and
//     changes that can be undone; never destructive calls, nor managing
//     sign-in or tokens (docs/adr/0016-scoped-api-tokens.md).
//   - Every sign-in, failure, sign-out and change to how someone signs in is
//     in the audit log.
package auth

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/oidc"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// Lifetimes.
const (
	// ClaimLinkTTL is how long a claim link works.
	ClaimLinkTTL = 24 * time.Hour
	// SignInLinkTTL is how long a link from dockwell recover works.
	SignInLinkTTL = 15 * time.Minute
	// SessionIdle ends a session that has made no request for this long.
	SessionIdle = 12 * time.Hour
	// SessionMax ends every session this long after it signed in.
	SessionMax = 7 * 24 * time.Hour
	// ceremonyTTL is how long a passkey ceremony may take, Begin to Finish.
	ceremonyTTL = 5 * time.Minute
	// touchEvery limits how often a session's last-seen time is written.
	touchEvery = time.Minute
	// streamRecheck is how often an open stream checks its session again.
	streamRecheck = 30 * time.Second
	// pruneAfter is how long ended sessions are kept for the record.
	pruneAfter = 30 * 24 * time.Hour
)

const (
	tokenSize   = 32 // bytes of randomness in sessions and links: 256 bits
	handleSize  = 32 // bytes in a WebAuthn user handle
	maxNameLen  = 100
	maxEmailLen = 254
	rpName      = "Dockwell"
)

// Errors for callers to map to API codes. Their messages are written for
// the person reading them in the panel or the CLI.
var (
	ErrUnauthenticated = errors.New("this needs you to be signed in. Sign in, then try again")
	ErrClaimed         = errors.New("this install already has an owner. Sign in instead; if you lost your passkey, run dockwell recover on the server")
	// ErrClaimLinkRejected covers a wrong, spent, replaced or expired claim
	// link: one error for all of them gives a guesser nothing to learn.
	ErrClaimLinkRejected = errors.New("this claim link is invalid, already used, replaced by a newer one, or expired. Run dockwell claim on the server for a new link")
	// ErrSignInLinkRejected is the same for sign-in links.
	ErrSignInLinkRejected = errors.New("this sign-in link is invalid, already used, replaced by a newer one, or expired. Run dockwell recover on the server for a new link")
	ErrCeremonyExpired    = errors.New("this passkey request expired or was already used. Try again")
	ErrPasskeyRejected    = errors.New("that passkey isn't registered for this address, or it couldn't be verified. Try another passkey, or sign in with a code")
	ErrPasskeyCopied      = errors.New("that passkey reported a lower use count than before, which happens when a passkey is copied, so it no longer signs in. " +
		"Sign in another way and remove it under Profile and security")
	ErrPasskeyExists = errors.New("that passkey is already registered. Use it to sign in, or pick a different authenticator")
	ErrCodeRejected  = errors.New("that code didn't work. Check the email and the code, then try again")
	ErrCodeReused    = errors.New("that code was already used. Wait for the next one in your authenticator app")
	ErrCodesLocked   = fmt.Errorf("code sign-in is locked after %d wrong codes in a row. "+
		"Sign in with a passkey, a recovery code or a link from dockwell recover, then unlock it under Profile and security", lockAfter)
	ErrLastWayIn       = errors.New("that would leave you no way to sign in. Add another passkey or an authenticator app first")
	ErrNeedsHostname   = errors.New("passkeys and sign-in need a hostname, not an IP address. Open the panel at http://localhost instead, on the same port")
	ErrTooManyRequests = errors.New("too many requests from your address. Wait a minute, then try again")
	ErrNoTOTP          = errors.New("you don't sign in with an authenticator app yet. Set one up first")
	ErrNoPendingTOTP   = errors.New("no setup of an authenticator app is waiting in this session: it works for 10 minutes, in the session that began it. Start setting it up again")
	ErrTOTPSetupEnded  = errors.New("that was the last try: 5 wrong codes ended this setup of an authenticator app, and its key no longer works. Start setting it up again, which asks for your passkey")
	ErrTOTPMismatch    = errors.New("that code doesn't match the new secret. Check that your phone's clock is right, then enter the current code")
	// ErrInvalid wraps requests that are malformed: a bad email or name.
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound wraps a session or passkey the caller doesn't have.
	ErrNotFound = errors.New("not found")
)

// SlowDown is a wrong-code error that also says how long to wait.
type SlowDown struct {
	Wait time.Duration
}

func (e *SlowDown) Error() string {
	return fmt.Sprintf("too many wrong codes. Wait %s, then try again", human.Duration(e.RetryAfter()))
}

// RetryAfter is the wait rounded up to whole seconds, as a Retry-After
// header says it, so that waiting that long is always enough: 0.3 s is 1 s,
// never 0.
func (e *SlowDown) RetryAfter() time.Duration {
	if e.Wait <= 0 {
		return 0
	}
	return (e.Wait + time.Second - 1).Truncate(time.Second)
}

// Config configures a Service.
type Config struct {
	DB     *store.DB
	Key    *seal.Key
	Logger *slog.Logger
	Sites  Sites
	// ServerName returns the control server's name, shown in authenticator
	// apps. Optional.
	ServerName func() string
	// Now replaces the clock in tests.
	Now func() time.Time
	// AskWait is how long a step-up that was asked for has to come before it counts
	// as missed. Zero means StepUpTTL.
	AskWait time.Duration
	// AfterFunc starts that wait, calling f once it's over unless stop is called
	// first. Nil means time.AfterFunc; a test holds the waits, to end them itself.
	AfterFunc func(d time.Duration, f func()) (stop func() bool)
	// Recheck is how often an open stream, or what follows a session, checks it
	// again, for tests. Zero means 30 s.
	Recheck time.Duration
}

// Service is the control plane's authority over people.
type Service struct {
	db         *store.DB
	key        *seal.Key
	logger     *slog.Logger
	sites      Sites
	serverName func() string
	now        func() time.Time
	askWait    time.Duration

	ceremonies     *ceremonies
	relyingParties relyingParties
	sources        *failures // wrong codes by source address
	begins         *buckets  // unauthenticated ceremonies and links, by source
	streams        *streams
	unflagged      unflagged // passkeys seen to be copied, until the flag is stored
	refusals       *refusals // refused calls with each API token, or hook, since the last audit event
	hookSources    *buckets  // deliveries to each hook, by source
	hookFloods     *buckets  // deliveries from each source whose proofs didn't match
	hookBuckets    *buckets  // deliveries to each hook
	hookDecoy      []byte    // the key a delivery for a hook there isn't is checked with
	// hookDecoySealed is a secret sealed as a hook's is, which a delivery for a
	// hook there isn't opens, as one for a hook opens its own.
	hookDecoySealed []byte
	roleRefusals    *refusals      // calls refused for want of a role, by person or token and method
	stepUps         *stepUps       // proofs of a passkey confirming one action
	providers       providerSource // sign-in providers for the panel (ADR 0095)
	hookWriter      GitHookWriter
	deployRepoCheck DeployRepoCheck // validates deploy token repository reach & project ownership (ADR 0111)
	// recheck is how often an open stream checks its session again.
	recheck time.Duration
}

// DeployRepoCheck validates whether a deploy token for serviceID in projectID
// may bind to normalized HTTPS repository normRepo inside the token transaction
// (ADR 0111). isInstallAdmin is true when the caller holds an install-wide admin
// or owner role.
type DeployRepoCheck func(ctx context.Context, tx *store.Tx, serviceID, projectID, normRepo string, isInstallAdmin bool) error

// SetDeployRepoCheck sets the validator checked before creating or rebinding a
// deploy token's status repository.
func (s *Service) SetDeployRepoCheck(fn DeployRepoCheck) {
	s.deployRepoCheck = fn
}

// New returns a Service.
func New(cfg Config) (*Service, error) {
	if cfg.DB == nil || cfg.Key == nil || cfg.Logger == nil {
		return nil, errors.New("auth: Config needs DB, Key and Logger")
	}
	if cfg.Sites.Domain != "" {
		if err := ValidDomain(cfg.Sites.Domain); err != nil {
			return nil, err
		}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ServerName == nil {
		cfg.ServerName = func() string { return "" }
	}
	return &Service{
		db:           cfg.DB,
		key:          cfg.Key,
		logger:       cfg.Logger,
		sites:        cfg.Sites,
		serverName:   cfg.ServerName,
		now:          cfg.Now,
		askWait:      cmp.Or(cfg.AskWait, StepUpTTL),
		ceremonies:   newCeremonies(1024),
		sources:      newFailures(freeSourceFailures, 10_000),
		begins:       newBuckets(30, 2*time.Second, 10_000),
		streams:      newStreams(),
		refusals:     newRefusals(maxRefusalIDs),
		roleRefusals: newRefusals(maxRefusalIDs),
		// 30 deliveries a minute from one address, and 60 for one hook, with as
		// many at once (ADR 0046).
		hookSources:     newBuckets(30, 2*time.Second, 10_000),
		hookFloods:      newBuckets(60, time.Second, 10_000),
		hookBuckets:     newBuckets(60, time.Second, 10_000),
		hookDecoy:       decoyKey(),
		hookDecoySealed: cfg.Key.Seal(purposeHook("decoy"), decoyKey()),
		stepUps:         newStepUps(1024, cfg.AfterFunc),
		recheck:         cmp.Or(cfg.Recheck, streamRecheck),
	}, nil
}

// Sites says where the panel answers.
func (s *Service) Sites() Sites { return s.sites }

// Now is the time on the service's clock, which its expiries are on.
func (s *Service) Now() time.Time { return s.now() }

// Client is who is asking: the address they reached and where they are.
type Client struct {
	Site      Site
	Addr      string // the remote address, host:port
	UserAgent string
}

// CLIUserAgent starts the User-Agent of the dockwell CLI, which says so to
// have what it does recorded as from the CLI. See
// docs/adr/0019-a-cli-generated-from-the-schema.md.
const CLIUserAgent = "dockwell-cli/"

// Surface is where a call from this client with p comes from, as changes
// and the audit log record it: a session's from the panel, and an API
// token's from the CLI when the User-Agent says it is the CLI, or from the
// API otherwise. It is the one place that tells the CLI from the API. The
// surface is what a client says it is, for the timeline; who is held to
// account is the actor, p's, which the client can't choose.
func (c Client) Surface(p Principal) string {
	switch {
	case p.Hook != nil:
		return store.SurfacePush
	case p.Token == nil:
		return store.SurfacePanel
	case strings.HasPrefix(c.UserAgent, CLIUserAgent):
		return store.SurfaceCLI
	}
	return store.SurfaceAPI
}

// InstallName is what the install is called, as its settings have it, or "".
func (s *Service) InstallName(ctx context.Context) (string, error) {
	var name []byte
	err := s.db.View(ctx, func(tx *store.Tx) (err error) {
		name, err = tx.GetSetting(ctx, store.SettingInstallName)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	return string(name), err
}

// Claimed reports whether the install has an owner.
func (s *Service) Claimed(ctx context.Context) (bool, error) {
	var n int
	err := s.db.View(ctx, func(tx *store.Tx) (err error) {
		n, err = tx.CountUsers(ctx)
		return err
	})
	return n > 0, err
}

// Owner returns the install's owner, or store.ErrNotFound.
func (s *Service) Owner(ctx context.Context) (store.User, error) {
	var u store.User
	err := s.db.View(ctx, func(tx *store.Tx) (err error) {
		u, err = tx.Owner(ctx)
		return err
	})
	return u, err
}

// newToken returns a random token for a cookie or a link, and its hash.
func newToken() (string, []byte) {
	b := make([]byte, tokenSize)
	_, _ = rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	return token, hashToken(token)
}

// hashToken hashes a session or link token for storage. Tokens carry 256
// random bits, so a fast hash is enough: there is nothing to search.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// audit records an event in the audit log, from where its actor works: a
// session from the panel, and someone in a shell on the control server
// from the CLI (store.SurfaceOf). Someone else's account that it is about
// is its target, such as the person a sign-in link is for.
func (s *Service) audit(ctx context.Context, tx *store.Tx, actor, action, subject, detail string) error {
	return s.auditFrom(ctx, tx, actor, store.SurfaceOf(actor), action, subject, detail)
}

// auditFrom is audit for a call that says where it comes from, as one with
// an API token does: from the CLI or the API, as Client.Surface says.
func (s *Service) auditFrom(ctx context.Context, tx *store.Tx, actor, surface, action, subject, detail string) error {
	target := ""
	if strings.HasPrefix(subject, id.User+"_") && actor != "user:"+subject {
		target = subject
	}
	return s.record(ctx, tx, store.Event{Actor: actor, Surface: surface, Action: action, Subject: subject, Target: target, Detail: detail})
}

// auditOn records an event that acted on target, such as the API token or
// passkey made or removed, from where its actor works.
func (s *Service) auditOn(ctx context.Context, tx *store.Tx, actor, action, subject, target, detail string) error {
	return s.record(ctx, tx, store.Event{Actor: actor, Surface: store.SurfaceOf(actor), Action: action, Subject: subject, Target: target, Detail: detail})
}

// record appends e to the audit log, now.
func (s *Service) record(ctx context.Context, tx *store.Tx, e store.Event) error {
	e.ID, e.At = id.New(id.Event), s.now()
	return tx.RecordEvent(ctx, e)
}

// normalizeEmail lowercases and trims an email and checks its shape.
func normalizeEmail(email string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(email))
	at := strings.LastIndexByte(e, '@')
	if len(e) > maxEmailLen || at < 1 || at == len(e)-1 || strings.ContainsAny(e, " \t\r\n<>\"") ||
		!utf8.ValidString(e) || strings.IndexFunc(e, unicode.IsControl) >= 0 || strings.IndexFunc(e, invisible) >= 0 {
		return "", fmt.Errorf("%w: enter an email address, such as mira@acme.dev", ErrInvalid)
	}
	return e, nil
}

// normalizeName is a name as it's kept: in NFKC, without what prints as nothing or
// reorders the text around it, its words one space apart (#801's review, M1).
func normalizeName(name string) (string, error) {
	n := strings.Join(strings.Fields(withoutInvisible(cleanText(name))), " ")
	if n == "" || len([]rune(n)) > maxNameLen {
		return "", fmt.Errorf("%w: enter your name, up to %d characters", ErrInvalid, maxNameLen)
	}
	return n, nil
}

// relyingParty returns the WebAuthn configuration for a site: passkeys made
// or used here belong to its RP ID, and responses must come from its origin.
// Each site's is made once and kept.
func (s *Service) relyingParty(site Site) (*webauthn.WebAuthn, error) {
	if !site.CanSignIn() {
		return nil, ErrNeedsHostname
	}
	return s.relyingParties.get(site)
}

// maxRelyingParties bounds the relying parties kept. A site is the domain,
// or localhost on the port a tunnel uses, so there are a few at most; the
// bound keeps requests for many ports from growing memory.
const maxRelyingParties = 16

// relyingParties keeps each site's WebAuthn configuration, which is safe
// for concurrent use, so a ceremony doesn't build and validate a new one.
type relyingParties struct {
	mu sync.Mutex
	m  map[Site]*webauthn.WebAuthn
}

func (r *relyingParties) get(site Site) (*webauthn.WebAuthn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rp, ok := r.m[site]; ok {
		return rp, nil
	}
	rp, err := newRelyingParty(site)
	if err != nil {
		return nil, err
	}
	if r.m == nil {
		r.m = map[Site]*webauthn.WebAuthn{}
	}
	for k := range r.m {
		if len(r.m) < maxRelyingParties {
			break
		}
		delete(r.m, k)
	}
	r.m[site] = rp
	return rp, nil
}

func newRelyingParty(site Site) (*webauthn.WebAuthn, error) {
	timeout := webauthn.TimeoutConfig{Enforce: true, Timeout: ceremonyTTL, TimeoutUVD: ceremonyTTL}
	return webauthn.New(&webauthn.Config{
		RPID:                  site.RPID,
		RPDisplayName:         rpName,
		RPOrigins:             []string{site.Origin},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{Login: timeout, Registration: timeout},
	})
}

// waUser adapts a user and some of their passkeys to webauthn.User.
type waUser struct {
	user        store.User
	credentials []webauthn.Credential
}

func (u *waUser) WebAuthnID() []byte                         { return u.user.WebAuthnHandle }
func (u *waUser) WebAuthnName() string                       { return u.user.Email }
func (u *waUser) WebAuthnDisplayName() string                { return u.user.Name }
func (u *waUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

// ceremony is a passkey ceremony between Begin and Finish.
type ceremony struct {
	kind    ceremonyKind
	site    Site
	session webauthn.SessionData
	expires time.Time
	// The user it is for: the owner-to-be for a claim, the signed-in user
	// when adding a passkey. Unset for a sign-in.
	user store.User
	// claimHash is the claim link's token hash.
	claimHash []byte
	// What a step-up confirms: in which session, which action, on what.
	// Adding a passkey is bound to its session too.
	sessionID string
	action    StepUpAction
	target    string
	// confirmed says, for the audit log, what confirmed adding a passkey.
	confirmed string
	// fresh says a sign-in just now confirmed adding a passkey, with no
	// step-up, which finishing checks again (freshSignIn).
	fresh bool
	// A sign-in with a provider, or linking an account there (ADR 0095): the
	// provider, its issuer as it began, and what the provider's way back is
	// checked against. Linking has user and sessionID set.
	provider, issuer string
	begun            oidc.Begun
}

type ceremonyKind int

const (
	ceremonyClaim ceremonyKind = iota + 1
	ceremonySignIn
	ceremonyAddPasskey
	ceremonyStepUp
	ceremonyInvite
	ceremonyProvider
)

// ceremonies holds ceremonies in memory, at most max of them. They are
// short-lived and single-use; a restart cancels any in flight, and the
// browser simply starts again.
type ceremonies struct {
	mu  sync.Mutex
	max int
	m   map[string]*ceremony
}

func newCeremonies(maxCeremonies int) *ceremonies {
	return &ceremonies{max: maxCeremonies, m: map[string]*ceremony{}}
}

func (c *ceremonies) put(cer *ceremony, now time.Time) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	key := base64.RawURLEncoding.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= c.max {
		var oldest string
		for k, v := range c.m {
			if now.After(v.expires) {
				delete(c.m, k)
			} else if oldest == "" || v.expires.Before(c.m[oldest].expires) {
				oldest = k
			}
		}
		if len(c.m) >= c.max {
			delete(c.m, oldest)
		}
	}
	c.m[key] = cer
	return key
}

// take removes and returns a ceremony of the given kind. It works once,
// whatever the outcome of the Finish that follows.
func (c *ceremonies) take(key string, kind ceremonyKind, now time.Time) (*ceremony, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cer, ok := c.m[key]
	if !ok {
		return nil, ErrCeremonyExpired
	}
	delete(c.m, key)
	if cer.kind != kind || now.After(cer.expires) {
		return nil, ErrCeremonyExpired
	}
	return cer, nil
}
