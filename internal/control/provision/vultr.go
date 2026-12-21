// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const vultrAPI = "https://api.vultr.com/v2"

// vultr is a client of Vultr's API v2 for instances, as Vultr's own Go client
// govultr describes it (read 2026-12-20). It reads only the key it's given,
// never the environment or vultr-cli's files (ADR 0146).
type vultr struct {
	key, base string
	client    http.Client
	interval  time.Duration
	budget    *vultrBudget
	// allow are the control server's ways out, which a key's API access control
	// must allow; a refusal from an address it doesn't names them.
	allow []string
}

func newVultr(key, base string, budget *vultrBudget, allow []string) *vultr {
	if base == "" {
		base = vultrAPI
	}
	return &vultr{
		key: key, base: strings.TrimSuffix(base, "/"), interval: time.Second, budget: budget, allow: allow,
		client: http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

// vultrBudget paces every request a control plane makes to Vultr: one each
// 500 ms. Vultr documents no limit; this is Dockwell's own choice.
type vultrBudget struct {
	mu   sync.Mutex
	next time.Time
	// spacing replaces the 500 ms between requests, for tests.
	spacing time.Duration
}

const (
	vultrSpacing = 500 * time.Millisecond
	vultrRetries = 3
	vultrMaxWait = 30 * time.Second
)

func (b *vultrBudget) wait(ctx context.Context) error {
	if b == nil {
		return ctx.Err()
	}
	b.mu.Lock()
	now := time.Now()
	at := b.next
	if at.Before(now) {
		at = now
	}
	b.next = at.Add(cmp.Or(b.spacing, vultrSpacing))
	b.mu.Unlock()
	if at.After(now) {
		return pause(ctx, at.Sub(now))
	}
	return ctx.Err()
}

// vultrCall says how a request may be sent.
type vultrCall struct {
	method, path string
	input        any
	// once is a create, sent once: only the refusals Vultr documents for it
	// made nothing, and anything else leaves it unknown.
	once bool
	// want is the one success status the call takes, such as a delete's 204.
	want int
}

// vultrCreateRefusals are the answers Vultr documents for a create as
// refusals, which made nothing (govultr, instance.go; Vultr's API reference).
var vultrCreateRefusals = []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}

// call sends one request. Its errors never carry Vultr's messages, bodies or
// transport errors, which may hold user data or the key, but the address a
// refusal names.
func (v *vultr) call(ctx context.Context, c vultrCall, output any) error {
	var encoded []byte
	if c.input != nil {
		var err error
		if encoded, err = json.Marshal(c.input); err != nil {
			return errors.New("could not encode the Vultr request")
		}
	}
	for tries, backoff := 0, v.interval; ; tries, backoff = tries+1, min(2*backoff, vultrMaxWait) {
		if err := v.budget.wait(ctx); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, c.method, v.base+c.path, bytes.NewReader(encoded))
		if err != nil {
			return errors.New("could not prepare the Vultr request")
		}
		req.Header.Set("Authorization", "Bearer "+v.key)
		if c.input != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := v.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("the Vultr API didn't answer. Check the control server's connection and try again")
		}
		// A read Vultr turns away for now is tried again; a create never is.
		if c.once || res.StatusCode != http.StatusTooManyRequests && res.StatusCode != http.StatusServiceUnavailable {
			return v.response(res, output, c)
		}
		_ = res.Body.Close()
		if tries == vultrRetries {
			return fmt.Errorf("the Vultr API answered HTTP %d each time. Try again in a minute", res.StatusCode)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Now().Add(backoff).After(deadline) {
			return fmt.Errorf("the Vultr API answered HTTP %d, and the wait to try again runs past this step's deadline. Try again in a minute", res.StatusCode)
		}
		if err := pause(ctx, backoff); err != nil {
			return err
		}
	}
}

var vultrRefusedFrom = regexp.MustCompile(`(?i)unauthorized ip address:?\s*([0-9a-f:.]+)`)

func (v *vultr) response(res *http.Response, output any, c vultrCall) error {
	defer res.Body.Close()
	if c.once && res.StatusCode >= 300 && !slices.Contains(vultrCreateRefusals, res.StatusCode) {
		// Not an answer Vultr documents as a refusal: the create may have been made.
		return fmt.Errorf("the Vultr API answered the create with HTTP %d, which doesn't say whether it made the server", res.StatusCode)
	}
	switch {
	case c.once && res.StatusCode == http.StatusNotFound:
		return refused{"Vultr answered the create with HTTP 404, so it made nothing. Check the region, plan and image"}
	case res.StatusCode == http.StatusNotFound:
		return missing{Vultr}
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		var wire struct{ Error string }
		_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&wire)
		if m := vultrRefusedFrom.FindStringSubmatch(wire.Error); m != nil {
			if from, err := netip.ParseAddr(m[1]); err == nil {
				return refused{fmt.Sprintf("Vultr refused the key from %s, an address its API access control doesn't allow. Allow %s under API access control at Vultr", from, v.allowed())}
			}
		}
		return refused{"Vultr refused the key. Check it in Integrations, and that its API access control allows " + v.allowed()}
	case res.StatusCode >= 500:
		return fmt.Errorf("the Vultr API answered HTTP %d. Check its status page and try again", res.StatusCode)
	case res.StatusCode >= 400:
		return refused{fmt.Sprintf("Vultr refused the request with HTTP %d. Check the choices and try again", res.StatusCode)}
	case res.StatusCode < 200 || res.StatusCode >= 300:
		// Redirects aren't followed: an answer Vultr doesn't document isn't a success.
		return fmt.Errorf("the Vultr API answered HTTP %d, which Dockwell doesn't take as done. Try again", res.StatusCode)
	case c.want != 0 && res.StatusCode != c.want:
		return fmt.Errorf("the Vultr API answered HTTP %d, not %d, so Dockwell can't tell it's done. Try again", res.StatusCode, c.want)
	}
	if output != nil && res.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(output); err != nil {
			return errors.New("the Vultr API sent an unreadable answer. Try again")
		}
	}
	return nil
}

func (v *vultr) allowed() string {
	if len(v.allow) == 0 {
		return "the control server's addresses"
	}
	return strings.Join(v.allow, " and ")
}

type vultrMeta struct {
	Meta struct {
		Links struct{ Next string }
	}
}

// vultrList reads every page of a list, 500 at a time, following Vultr's
// cursors to the end: a filter Vultr may not apply is applied again here.
func vultrList[T any](ctx context.Context, v *vultr, path, key string, query url.Values) ([]T, error) {
	if query == nil {
		query = url.Values{}
	}
	var out []T
	for range 100 {
		query.Set("per_page", "500")
		var raw map[string]json.RawMessage
		if err := v.call(ctx, vultrCall{method: http.MethodGet, path: path + "?" + query.Encode()}, &raw); err != nil {
			return nil, err
		}
		var rows []T
		if err := json.Unmarshal(raw[key], &rows); err != nil {
			return nil, errors.New("the Vultr API didn't send the list Dockwell asked for")
		}
		out = append(out, rows...)
		var meta vultrMeta
		if body := raw["meta"]; len(body) > 0 {
			_ = json.Unmarshal(body, &meta.Meta)
		}
		if meta.Meta.Links.Next == "" || len(rows) == 0 {
			return out, nil
		}
		query.Set("cursor", meta.Meta.Links.Next)
	}
	return nil, errors.New("the Vultr list ran past 100 pages")
}

// Check reads the account and the catalog's lists, and creates nothing.
// Vultr's keys have no scopes to prove, and its account has no ID: the
// binding is the servers Dockwell recorded there.
func (v *vultr) Check(ctx context.Context) (Check, error) {
	var account struct {
		Account struct{ Name, Email string }
	}
	if err := v.call(ctx, vultrCall{method: http.MethodGet, path: "/account"}, &account); err != nil {
		return Check{}, err
	}
	for _, path := range []string{"/regions?per_page=1", "/plans?per_page=1", "/os?per_page=1", "/instances?per_page=1"} {
		if err := v.call(ctx, vultrCall{method: http.MethodGet, path: path}, nil); err != nil {
			return Check{}, err
		}
	}
	return Check{Account: Account{Name: account.Account.Name, Email: account.Account.Email}}, nil
}

type vultrPlan struct {
	ID          string      `json:"id"`
	VCPUCount   int         `json:"vcpu_count"`
	RAM         int         `json:"ram"`
	Disk        int         `json:"disk"`
	MonthlyCost json.Number `json:"monthly_cost"`
	Locations   []string    `json:"locations"`
}

func (v *vultr) Catalog(ctx context.Context) (Catalog, error) {
	var out Catalog
	regions, err := vultrList[struct {
		ID, City string
	}](ctx, v, "/regions", "regions", nil)
	if err != nil {
		return out, err
	}
	for _, r := range regions {
		if r.ID != "" {
			out.Locations = append(out.Locations, Choice{Name: r.ID, Label: r.City})
		}
	}
	plans, err := vultrList[vultrPlan](ctx, v, "/plans", "plans", nil)
	if err != nil {
		return out, err
	}
	for i := range plans {
		p := &plans[i]
		if p.ID == "" || p.VCPUCount < 2 || p.RAM < 2048 || p.Disk < 20 || p.MonthlyCost == "" || len(p.Locations) == 0 {
			continue
		}
		c := Choice{Name: p.ID, Label: fmt.Sprintf("%d vCPU, %d GB", p.VCPUCount, p.RAM/1024), Locations: p.Locations}
		// Vultr lists a month's price alone; Dockwell derives no hourly one.
		for _, region := range p.Locations {
			c.Prices = append(c.Prices, Price{Location: region, Monthly: string(p.MonthlyCost), Currency: "USD"})
		}
		out.Types = append(out.Types, c)
	}
	systems, err := vultrList[struct {
		ID           int64
		Name         string
		Arch, Family string
	}](ctx, v, "/os", "os", nil)
	if err != nil {
		return out, err
	}
	for _, o := range systems {
		if o.ID > 0 && o.Arch == "x64" && (o.Family == "ubuntu" || o.Family == "debian") {
			out.Images = append(out.Images, Choice{Name: strconv.FormatInt(o.ID, 10), Label: o.Name})
		}
	}
	keys, err := vultrList[struct{ ID, Name string }](ctx, v, "/ssh-keys", "ssh_keys", nil)
	if err != nil {
		return out, err
	}
	for _, k := range keys {
		if k.ID != "" {
			out.Keys = append(out.Keys, Choice{Name: k.ID, Label: k.Name})
		}
	}
	return out, nil
}

// vultrInstance is what Dockwell reads of an instance. It has no field for
// the root password a create answers with: that's never decoded, so never
// kept or logged (ADR 0146).
type vultrInstance struct {
	ID          string    `json:"id"`
	Label       string    `json:"label"`
	Status      string    `json:"status"`
	PowerStatus string    `json:"power_status"`
	MainIP      string    `json:"main_ip"`
	V6MainIP    string    `json:"v6_main_ip"`
	Region      string    `json:"region"`
	Tags        []string  `json:"tags"`
	DateCreated time.Time `json:"date_created"`
}

func (r vultrInstance) server() Server {
	out := Server{ID: r.ID, Name: r.Label, Region: r.Region, Tags: r.Tags, Created: r.DateCreated, Status: "new"}
	if a, err := netip.ParseAddr(r.MainIP); err == nil && a.Is4() && !a.IsUnspecified() {
		out.Address = a
	}
	if a, err := netip.ParseAddr(r.V6MainIP); err == nil && a.Is6() && !a.IsUnspecified() {
		out.IPv6 = a
	}
	// Running, with its address: the flow's "active" (ADR 0146).
	switch {
	case r.Status == "active" && r.PowerStatus == "running" && (out.Address.IsValid() || out.IPv6.IsValid()):
		out.Status = "active"
	case r.Status != "" && r.Status != "pending" && r.Status != "active":
		out.Status = r.Status
	}
	return out
}

// UnmarshalJSON reads date_created, which Vultr writes with an offset like
// "+00:00", or leaves empty.
func (r *vultrInstance) UnmarshalJSON(b []byte) error {
	type plain vultrInstance
	var wire struct {
		plain
		DateCreated string `json:"date_created"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		return err
	}
	*r = vultrInstance(wire.plain)
	r.DateCreated, _ = time.Parse(time.RFC3339, wire.DateCreated)
	return nil
}

func vultrID(id string) (string, error) {
	if id == "" || strings.ContainsAny(id, "/?#") || len(id) > 64 {
		return "", missing{Vultr}
	}
	return url.PathEscape(id), nil
}

func (v *vultr) CreateServer(ctx context.Context, spec ServerSpec) (Server, string, error) {
	input := map[string]any{
		"region": spec.Location, "plan": spec.Type, "label": spec.Name, "hostname": spec.Name,
		"tags": []string{ownerTag(spec.Owner)}, "enable_ipv6": true,
		"backups": "disabled", "activation_email": false,
		"user_data": base64.StdEncoding.EncodeToString([]byte(spec.UserData)),
	}
	if id, err := strconv.ParseInt(spec.Image, 10, 64); err == nil {
		input["os_id"] = id
	}
	if spec.SSHKey != "" {
		input["sshkey_id"] = []string{spec.SSHKey}
	}
	var out struct {
		Instance vultrInstance `json:"instance"`
	}
	err := v.call(ctx, vultrCall{method: http.MethodPost, path: "/instances", input: input, once: true}, &out)
	return out.Instance.server(), "", err
}

// Server reads one instance. An answer about any other instance than the one
// asked for proves nothing, so it isn't taken (ADR 0146).
func (v *vultr) Server(ctx context.Context, id string) (Server, error) {
	path, err := vultrID(id)
	if err != nil {
		return Server{}, err
	}
	var out struct {
		Instance vultrInstance `json:"instance"`
	}
	if err := v.call(ctx, vultrCall{method: http.MethodGet, path: "/instances/" + path}, &out); err != nil {
		return Server{}, err
	}
	if out.Instance.ID == "" || out.Instance.ID != id {
		return Server{}, fmt.Errorf("the Vultr API answered for another instance than %s, so Dockwell can't take it as read. Try again", id)
	}
	return out.Instance.server(), nil
}

func (v *vultr) ServerNameTaken(ctx context.Context, name string) (bool, error) {
	rows, err := vultrList[vultrInstance](ctx, v, "/instances", "instances", url.Values{"label": {name}})
	for i := range rows {
		if strings.EqualFold(rows[i].Label, name) {
			return true, nil
		}
	}
	return false, err
}

// FindServers lists every instance that carries the marker. It reads every
// page and checks each instance's tags itself, whether or not Vultr applied
// the tag filter.
func (v *vultr) FindServers(ctx context.Context, owner string) ([]Server, error) {
	rows, err := vultrList[vultrInstance](ctx, v, "/instances", "instances", url.Values{"tag": {ownerTag(owner)}})
	if err != nil {
		return nil, err
	}
	var out []Server
	for i := range rows {
		if s := rows[i].server(); s.ID != "" && s.Marked(owner) {
			out = append(out, s)
		}
	}
	return out, nil
}

// DeleteServer deletes one instance by its ID, done only at Vultr's 204.
func (v *vultr) DeleteServer(ctx context.Context, id string) (string, error) {
	id, err := vultrID(id)
	if err != nil {
		return "", err
	}
	return "", v.call(ctx, vultrCall{method: http.MethodDelete, path: "/instances/" + id, want: http.StatusNoContent}, nil)
}

// Wait has nothing to wait on: Vultr's API has no actions.
func (*vultr) Wait(context.Context, string) error { return nil }

// Snapshots can't be counted: Vultr's snapshots don't say which instance
// they came from.
func (*vultr) Snapshots(context.Context, string) (int, error) { return -1, nil }
