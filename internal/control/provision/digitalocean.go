// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const digitalOceanAPI = "https://api.digitalocean.com/v2"

// DigitalOceanScopes are the custom scopes Dockwell asks a DigitalOcean token
// for, and no others (ADR 0146).
var DigitalOceanScopes = []string{
	"droplet:create", "droplet:read", "droplet:delete", "regions:read", "sizes:read", "image:read",
	"ssh_key:read", "tag:create", "tag:read", "actions:read", "account:read",
	"reserved_ip:create", "reserved_ip:read", "reserved_ip:update", "reserved_ip:delete", "byoip_prefix:read",
}

// digitalOcean is a client of DigitalOcean's API for Droplets. It reads only
// the token it's given, never the environment or doctl's files.
type digitalOcean struct {
	token, base string
	client      http.Client
	interval    time.Duration
	budget      *doBudget
}

func newDigitalOcean(token, base string, budget *doBudget) *digitalOcean {
	if base == "" {
		base = digitalOceanAPI
	}
	return &digitalOcean{
		token: token, base: strings.TrimSuffix(base, "/"), interval: time.Second, budget: budget,
		client: http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

// doBudget paces every request a control plane makes to DigitalOcean: at most
// 4 a second, well inside its 250 a minute; held off until the reset when 50
// or fewer of the hour's 5,000 are left; and the SSH key list, which allows 10
// a minute, on its own window, so listing keys can't spend what creates need.
type doBudget struct {
	mu            sync.Mutex
	next, blocked time.Time
	keys          []time.Time
	now           func() time.Time
}

const (
	doSpacing   = 250 * time.Millisecond
	doKeysLimit = 10
	doKeysEvery = time.Minute
	doLowWater  = 50
	doRetries   = 3
	doMaxWait   = 30 * time.Second
)

func (b *doBudget) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func (b *doBudget) wait(ctx context.Context, keys bool) error {
	if b == nil {
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.mu.Lock()
		now := b.clock()
		earliest := b.next
		if b.blocked.After(earliest) {
			earliest = b.blocked
		}
		if keys {
			cut := now.Add(-doKeysEvery)
			kept := b.keys[:0]
			for _, at := range b.keys {
				if at.After(cut) {
					kept = append(kept, at)
				}
			}
			b.keys = kept
			if len(b.keys) >= doKeysLimit {
				if free := b.keys[0].Add(doKeysEvery); free.After(earliest) {
					earliest = free
				}
			}
		}
		if !earliest.After(now) {
			b.next = now.Add(doSpacing)
			if keys {
				b.keys = append(b.keys, now)
			}
			b.mu.Unlock()
			return nil
		}
		b.mu.Unlock()
		if err := pause(ctx, earliest.Sub(now)); err != nil {
			return err
		}
	}
}

func (b *doBudget) hold(until time.Time) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if until.After(b.blocked) {
		b.blocked = until
	}
	b.mu.Unlock()
}

// observe reads DigitalOcean's rate headers after any answer.
func (b *doBudget) observe(h http.Header) {
	remaining, err := strconv.Atoi(h.Get("ratelimit-remaining"))
	if err != nil || remaining > doLowWater {
		return
	}
	if reset, err := strconv.ParseInt(h.Get("ratelimit-reset"), 10, 64); err == nil {
		b.hold(time.Unix(reset, 0))
	}
}

// retryAfter is how long to wait after a 429: all of DigitalOcean's
// Retry-After, however long, or the backoff when it gives none.
func retryAfter(h http.Header, backoff time.Duration) time.Duration {
	if seconds, err := strconv.Atoi(h.Get("retry-after")); err == nil && seconds > 0 {
		return max(backoff, time.Duration(seconds)*time.Second)
	}
	return min(backoff, doMaxWait)
}

// doCall says how a request may be sent.
type doCall struct {
	method, path string
	input        any
	// once is a create. Only the answers DigitalOcean documents for it as
	// refusals (401, 403, 404, 422 and 429) made nothing; any other failure
	// leaves it unknown whether it did. A 429 waits its Retry-After and tries
	// again, as nothing was made.
	once bool
	// keys is the SSH key list, on its own window.
	keys bool
	// want is the one success status the call takes, such as a delete's 204.
	want int
}

// createRefusals are the answers DigitalOcean's create documents as refusals,
// which made nothing (droplets_create.yml, read 2026-12-20).
var createRefusals = []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity}

// errDOAccess is a read DigitalOcean refused for the token's scopes.
var errDOAccess = errors.New("the DigitalOcean token lacks a scope this needs")

// call sends one request. Its errors never carry DigitalOcean's messages,
// request bodies or transport errors, which may hold user data or the token.
func (d *digitalOcean) call(ctx context.Context, c doCall, output any) error {
	var encoded []byte
	if c.input != nil {
		var err error
		if encoded, err = json.Marshal(c.input); err != nil {
			return errors.New("could not encode the DigitalOcean request")
		}
	}
	for tries, backoff := 0, d.interval; ; tries, backoff = tries+1, min(2*backoff, doMaxWait) {
		if err := d.budget.wait(ctx, c.keys); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, c.method, d.base+c.path, bytes.NewReader(encoded))
		if err != nil {
			return errors.New("could not prepare the DigitalOcean request")
		}
		req.Header.Set("Authorization", "Bearer "+d.token)
		if c.input != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := d.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("DigitalOcean didn't answer. Check the control server's connection and try again")
		}
		d.budget.observe(res.Header)
		if res.StatusCode != http.StatusTooManyRequests {
			return doResponse(res, output, c)
		}
		_ = res.Body.Close()
		wait := retryAfter(res.Header, backoff)
		d.budget.hold(time.Now().Add(wait))
		// Retrying a reserved IP write here would reuse stale ownership and room.
		// Keep the token's pause and let a fresh pass make the decision.
		if c.method != http.MethodGet && strings.HasPrefix(c.path, "/reserved_ips") {
			return fmt.Errorf("DigitalOcean asked Dockwell to wait %s before checking the reserved IP again", wait.Round(time.Second))
		}
		if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait).After(deadline) {
			if c.once {
				// Not sent late, past the plan's own deadline: the create stays
				// unknown for review rather than refused.
				return fmt.Errorf("DigitalOcean asked Dockwell to wait %s before the create, past this plan's deadline, so Dockwell didn't send it again", wait.Round(time.Second))
			}
			return fmt.Errorf("the DigitalOcean token is at its request limit, and DigitalOcean asks Dockwell to wait %s. Try again then", wait.Round(time.Second))
		}
		if tries == doRetries {
			if c.once {
				return refused{"DigitalOcean's request limit refused the create each time, so it made nothing. Try again in a minute"}
			}
			return errors.New("the DigitalOcean token is still at its request limit. Try again in a minute")
		}
		if err := pause(ctx, wait); err != nil {
			return err
		}
	}
}

func doResponse(res *http.Response, output any, c doCall) error {
	defer res.Body.Close()
	if c.once && res.StatusCode >= 400 && !slices.Contains(createRefusals, res.StatusCode) {
		// Not an answer DigitalOcean documents as a refusal: the create may
		// have been made.
		return fmt.Errorf("DigitalOcean answered the create with HTTP %d, which doesn't say whether it made the server", res.StatusCode)
	}
	switch {
	case c.once && res.StatusCode == http.StatusNotFound:
		return refused{"DigitalOcean answered the create with HTTP 404, so it made nothing. Check the region, size and image"}
	case res.StatusCode == http.StatusNotFound:
		return missing{DigitalOcean}
	case res.StatusCode == http.StatusUnauthorized:
		return refused{"DigitalOcean refused the token. Check it in Integrations, or replace it with a new one"}
	case res.StatusCode == http.StatusForbidden:
		return refused{errDOAccess.Error() + ". Make a token with the scopes Integrations lists"}
	case res.StatusCode >= 500:
		return fmt.Errorf("DigitalOcean answered HTTP %d. Check its status page and try again", res.StatusCode)
	case res.StatusCode >= 400:
		var wire struct{ ID string }
		_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&wire)
		code := ""
		if wire.ID != "" && len(wire.ID) <= 64 && !strings.ContainsAny(wire.ID, " \n") {
			code = " (" + wire.ID + ")"
		}
		return refused{fmt.Sprintf("DigitalOcean refused the request with HTTP %d%s. Check the choices and try again", res.StatusCode, code)}
	case res.StatusCode < 200 || res.StatusCode >= 300:
		// Redirects aren't followed: an answer DigitalOcean doesn't document
		// isn't a success.
		return fmt.Errorf("DigitalOcean answered HTTP %d, which Dockwell doesn't take as done. Try again", res.StatusCode)
	case c.want != 0 && res.StatusCode != c.want:
		return fmt.Errorf("DigitalOcean answered HTTP %d, not %d, so Dockwell can't tell it's done. Try again", res.StatusCode, c.want)
	}
	if output != nil && res.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(output); err != nil {
			return errors.New("DigitalOcean sent an unreadable answer. Try again")
		}
	}
	return nil
}

type doLinks struct {
	Links struct {
		Pages struct{ Next string }
	}
}

// doList reads every page of a list, 200 at a time.
func doList[T any](ctx context.Context, d *digitalOcean, path, key string, query url.Values, keys bool) ([]T, error) {
	if query == nil {
		query = url.Values{}
	}
	var out []T
	for page := 1; page <= 50; page++ {
		query.Set("per_page", "200")
		query.Set("page", strconv.Itoa(page))
		var raw map[string]json.RawMessage
		if err := d.call(ctx, doCall{method: http.MethodGet, path: path + "?" + query.Encode(), keys: keys, want: http.StatusOK}, &raw); err != nil {
			return nil, err
		}
		var rows []T
		if err := json.Unmarshal(raw[key], &rows); err != nil || rows == nil {
			return nil, errors.New("DigitalOcean didn't send the list Dockwell asked for")
		}
		out = append(out, rows...)
		var links doLinks
		if body := raw["links"]; len(body) > 0 {
			if err := json.Unmarshal(body, &links.Links); err != nil {
				return nil, errors.New("DigitalOcean sent unreadable pagination")
			}
		}
		if links.Links.Pages.Next == "" {
			return out, nil
		}
	}
	return nil, errors.New("the DigitalOcean list ran past 50 pages")
}

// scopeRead runs a read that proves a scope: it has it, lacks it, or the read
// failed for another reason.
func scopeRead(err error) (ScopeState, error) {
	switch {
	case err == nil:
		return ScopeHas, nil
	case errors.Is(err, ErrRefused) && strings.HasPrefix(err.Error(), errDOAccess.Error()):
		return ScopeLacks, nil
	default:
		return ScopeUnknown, err
	}
}

func (d *digitalOcean) Check(ctx context.Context) (Check, error) {
	var account struct {
		Account struct {
			UUID, Email string
			Team        *struct{ UUID, Name string }
		}
	}
	if err := d.call(ctx, doCall{method: http.MethodGet, path: "/account"}, &account); err != nil {
		if strings.HasPrefix(err.Error(), errDOAccess.Error()) {
			return Check{}, refused{"the DigitalOcean token lacks account:read. Make a token with the scopes Integrations lists"}
		}
		return Check{}, err
	}
	out := Check{Account: Account{Name: account.Account.Email, Binding: account.Account.UUID}}
	if t := account.Account.Team; t != nil && t.UUID != "" {
		out.Account = Account{Name: t.Name, Binding: t.UUID}
	}
	if out.Account.Binding == "" {
		return Check{}, errors.New("DigitalOcean didn't say which account the token reaches. Try again")
	}
	tag := make([]byte, 8)
	_, _ = rand.Read(tag)
	reads := []struct {
		scopes []string
		path   string
	}{
		{[]string{"regions:read"}, "/regions?per_page=1"},
		{[]string{"sizes:read"}, "/sizes?per_page=1"},
		{[]string{"image:read"}, "/images?type=distribution&per_page=1"},
		{[]string{"actions:read"}, "/actions?per_page=1"},
		// A fresh tag no Droplet has finds nothing, so this proves both reads.
		{[]string{"droplet:read", "tag:read"}, "/droplets?tag_name=" + url.QueryEscape("dockwell-check:"+hex.EncodeToString(tag)) + "&per_page=1"},
	}
	proven := map[string]ScopeState{"account:read": ScopeHas}
	for _, r := range reads {
		state, err := scopeRead(d.call(ctx, doCall{method: http.MethodGet, path: r.path}, nil))
		if err != nil {
			return Check{}, err
		}
		for _, s := range r.scopes {
			proven[s] = state
		}
	}
	for _, read := range []struct{ scope, path string }{
		{"reserved_ip:read", "/reserved_ips"}, {"reserved_ip:read", "/reserved_ipv6"}, {"byoip_prefix:read", "/byoip_prefixes"},
	} {
		state, _ := scopeRead(d.call(ctx, doCall{method: http.MethodGet, path: read.path + "?per_page=1", want: http.StatusOK}, nil))
		if old, ok := proven[read.scope]; !ok || old == ScopeHas || state == ScopeLacks {
			proven[read.scope] = state
		}
	}
	for _, s := range DigitalOceanScopes {
		out.Scopes = append(out.Scopes, Scope{Name: s, State: proven[s]})
	}
	return out, nil
}

type doSize struct {
	Slug                string
	Memory, Vcpus, Disk int
	PriceMonthly        json.Number `json:"price_monthly"`
	PriceHourly         json.Number `json:"price_hourly"`
	Regions             []string
	Available           bool
	Description         string
}

type doImage struct {
	Slug, Name, Distribution, Status, Type string
	Public                                 bool
	Regions                                []string
}

func (d *digitalOcean) Catalog(ctx context.Context) (Catalog, error) {
	var out Catalog
	regions, err := doList[struct {
		Slug, Name string
		Available  bool
	}](ctx, d, "/regions", "regions", nil, false)
	if err != nil {
		return out, err
	}
	for _, r := range regions {
		if r.Available && r.Slug != "" {
			out.Locations = append(out.Locations, Choice{Name: r.Slug, Label: r.Name})
		}
	}
	sizes, err := doList[doSize](ctx, d, "/sizes", "sizes", nil, false)
	if err != nil {
		return out, err
	}
	for i := range sizes {
		s := &sizes[i]
		if !s.Available || s.Slug == "" || s.Vcpus < 2 || s.Memory < 2048 || s.Disk < 20 || s.PriceMonthly == "" {
			continue
		}
		c := Choice{Name: s.Slug, Label: fmt.Sprintf("%d vCPU, %d GB", s.Vcpus, s.Memory/1024), Locations: s.Regions}
		for _, region := range s.Regions {
			c.Prices = append(c.Prices, Price{Location: region, Monthly: string(s.PriceMonthly), Hourly: string(s.PriceHourly), Currency: "USD"})
		}
		out.Types = append(out.Types, c)
	}
	images, err := doList[doImage](ctx, d, "/images", "images", url.Values{"type": {"distribution"}}, false)
	if err != nil {
		return out, err
	}
	for _, i := range images {
		if i.Slug == "" || i.Status != "" && i.Status != "available" ||
			i.Distribution != "Ubuntu" && i.Distribution != "Debian" {
			continue
		}
		out.Images = append(out.Images, Choice{Name: i.Slug, Label: i.Distribution + " " + i.Name, Locations: i.Regions})
	}
	keys, err := doList[struct {
		ID                int64
		Name, Fingerprint string
	}](ctx, d, "/account/keys", "ssh_keys", nil, true)
	if err != nil {
		return out, err
	}
	for _, k := range keys {
		if k.Fingerprint != "" {
			out.Keys = append(out.Keys, Choice{Name: k.Fingerprint, Label: k.Name})
		}
	}
	return out, nil
}

type doDroplet struct {
	ID        int64
	Name      string
	Status    string
	CreatedAt time.Time `json:"created_at"`
	Tags      []string
	BackupIDs []int64 `json:"backup_ids"`
	Region    struct{ Slug string }
	Networks  struct {
		V4 []struct{ IPAddress, Type string } `json:"v4"`
		V6 []struct{ IPAddress, Type string } `json:"v6"`
	}
}

func (r doDroplet) server() Server {
	out := Server{
		ID: providerID(r.ID), Name: r.Name, Status: r.Status, Region: r.Region.Slug,
		Tags: r.Tags, Created: r.CreatedAt,
	}
	for _, n := range r.Networks.V4 {
		if a, err := netip.ParseAddr(n.IPAddress); err == nil && n.Type == "public" && a.Is4() {
			out.Address = a
		}
	}
	// The interface's network isn't documented as the Droplet's alone, so only
	// its own address counts (ADR 0146).
	for _, n := range r.Networks.V6 {
		if a, err := netip.ParseAddr(n.IPAddress); err == nil && n.Type == "public" && a.Is6() {
			out.IPv6 = a
		}
	}
	for _, b := range r.BackupIDs {
		out.Backups = append(out.Backups, providerID(b))
	}
	return out
}

// UnmarshalJSON reads networks' fields by DigitalOcean's names.
func (r *doDroplet) UnmarshalJSON(b []byte) error {
	type network struct {
		IP   string `json:"ip_address"`
		Type string `json:"type"`
	}
	var wire struct {
		ID        int64     `json:"id"`
		Name      string    `json:"name"`
		Status    string    `json:"status"`
		CreatedAt time.Time `json:"created_at"`
		Tags      []string  `json:"tags"`
		BackupIDs []int64   `json:"backup_ids"`
		Region    struct {
			Slug string `json:"slug"`
		} `json:"region"`
		Networks struct {
			V4 []network `json:"v4"`
			V6 []network `json:"v6"`
		} `json:"networks"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		return err
	}
	r.ID, r.Name, r.Status, r.CreatedAt, r.Tags, r.BackupIDs = wire.ID, wire.Name, wire.Status, wire.CreatedAt, wire.Tags, wire.BackupIDs
	r.Region.Slug = wire.Region.Slug
	r.Networks.V4, r.Networks.V6 = nil, nil
	for _, n := range wire.Networks.V4 {
		r.Networks.V4 = append(r.Networks.V4, struct{ IPAddress, Type string }{n.IP, n.Type})
	}
	for _, n := range wire.Networks.V6 {
		r.Networks.V6 = append(r.Networks.V6, struct{ IPAddress, Type string }{n.IP, n.Type})
	}
	return nil
}

func doID(id string) (string, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return "", missing{DigitalOcean}
	}
	return strconv.FormatInt(n, 10), nil
}

func (d *digitalOcean) CreateServer(ctx context.Context, spec ServerSpec) (Server, string, error) {
	input := map[string]any{
		"name": spec.Name, "region": spec.Location, "size": spec.Type, "image": spec.Image,
		"ipv6": true, "monitoring": false, "with_droplet_agent": false, "backups": false,
		"tags": []string{ownerTag(spec.Owner)}, "user_data": spec.UserData,
	}
	if spec.SSHKey != "" {
		input["ssh_keys"] = []string{spec.SSHKey}
	}
	var out struct {
		Droplet doDroplet `json:"droplet"`
		Links   struct {
			Actions []struct {
				ID  int64  `json:"id"`
				Rel string `json:"rel"`
			} `json:"actions"`
		} `json:"links"`
	}
	err := d.call(ctx, doCall{method: http.MethodPost, path: "/droplets", input: input, once: true}, &out)
	action := ""
	for _, a := range out.Links.Actions {
		if a.ID > 0 && (a.Rel == "create" || action == "") {
			action = providerID(a.ID)
		}
	}
	return out.Droplet.server(), action, err
}

func (d *digitalOcean) Server(ctx context.Context, id string) (Server, error) {
	id, err := doID(id)
	if err != nil {
		return Server{}, err
	}
	var out struct {
		Droplet doDroplet `json:"droplet"`
	}
	if err := d.call(ctx, doCall{method: http.MethodGet, path: "/droplets/" + id}, &out); err != nil {
		return Server{}, err
	}
	// An answer about any other Droplet than the one asked for proves nothing.
	if got := providerID(out.Droplet.ID); got == "" || got != id {
		return Server{}, fmt.Errorf("DigitalOcean answered for another Droplet than %s, so Dockwell can't take it as read. Try again", id)
	}
	return out.Droplet.server(), nil
}

func (d *digitalOcean) ServerNameTaken(ctx context.Context, name string) (bool, error) {
	rows, err := doList[doDroplet](ctx, d, "/droplets", "droplets", url.Values{"name": {name}}, false)
	for i := range rows {
		if strings.EqualFold(rows[i].Name, name) {
			return true, nil
		}
	}
	return false, err
}

func (d *digitalOcean) FindServers(ctx context.Context, owner string) ([]Server, error) {
	tag := ownerTag(owner)
	rows, err := doList[doDroplet](ctx, d, "/droplets", "droplets", url.Values{"tag_name": {tag}}, false)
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

// DeleteServer deletes one Droplet by its ID. Dockwell never deletes by tag,
// which deletes every Droplet that carries it.
func (d *digitalOcean) DeleteServer(ctx context.Context, id string) (string, error) {
	id, err := doID(id)
	if err != nil {
		return "", err
	}
	return "", d.call(ctx, doCall{method: http.MethodDelete, path: "/droplets/" + id, want: http.StatusNoContent}, nil)
}

func (d *digitalOcean) Wait(ctx context.Context, action string) error {
	if action == "" {
		return nil
	}
	if _, err := doID(action); err != nil {
		return errors.New("the DigitalOcean action is unreadable")
	}
	for interval := d.interval; ; interval = min(interval*2, 10*time.Second) {
		var out struct {
			Action struct{ Status string } `json:"action"`
		}
		if err := d.call(ctx, doCall{method: http.MethodGet, path: "/actions/" + action, want: http.StatusOK}, &out); err != nil {
			return err
		}
		switch out.Action.Status {
		case "completed":
			return nil
		case "in-progress":
			if err := pause(ctx, interval); err != nil {
				return err
			}
		default:
			return fmt.Errorf("DigitalOcean's action %s ended %s. Check the Droplet's history at DigitalOcean", action, out.Action.Status)
		}
	}
}

func (d *digitalOcean) Snapshots(ctx context.Context, id string) (int, error) {
	id, err := doID(id)
	if err != nil {
		return 0, err
	}
	rows, err := doList[struct{ ID json.RawMessage }](ctx, d, "/droplets/"+id+"/snapshots", "snapshots", nil, false)
	return len(rows), err
}
