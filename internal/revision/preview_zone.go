// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// DefaultPreviewTTLDays is the default preview lifetime after its last deploy.
const DefaultPreviewTTLDays = 7

// DefaultPreviewMaxCount is the default concurrent preview limit per project.
const DefaultPreviewMaxCount = 5

// ErrPreviewCollision means a preview hostname collides with an existing route
// or published DNS name on this install (ADR 0139).
var ErrPreviewCollision = errors.New("the preview hostname collides with an existing name")

// CheckPreviewZoneName validates a dedicated preview DNS zone name.
func CheckPreviewZoneName(raw string) error {
	z := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if z == "" {
		return errors.New("choose a dedicated preview zone, such as preview.example.com")
	}
	if z == "sslip.io" || strings.HasSuffix(z, ".sslip.io") {
		return errors.New("previews cannot use free test addresses under sslip.io because other apps share that domain. Connect a DNS provider and choose a dedicated preview zone")
	}
	if strings.Contains(z, "*") {
		return fmt.Errorf("%s cannot include a wildcard. Give the zone itself, such as preview.example.com", raw)
	}
	if err := route.CheckDomain(z); err != nil {
		return err
	}
	if dnsprovider.Zone(z) != z {
		return fmt.Errorf("%s is not a valid DNS zone. Use a lowercase domain such as preview.example.com", raw)
	}
	return nil
}

// sanitizeLabel turns arbitrary text into a lowercase DNS label segment.
func sanitizeLabel(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			prevDash = false
		default:
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// PreviewEnvironmentName computes the DNS-label name for a preview environment
// (ADR 0139, section 2), keeping it within 63 bytes and distinct per generation.
func PreviewEnvironmentName(repoName string, multiRepo bool, branch string, pr, gen uint32) string {
	if gen == 0 {
		gen = 1
	}
	repoPrefix := ""
	if multiRepo {
		if slug := sanitizeLabel(repoName); slug != "" {
			if len(slug) > 20 {
				slug = strings.TrimRight(slug[:20], "-")
			}
			if slug != "" {
				repoPrefix = slug + "-"
			}
		}
	}
	if pr > 0 {
		suffix := fmt.Sprintf("pr-%d", pr)
		if gen > 1 {
			suffix = fmt.Sprintf("pr-%d-%d", pr, gen)
		}
		name := repoPrefix + suffix
		if len(name) > 63 {
			keep := 63 - len(suffix)
			if keep > 1 {
				name = strings.TrimRight(repoPrefix[:keep-1], "-") + "-" + suffix
			} else {
				name = suffix
			}
		}
		return ensureLeadingLetter(name, "p")
	}
	// Branch preview opened by hand: br-<slug>[-<hash>][-g<gen>] (gen 1 omits -g1 only if uncluttered;
	// include generation when gen > 1 so a reopen never meets old resources under the same scope/name).
	slug := sanitizeLabel(branch)
	if slug == "" {
		slug = "branch"
	}
	sum := sha256.Sum256([]byte(branch))
	branchHash := hex.EncodeToString(sum[:3])
	prefix := repoPrefix + "br-"
	tail := ""
	if slug != strings.ToLower(strings.TrimSpace(branch)) || len(slug) > 32 {
		tail = "-" + branchHash
	}
	if gen > 1 {
		tail += "-" + strconv.FormatUint(uint64(gen), 10)
	}
	maxSlug := 63 - len(prefix) - len(tail)
	if maxSlug < 1 {
		prefix = "br-"
		maxSlug = 63 - len(prefix) - len(tail)
	}
	if len(slug) > maxSlug {
		slug = strings.TrimRight(slug[:maxSlug], "-")
		if slug == "" {
			slug = "b"
		}
	}
	return ensureLeadingLetter(prefix+slug+tail, "b")
}

func ensureLeadingLetter(label, fallback string) string {
	if label == "" {
		return fallback
	}
	if label[0] < 'a' || label[0] > 'z' {
		label = fallback + "-" + label
		if len(label) > 63 {
			label = strings.TrimRight(label[:63], "-")
		}
	}
	return strings.TrimRight(label, "-")
}

// PreviewHostname constructs the concrete one-label hostname under zone for a
// preview service (ADR 0139, section 4):
//   - Pull request: pr<number>-g<generation>-<service>-<h>.<zone>
//   - Branch:       br-<slug>-g<generation>-<service>-<h>.<zone>
//
// The service part is cut first so the single label stays within 63 bytes and
// the full hostname stays within 253 bytes.
func PreviewHostname(zone, projectID, repoID, branch string, pr, gen uint32, serviceName string) (string, error) {
	z := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(zone)), ".")
	if err := CheckPreviewZoneName(z); err != nil {
		return "", err
	}
	if gen == 0 {
		gen = 1
	}
	svc := sanitizeLabel(serviceName)
	if svc == "" {
		svc = "app"
	}
	maxLabel := min(63, 253-len(z)-1)
	if maxLabel < 12 {
		return "", fmt.Errorf("the preview zone %s leaves too little room for concrete preview hostnames within the 253-byte DNS limit. Choose a shorter preview zone", z)
	}
	var hashInput string
	if pr > 0 {
		hashInput = projectID + "\x00" + repoID
	} else {
		hashInput = projectID + "\x00" + repoID + "\x00" + branch
	}
	sum := sha256.Sum256([]byte(hashInput))
	h := hex.EncodeToString(sum[:3]) // 6 hex digits

	var head string
	if pr > 0 {
		head = fmt.Sprintf("pr%d-g%d-", pr, gen)
	} else {
		slug := sanitizeLabel(branch)
		if slug == "" {
			slug = "branch"
		}
		genPart := fmt.Sprintf("-g%d-", gen)
		// Reserve room for at least 1 char of service + "-" + 6-char hash.
		maxSlug := maxLabel - len("br-") - len(genPart) - 1 - 1 - len(h)
		if maxSlug < 1 {
			maxSlug = 1
		}
		if len(slug) > maxSlug {
			slug = strings.TrimRight(slug[:maxSlug], "-")
			if slug == "" {
				slug = "b"
			}
		}
		head = "br-" + slug + genPart
	}
	tail := "-" + h
	// Cut the service part first to keep the label within maxLabel (<=63) and total <=253.
	availSvc := maxLabel - len(head) - len(tail)
	if availSvc < 1 {
		return "", fmt.Errorf("cannot fit preview hostname under %s within DNS label limits. Choose a shorter preview zone", z)
	}
	if len(svc) > availSvc {
		svc = strings.TrimRight(svc[:availSvc], "-")
		if svc == "" {
			svc = "s"
		}
	}
	label := head + svc + tail
	full := label + "." + z
	if len(label) > 63 || len(full) > 253 {
		return "", fmt.Errorf("preview hostname %s exceeds DNS length limits (label %d/63, total %d/253). Choose a shorter preview zone", full, len(label), len(full))
	}
	if err := route.CheckDomain(full); err != nil {
		return "", err
	}
	return full, nil
}

// CheckPreviewHostnameCollision checks host against every live route and every
// published DNS record on the install, returning the conflicting description if any.
func CheckPreviewHostnameCollision(ctx context.Context, tx *store.Tx, host, excludeEnvID string) (string, error) {
	want := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	routes, err := tx.ListKind(ctx, string(routeKind))
	if err != nil {
		return "", err
	}
	for i := range routes {
		r := &routes[i]
		if r.Spec == nil || (excludeEnvID != "" && r.Scope == excludeEnvID) {
			continue
		}
		plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			continue
		}
		var rt resourcev1.Route
		if proto.Unmarshal(plain, &rt) != nil {
			continue
		}
		if strings.EqualFold(rt.GetDomain(), want) {
			return fmt.Sprintf("route %s already serves %s", r.Name, want), nil
		}
	}
	records, err := tx.CloudflareRecordsAll(ctx)
	if err != nil {
		return "", err
	}
	for i := range records {
		rec := &records[i]
		if rec.State != store.CloudflarePublished && rec.State != store.CloudflareChanged && rec.Type != store.CloudflarePendingType {
			continue
		}
		if strings.EqualFold(rec.Name, want) {
			// Skip if this record belongs to a route in excludeEnvID.
			if excludeEnvID != "" && rec.RouteID != "" {
				if rr, err := tx.GetResourceByID(ctx, rec.RouteID); err == nil && rr.Scope == excludeEnvID {
					continue
				}
			}
			return fmt.Sprintf("published DNS record %s in %s already uses %s", rec.Name, rec.Provider, want), nil
		}
	}
	return "", nil
}

// checkPreviewZones enforces ADR 0139 section 4's zone rule on every change:
//   - a preview zone must never be, contain, or sit under the panel domain;
//   - no non-preview route or catalog app address may sit at or under any active preview zone;
//   - enforced both when setting a preview zone and whenever adding/updating any route or app address.
func (e *Engine) checkPreviewZones(ctx context.Context, tx *store.Tx, items []item) error {
	// Collect panel domains from route driver + saved setting.
	var panels []string
	if t, err := e.kinds.Type(routeKind); err == nil {
		if pd, ok := t.(PanelDomains); ok {
			for _, d := range pd.PanelDomains() {
				if d = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), ".")); d != "" {
					panels = append(panels, d)
				}
			}
		}
	}
	if b, err := tx.GetSetting(ctx, "panel_domain"); err == nil {
		if d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(string(b)), ".")); d != "" {
			panels = append(panels, d)
		}
	}

	// Build effective map of environments after this change.
	editedEnvs := map[string]*resourcev1.Environment{}
	deletedEnvs := map[string]bool{}
	for i := range items {
		it := &items[i]
		if it.ref.Kind == scope.EnvironmentKind {
			if it.spec == nil {
				deletedEnvs[it.id] = true
			} else if env, ok := it.spec.(*resourcev1.Environment); ok {
				editedEnvs[it.id] = env
			}
		}
	}

	envs, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
	if err != nil {
		return err
	}
	zones := map[string]string{}     // zone -> source env name
	previewEnvs := map[string]bool{} // env ID -> is preview env
	for i := range envs {
		r := &envs[i]
		if deletedEnvs[r.ID] {
			continue
		}
		var spec *resourcev1.Environment
		if edited, ok := editedEnvs[r.ID]; ok {
			spec = edited
		} else if r.Spec != nil {
			var s resourcev1.Environment
			if proto.Unmarshal(r.Spec, &s) == nil {
				spec = &s
			}
		}
		if spec == nil {
			continue
		}
		if spec.GetPreview() != nil {
			previewEnvs[r.ID] = true
		}
		if p := spec.GetPreviews(); p != nil && p.GetEnabled() && p.GetZone() != "" {
			z := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(p.GetZone()), "."))
			zones[z] = r.Name
		}
	}
	// Also include newly created environments in items.
	for i := range items {
		it := &items[i]
		if it.ref.Kind != scope.EnvironmentKind || it.spec == nil {
			continue
		}
		env := it.spec.(*resourcev1.Environment)
		if env.GetPreview() != nil {
			previewEnvs[it.id] = true
		}
		if p := env.GetPreviews(); p != nil && p.GetEnabled() && p.GetZone() != "" {
			z := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(p.GetZone()), "."))
			zones[z] = it.ref.Name
		}
	}
	if len(zones) == 0 {
		return nil
	}

	// 1. Validate every preview zone name and check against panel domains.
	for z := range zones {
		if err := CheckPreviewZoneName(z); err != nil {
			return fault.New(ErrInvalid, "%w", err)
		}
		for _, panel := range panels {
			if route.UnderOrIs(z, panel) || route.UnderOrIs(panel, z) {
				return fault.New(ErrInvalid, "the preview zone %s overlaps the panel domain %s, so preview code could reach the panel's cookies. Choose a separate domain for previews", z, panel)
			}
		}
	}

	// 2. Check all effective non-preview routes against every preview zone.
	editedRoutes := map[string]*resourcev1.Route{}
	deletedRoutes := map[string]bool{}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != routeKind {
			continue
		}
		if it.spec == nil {
			deletedRoutes[it.id] = true
		} else if rt, ok := it.spec.(*resourcev1.Route); ok {
			editedRoutes[it.id] = rt
		}
	}
	existingRoutes, err := tx.ListKind(ctx, string(routeKind))
	if err != nil {
		return err
	}
	checkRouteDomain := func(name, envID string, rt *resourcev1.Route) error {
		if rt == nil || rt.GetDomain() == "" {
			return nil
		}
		if previewEnvs[envID] && rt.GetPreview() {
			return nil
		}
		d := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rt.GetDomain()), "."))
		for z := range zones {
			if route.UnderOrIs(d, z) {
				return fault.New(ErrInvalid, "the route %s serves %s under the preview zone %s, which is reserved for previews alone so preview code cannot reach other apps' cookies. Use a domain outside %s, or choose a separate preview zone", name, d, z, z)
			}
		}
		return nil
	}
	seenRouteIDs := map[string]bool{}
	for i := range existingRoutes {
		r := &existingRoutes[i]
		seenRouteIDs[r.ID] = true
		if deletedRoutes[r.ID] {
			continue
		}
		if rt, ok := editedRoutes[r.ID]; ok {
			if err := checkRouteDomain(r.Name, r.Scope, rt); err != nil {
				return err
			}
			continue
		}
		if r.Spec == nil {
			continue
		}
		plain, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			continue
		}
		if rt, ok := plain.(*resourcev1.Route); ok {
			if err := checkRouteDomain(r.Name, r.Scope, rt); err != nil {
				return err
			}
		}
	}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != routeKind || it.spec == nil || seenRouteIDs[it.id] {
			continue
		}
		if rt, ok := it.spec.(*resourcev1.Route); ok {
			if err := checkRouteDomain(it.ref.Name, it.ref.Scope, rt); err != nil {
				return err
			}
		}
	}

	// 3. Check catalog app addresses on projects against every preview zone.
	editedProjects := map[string]*resourcev1.Project{}
	deletedProjects := map[string]bool{}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != scope.ProjectKind {
			continue
		}
		if it.spec == nil {
			deletedProjects[it.id] = true
		} else if p, ok := it.spec.(*resourcev1.Project); ok {
			editedProjects[it.id] = p
		}
	}
	checkAppAddress := func(projectName string, p *resourcev1.Project) error {
		addr := strings.TrimSpace(p.GetCatalog().GetAddress())
		if addr == "" {
			return nil
		}
		u, err := url.Parse(addr)
		if err != nil {
			return nil //nolint:nilerr // malformed catalog URLs do not match any preview zone
		}
		if u.Hostname() == "" {
			return nil
		}
		h := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		for z := range zones {
			if route.UnderOrIs(h, z) {
				return fault.New(ErrInvalid, "the app %s uses address %s under the preview zone %s, which is reserved for previews alone. Move the app address outside %s, or choose a separate preview zone", projectName, h, z, z)
			}
		}
		return nil
	}
	existingProjects, err := tx.ListKind(ctx, string(scope.ProjectKind))
	if err != nil {
		return err
	}
	seenProjectIDs := map[string]bool{}
	for i := range existingProjects {
		r := &existingProjects[i]
		seenProjectIDs[r.ID] = true
		if deletedProjects[r.ID] {
			continue
		}
		if p, ok := editedProjects[r.ID]; ok {
			if err := checkAppAddress(r.Name, p); err != nil {
				return err
			}
			continue
		}
		if r.Spec != nil {
			var p resourcev1.Project
			if proto.Unmarshal(r.Spec, &p) == nil {
				if err := checkAppAddress(r.Name, &p); err != nil {
					return err
				}
			}
		}
	}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != scope.ProjectKind || it.spec == nil || seenProjectIDs[it.id] {
			continue
		}
		if p, ok := it.spec.(*resourcev1.Project); ok {
			if err := checkAppAddress(it.ref.Name, p); err != nil {
				return err
			}
		}
	}
	return nil
}
