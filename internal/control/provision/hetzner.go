// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	hetznerAPI = "https://api.hetzner.cloud/v1"
	ownerLabel = "dockwell-owner"
)

type hetzner struct {
	token, base string
	client      http.Client
	interval    time.Duration
	budget      *requestBudget
}

func newHetzner(token string, budget *requestBudget) *hetzner {
	return &hetzner{
		token: token, base: hetznerAPI, interval: time.Second, budget: budget,
		client: http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

// requestBudget smooths all calls made by a control plane, including reads made
// by different handlers and requests made after a token is replaced.
type requestBudget struct {
	mu            sync.Mutex
	next, blocked time.Time
}

func (b *requestBudget) wait(ctx context.Context) error {
	if b == nil {
		return ctx.Err()
	}
	const spacing = 1250 * time.Millisecond
	const burst = 8
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.mu.Lock()
		now := time.Now()
		earliest := b.next.Add(-(burst - 1) * spacing)
		if b.blocked.After(earliest) {
			earliest = b.blocked
		}
		if !earliest.After(now) {
			if b.next.Before(now) {
				b.next = now
			}
			b.next = b.next.Add(spacing)
			b.mu.Unlock()
			return nil
		}
		b.mu.Unlock()
		if err := pause(ctx, time.Until(earliest)); err != nil {
			return err
		}
	}
}

func (b *requestBudget) block(until time.Time) {
	if b != nil {
		b.mu.Lock()
		if until.After(b.blocked) {
			b.blocked = until
		}
		b.mu.Unlock()
	}
}

func pause(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

const (
	refillInterval = time.Second
	maxRateWait    = 5 * time.Second
	maxRateRetries = 5
)

// Hetzner's reset is when all 3,600 requests are available again. A spent
// bucket gains one request each second, so the full reset can only shorten
// the wait for the next slot. Retry-After is also bounded by our retry policy.
func rateDelay(header http.Header, backoff time.Duration) time.Duration {
	remaining, err := strconv.Atoi(header.Get("RateLimit-Remaining"))
	if err != nil || remaining < 1 {
		untilSlot := refillInterval
		if unix, err := strconv.ParseInt(header.Get("RateLimit-Reset"), 10, 64); err == nil {
			if untilFull := time.Until(time.Unix(unix, 0)); untilFull > 0 {
				untilSlot = min(untilSlot, untilFull)
			}
		}
		backoff = max(backoff, untilSlot)
	}
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil && seconds > 0 {
		backoff = max(backoff, time.Duration(min(seconds, int(maxRateWait/time.Second)))*time.Second)
	}
	return min(maxRateWait, backoff+rand.N(250*time.Millisecond)) //nolint:gosec // Retry jitter needs no cryptographic randomness.
}

// Errors omit provider messages, request bodies and transport errors. Those
// may contain user data or credentials.
func (h *hetzner) call(ctx context.Context, method, path string, input, output any) error {
	var encoded []byte
	if input != nil {
		var err error
		encoded, err = json.Marshal(input)
		if err != nil {
			return errors.New("could not encode the Hetzner request")
		}
	}
	for tries, backoff := 0, h.interval; ; tries, backoff = tries+1, min(2*backoff, maxRateWait) {
		if err := h.budget.wait(ctx); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, method, h.base+path, bytes.NewReader(encoded))
		if err != nil {
			return errors.New("could not prepare the Hetzner request")
		}
		req.Header.Set("Authorization", "Bearer "+h.token)
		if input != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := h.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("the Hetzner API did not answer. Check connectivity and try again")
		}
		if res.StatusCode != http.StatusTooManyRequests {
			if res.Header.Get("RateLimit-Remaining") == "0" {
				h.budget.block(time.Now().Add(rateDelay(res.Header, 0)))
			}
			return readResponse(res, output)
		}
		_ = res.Body.Close()
		delay := rateDelay(res.Header, backoff)
		// Share the short provider delay. This call's exponential
		// backoff must not hold unrelated callers behind it.
		h.budget.block(time.Now().Add(rateDelay(res.Header, 0)))
		if tries == maxRateRetries {
			return errors.New("the Hetzner project is still reaching its request limit. Try again shortly")
		}
		if err := pause(ctx, delay); err != nil {
			return fmt.Errorf("the Hetzner request limit was reached. Try again shortly: %w", err)
		}
	}
}

func readResponse(res *http.Response, output any) error {
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotFound:
		return ErrMissing
	case http.StatusUnauthorized, http.StatusForbidden:
		return errors.New("the Hetzner API refused the project token. Check its scope in Integrations")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var wire struct{ Error struct{ Code string } }
		_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&wire)
		return providerFailure(res.StatusCode, wire.Error.Code)
	}
	if output != nil && res.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(output); err != nil {
			return errors.New("the Hetzner API sent an unreadable response. Check the project and try again")
		}
	}
	return nil
}

func providerFailure(status int, code string) error {
	switch code {
	case "uniqueness_error":
		return errors.New("the name is already in use at Hetzner (uniqueness_error). Choose a different name")
	case "resource_limit_exceeded", "project_limit_exceeded":
		return fmt.Errorf("the Hetzner project reached its quota (%s). Free capacity or raise the limit in Hetzner", code)
	case "resource_unavailable", "server_type_unavailable", "unsupported_location", "unsupported_server_type":
		return fmt.Errorf("the requested resource is unavailable at Hetzner (%s). Choose another type or location", code)
	case "invalid_input", "json_error", "conflict", "locked", "service_error", "maintenance", "resource_in_use", "protected", "invalid_server_type", "resource_not_found", "unsupported_error", "placement_error", "server_not_stopped", "server_is_in_placement_group", "load_balancer_not_found", "target_already_defined", "target_not_found":
		return fmt.Errorf("the Hetzner API returned HTTP %d (%s). Check the project activity and try again", status, code)
	default:
		return fmt.Errorf("the Hetzner API returned HTTP %d. Check the project and try again", status)
	}
}

type page struct {
	Meta struct {
		Pagination struct {
			Next int `json:"next_page"`
		}
	}
}

func list[T any](ctx context.Context, h *hetzner, path, key string, query url.Values) ([]T, error) {
	if query == nil {
		query = url.Values{}
	}
	var out []T
	for next := 1; next <= 100; {
		query.Set("per_page", "50")
		query.Set("page", strconv.Itoa(next))
		var raw map[string]json.RawMessage
		if err := h.call(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &raw); err != nil {
			return nil, err
		}
		var rows []T
		if err := json.Unmarshal(raw[key], &rows); err != nil {
			return nil, errors.New("the Hetzner API did not return the requested list")
		}
		out = append(out, rows...)
		var pagination page
		if meta := raw["meta"]; len(meta) > 0 {
			if err := json.Unmarshal(meta, &pagination.Meta); err != nil {
				return nil, errors.New("the Hetzner API sent unreadable pagination")
			}
		}
		if following := pagination.Meta.Pagination.Next; following > next {
			next = following
		} else {
			return out, nil
		}
	}
	return nil, errors.New("the Hetzner list exceeded 100 pages")
}

func (h *hetzner) Check(ctx context.Context) error {
	return h.call(ctx, http.MethodGet, "/servers?per_page=1", nil, nil)
}

type pricing struct {
	Location string
	Monthly  struct{ Gross string } `json:"price_monthly"`
	Hourly   struct{ Gross string } `json:"price_hourly"`
}

func prices(rows []pricing, currency string) []Price {
	out := make([]Price, 0, len(rows))
	for _, r := range rows {
		out = append(out, Price{Location: r.Location, Monthly: r.Monthly.Gross, Hourly: r.Hourly.Gross, Currency: currency})
	}
	return out
}

type addressPrice struct {
	Type   string
	Prices []pricing
}

type catalogRow struct {
	Name, Description, Architecture, City, Type, Status string
	Memory                                              float64
	Cores, Disk                                         int
	Prices                                              []pricing
	Locations                                           []struct {
		Name        string
		Available   bool
		Deprecation *struct {
			Unavailable string `json:"unavailable_after"`
		}
	}
	Deprecation *struct {
		Unavailable string `json:"unavailable_after"`
	}
}

func (h *hetzner) Catalog(ctx context.Context) (Catalog, error) {
	var out Catalog
	var rates struct {
		Pricing struct {
			Currency string
			Floating []addressPrice `json:"floating_ips"`
			Primary  []addressPrice `json:"primary_ips"`
		}
	}
	if err := h.call(ctx, http.MethodGet, "/pricing", nil, &rates); err != nil {
		return out, err
	}
	var ipv4 []Price
	for _, primary := range rates.Pricing.Primary {
		if primary.Type == "ipv4" {
			ipv4 = prices(primary.Prices, rates.Pricing.Currency)
		}
	}
	for _, floating := range rates.Pricing.Floating {
		if floating.Type == "ipv4" {
			out.Floating = prices(floating.Prices, rates.Pricing.Currency)
		}
	}
	for _, src := range []struct {
		key string
		dst *[]Choice
	}{
		{"locations", &out.Locations},
		{"server_types", &out.Types},
		{"images", &out.Images},
		{"ssh_keys", &out.Keys},
		{"load_balancer_types", &out.Balancers},
	} {
		query := url.Values{}
		if src.key == "images" {
			query.Set("type", "system")
		}
		rows, err := list[catalogRow](ctx, h, "/"+src.key, src.key, query)
		if err != nil {
			return out, err
		}
		for i := range rows {
			r := &rows[i]
			if r.Name == "" || r.Deprecation != nil {
				continue
			}
			if src.key == "server_types" && (r.Memory < 2 || r.Cores < 2 || r.Disk < 20) {
				continue
			}
			if src.key == "images" && (r.Type != "system" || r.Status != "available" ||
				!strings.HasPrefix(r.Name, "ubuntu-") && !strings.HasPrefix(r.Name, "debian-")) {
				continue
			}
			c := Choice{Name: r.Name, Label: r.Description, Architecture: r.Architecture, Prices: prices(r.Prices, rates.Pricing.Currency)}
			if src.key == "server_types" {
				for i := range c.Prices {
					price := &c.Prices[i]
					primary := at(ipv4, price.Location)
					if primary.Monthly != "" {
						price.Monthly = decimalSum(price.Monthly, primary.Monthly)
						price.Hourly = decimalSum(price.Hourly, primary.Hourly)
					}
				}
			}
			for _, location := range r.Locations {
				if location.Available && (location.Deprecation == nil) {
					c.Locations = append(c.Locations, location.Name)
				}
			}
			if src.key == "server_types" && len(r.Locations) > 0 && len(c.Locations) == 0 {
				continue
			}
			if src.key == "locations" && r.City != "" {
				c.Label = r.City
			}
			*src.dst = append(*src.dst, c)
		}
	}
	return out, nil
}

type serverWire struct {
	ID           int64
	Name, Status string
	Labels       map[string]string
	Public       struct {
		IPv4, IPv6 struct{ IP string }
	} `json:"public_net"`
	Datacenter struct{ Location struct{ Name string } }
}

func (r serverWire) asset() Asset {
	ipv4, _ := netip.ParseAddr(r.Public.IPv4.IP)
	ipv6, _ := netip.ParsePrefix(r.Public.IPv6.IP)
	return Asset{
		ID: r.ID, Name: r.Name, Owner: r.Labels[ownerLabel], Status: r.Status, Region: r.Datacenter.Location.Name,
		Address: ipv4, IPv6Prefix: ipv6,
	}
}

type action struct {
	ID     int64
	Status string
	Error  *struct{ Code string }
}

func assetPath(kind string, id int64) string { return "/" + kind + "/" + strconv.FormatInt(id, 10) }

func (h *hetzner) CreateServer(ctx context.Context, wanted ServerSpec) (Asset, int64, error) {
	labels := map[string]string{}
	maps.Copy(labels, wanted.Labels)
	labels[ownerLabel] = wanted.Owner
	input := map[string]any{
		"name": wanted.Name, "location": wanted.Location, "server_type": wanted.Type, "image": wanted.Image,
		"user_data": wanted.UserData, "labels": labels,
		"public_net": map[string]bool{"enable_ipv4": true, "enable_ipv6": true},
	}
	if wanted.SSHKey != "" {
		input["ssh_keys"] = []string{wanted.SSHKey}
	}
	var out struct {
		Server serverWire
		Action action
	}
	err := h.call(ctx, http.MethodPost, "/servers", input, &out)
	return out.Server.asset(), out.Action.ID, err
}

func (h *hetzner) Server(ctx context.Context, id int64) (Asset, error) {
	var out struct{ Server serverWire }
	err := h.call(ctx, http.MethodGet, assetPath("servers", id), nil, &out)
	return out.Server.asset(), err
}

func (h *hetzner) ServerNameTaken(ctx context.Context, name string) (bool, error) {
	rows, err := list[serverWire](ctx, h, "/servers", "servers", url.Values{"name": {name}})
	for _, row := range rows {
		if strings.EqualFold(row.Name, name) {
			return true, nil
		}
	}
	return false, err
}

func (h *hetzner) FindServer(ctx context.Context, owner string) (Asset, error) {
	rows, err := list[serverWire](ctx, h, "/servers", "servers", selector(owner))
	return oneAsset(rows, err, func(r serverWire) Asset { return r.asset() }, owner)
}

func selector(owner string) url.Values {
	return url.Values{"label_selector": {ownerLabel + "=" + owner}}
}

func oneAsset[T any](rows []T, err error, asset func(T) Asset, owner string) (Asset, error) {
	if err != nil {
		return Asset{}, err
	}
	var found Asset
	for _, r := range rows {
		if a := asset(r); a.Owner == owner && a.ID > 0 {
			if found.ID > 0 {
				return Asset{}, errors.New("several Hetzner resources have the same Dockwell ownership marker. Review them in Hetzner")
			}
			found = a
		}
	}
	if found.ID == 0 {
		return found, ErrMissing
	}
	return found, nil
}

func (h *hetzner) act(ctx context.Context, method, path string, input any) (int64, error) {
	var out struct{ Action action }
	err := h.call(ctx, method, path, input, &out)
	return out.Action.ID, err
}

func (h *hetzner) DeleteServer(ctx context.Context, id int64) (int64, error) {
	return h.act(ctx, http.MethodDelete, assetPath("servers", id), nil)
}

func (h *hetzner) Wait(ctx context.Context, id int64) error {
	if id == 0 {
		return nil
	}
	for interval := h.interval; ; interval = min(interval*2, 10*time.Second) {
		var out struct{ Action action }
		if err := h.call(ctx, http.MethodGet, assetPath("actions", id), nil, &out); err != nil {
			return err
		}
		switch out.Action.Status {
		case "success":
			return nil
		case "running":
			if err := pause(ctx, interval); err != nil {
				return err
			}
		default:
			if out.Action.Error != nil {
				return providerFailure(http.StatusUnprocessableEntity, out.Action.Error.Code)
			}
			return fmt.Errorf("the Hetzner action %d failed. Check the project activity", id)
		}
	}
}

type entryWire struct {
	ID     int64
	Name   string
	IP     string
	Server int64
	Labels map[string]string
	Public struct {
		IPv4, IPv6 struct{ IP string }
	} `json:"public_net"`
	Targets []struct {
		Server *struct{ ID int64 }
	}
}

func (r entryWire) entry() Entry {
	ip, _ := netip.ParseAddr(r.Public.IPv4.IP)
	ipv6, _ := netip.ParseAddr(r.Public.IPv6.IP)
	if !ip.IsValid() {
		ip, _ = netip.ParseAddr(r.IP)
	}
	out := Entry{Asset: Asset{ID: r.ID, Name: r.Name, Owner: r.Labels[ownerLabel], Address: ip, IPv6: ipv6}}
	if r.Server > 0 {
		out.Targets = append(out.Targets, r.Server)
	}
	for _, target := range r.Targets {
		if target.Server != nil {
			out.Targets = append(out.Targets, target.Server.ID)
		}
	}
	return out
}

func entryKind(floating bool) (plural, singular string) {
	if floating {
		return "floating_ips", "floating_ip"
	}
	return "load_balancers", "load_balancer"
}

func (h *hetzner) entryCall(ctx context.Context, method, path string, input any, singular string) (Entry, int64, error) {
	var raw map[string]json.RawMessage
	if err := h.call(ctx, method, path, input, &raw); err != nil {
		return Entry{}, 0, err
	}
	var row entryWire
	if err := json.Unmarshal(raw[singular], &row); err != nil || row.ID <= 0 {
		return Entry{}, 0, errors.New("the Hetzner API did not return an entry ID")
	}
	var a action
	if body := raw["action"]; len(body) > 0 {
		if err := json.Unmarshal(body, &a); err != nil {
			return row.entry(), 0, errors.New("the Hetzner API did not return a readable entry action")
		}
	}
	return row.entry(), a.ID, nil
}

func (h *hetzner) CreateEntry(ctx context.Context, spec EntrySpec) (Entry, int64, error) {
	plural, singular := entryKind(spec.Floating)
	input := map[string]any{"name": spec.Name, "labels": map[string]string{ownerLabel: spec.Owner}}
	if spec.Floating {
		maps.Copy(input, map[string]any{"type": "ipv4", "home_location": spec.Location})
	} else {
		maps.Copy(input, map[string]any{
			"location": spec.Location, "load_balancer_type": spec.Type, "algorithm": map[string]string{"type": "least_connections"},
			"services": []map[string]any{
				{"protocol": "tcp", "listen_port": 80, "destination_port": 80, "proxyprotocol": true, "health_check": map[string]any{"protocol": "tcp", "port": 80, "interval": 5, "timeout": 3, "retries": 2}},
				{"protocol": "tcp", "listen_port": 443, "destination_port": 443, "proxyprotocol": true, "health_check": map[string]any{"protocol": "tcp", "port": 443, "interval": 5, "timeout": 3, "retries": 2}},
			},
		})
	}
	return h.entryCall(ctx, http.MethodPost, "/"+plural, input, singular)
}

func (h *hetzner) Entry(ctx context.Context, id int64, floating bool) (Entry, error) {
	plural, singular := entryKind(floating)
	entry, _, err := h.entryCall(ctx, http.MethodGet, assetPath(plural, id), nil, singular)
	return entry, err
}

func (h *hetzner) FindEntry(ctx context.Context, owner string, floating bool) (Entry, error) {
	plural, _ := entryKind(floating)
	rows, err := list[entryWire](ctx, h, "/"+plural, plural, selector(owner))
	found, err := oneAsset(rows, err, func(r entryWire) Asset { return r.entry().Asset }, owner)
	if err != nil {
		return Entry{}, err
	}
	for _, r := range rows {
		if found.ID == r.ID {
			return r.entry(), nil
		}
	}
	return Entry{}, ErrMissing
}

func (h *hetzner) SetTarget(ctx context.Context, entry, server int64, add, floating bool) (int64, error) {
	plural, _ := entryKind(floating)
	verb := "remove_target"
	var input any = map[string]any{"type": "server", "server": map[string]int64{"id": server}}
	if add {
		verb = "add_target"
	}
	if floating {
		verb = "unassign"
		input = nil
		if add {
			verb, input = "assign", map[string]int64{"server": server}
		}
	}
	return h.act(ctx, http.MethodPost, assetPath(plural, entry)+"/actions/"+verb, input)
}

func (h *hetzner) DeleteEntry(ctx context.Context, id int64, floating bool) (int64, error) {
	plural, _ := entryKind(floating)
	return h.act(ctx, http.MethodDelete, assetPath(plural, id), nil)
}
