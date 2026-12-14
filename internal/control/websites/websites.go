// SPDX-License-Identifier: AGPL-3.0-only

// Package websites serves dockwell.v1.WebsiteService: the websites, and planning
// making one, changing what it serves and deleting it, each as a change. A website
// is a project of its own, and what it serves is written from Project.website. See
// docs/adr/0039-websites-as-projects-of-their-own.md.
package websites

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/website"
)

// Handler implements WebsiteService.
type Handler struct {
	changes *changes.Handler
	engine  *revision.Engine
	db      *store.DB
	keeper  *secrets.Keeper
	agents  *agentapi.Agents
	logger  *slog.Logger
	// DNS are the connected DNS providers, which a website's domain is published
	// through (ADR 0104); nil publishes nothing.
	DNS *dnsproviders.Providers
	// lookupIP overrides DNS resolution for sub-path upstream checks in tests.
	lookupIP netguard.LookupFunc

	// What each server last found of what its websites send to, by server and
	// target, so a list asks no server more than once in reachFresh.
	mu      sync.Mutex
	reached map[reachKey]*reachEntry
	probing chan struct{}
}

var _ dockwellv1connect.WebsiteServiceHandler = (*Handler)(nil)

// How a list finds whether what websites send to answers.
const (
	// reachFresh is how long what a server found stands, before a list asks again.
	reachFresh = 30 * time.Second
	// reachWait is how long a list waits for a first answer, before it lists
	// without one.
	reachWait = 2 * time.Second
	// probesAtOnce bounds the probes in flight, however many websites there are.
	probesAtOnce = 8
)

type reachKey struct{ server, target string }

type reachEntry struct {
	got  *dockwellv1.WebsiteReach
	at   time.Time
	done chan struct{} // closed when the probe in flight ends; nil when none is
}

// New returns a handler that plans through ch and engine, reads specs from db,
// opening the sealed ones with keeper, and asks agents' servers whether what a
// website sends to answers.
func New(ch *changes.Handler, engine *revision.Engine, db *store.DB, keeper *secrets.Keeper, agents *agentapi.Agents, logger *slog.Logger) *Handler {
	return &Handler{
		changes: ch, engine: engine, db: db, keeper: keeper, agents: agents, logger: logger,
		reached: map[reachKey]*reachEntry{}, probing: make(chan struct{}, probesAtOnce),
	}
}

// site is a website as the store has it.
type site struct {
	org     string
	project scope.Project
	spec    *resourcev1.Project
	env     string
	// route is the one that gives it its domain, and routes all of its own.
	route  *store.Resource
	rt     *resourcev1.Route
	routes []store.Resource
	// redirects are the routes its redirect_from wrote, by domain to the route's
	// name: a whole domain's redirect, never one a person added for a path.
	redirects map[string]string
	// specs are its routes' specs, by name.
	specs    map[string]*resourcev1.Route
	services []store.Resource
	networks []store.Resource
	secrets  []store.Resource
	policies []store.Resource
	// placed is where its route runs, by server ID.
	placed []string
	// web is what its web server runs, when it has one, and php what its PHP runs.
	web, php *resourcev1.Container
	updated  time.Time
}

// keepEdits keeps what a person changed of a route the site's list wrote, as an edit of
// its own (ADR 0070): a redirect made temporary, sending every request to one address,
// or sending to a path of the site. Where it goes stays the site's domain, reached as
// the site is, so a change of the site's domain or front still carries it.
func keepEdits(serving website.Serving, s *site) {
	for d, r := range serving.Redirects {
		name, ok := s.redirects[d]
		if !ok {
			continue
		}
		was := s.specs[name].GetRedirect()
		r.Redirect.Temporary, r.Redirect.DropPath = was.GetTemporary(), was.GetDropPath()
		if u, err := url.Parse(was.GetTo()); err == nil && strings.Trim(u.EscapedPath(), "/") != "" {
			r.Redirect.To += strings.TrimSuffix(u.EscapedPath(), "/")
		}
	}
}

// leftTheList is each domain the website's list names whose whole-domain redirect
// beside it sends somewhere else than the site, as a person pointed it, by domain to
// where it sends now.
func (s *site) leftTheList() map[string]string {
	out := map[string]string{}
	if s.rt == nil {
		return out
	}
	for _, name := range slices.Sorted(maps.Keys(s.specs)) {
		rt := s.specs[name]
		if rt.GetRedirect() == nil || rt.GetPath() != "" || !slices.Contains(s.spec.GetWebsite().GetRedirectFrom(), rt.GetDomain()) {
			continue
		}
		if u, err := url.Parse(rt.GetRedirect().GetTo()); err == nil && u.Hostname() != s.rt.GetDomain() {
			out[rt.GetDomain()] = u.Host + strings.TrimSuffix(u.EscapedPath(), "/")
		}
	}
	return out
}

// leftNotes says, of each domain that leaves the list as its redirect goes elsewhere,
// that it does, in the plan that takes it out.
func leftNotes(left map[string]string) []revision.Note {
	var out []revision.Note
	for _, d := range slices.Sorted(maps.Keys(left)) {
		out = append(out, revision.Note{
			Reason:  "leaves_list",
			Message: fmt.Sprintf("%s redirects to %s now, so it leaves this website's other domains, and keeps its redirect", d, left[d]),
			Names:   []string{d, left[d]},
		})
	}
	return out
}

// besideHolds says what serves a domain beside the website, in its environment, from a
// route its list didn't write, in words for a person, or nothing (ADR 0070).
func (s *site) besideHolds(domain string) string {
	for _, name := range slices.Sorted(maps.Keys(s.specs)) {
		rt := s.specs[name]
		if rt.GetDomain() != domain || name == website.RouteName || s.redirects[domain] == name {
			continue
		}
		what := route.ServedFor(rt)
		if what == "" {
			what = "another route"
		}
		return fmt.Sprintf("%s is served by %s beside this website already. Remove it in Domains first, or use another domain", domain, what)
	}
	return ""
}

func (s *site) info() *dockwellv1.WebsiteInfo {
	out := &dockwellv1.WebsiteInfo{Id: s.project.ID, Name: s.project.Name, Spec: s.spec.GetWebsite(), EnvironmentId: s.env}
	if s.route != nil {
		out.Domain, out.RouteId = s.rt.GetDomain(), s.route.ID
	}
	for i := range s.services {
		switch s.services[i].Name {
		case website.WebService:
			out.ServiceId = s.services[i].ID
		case website.PHPService:
			out.PhpServiceId = s.services[i].ID
		}
	}
	if !s.updated.IsZero() {
		out.UpdateTime = timestamppb.New(s.updated)
	}
	if s.web != nil && len(s.web.GetCommand()) == 1 {
		out.Config = s.web.GetCommand()[0]
	}
	out.ConfigDiffers = out.GetConfig() != website.Config(s.spec.GetWebsite())
	out.PhpImage = s.php.GetImage()
	return out
}

// ListWebsites returns every website, by domain.
func (h *Handler) ListWebsites(ctx context.Context, _ *connect.Request[dockwellv1.ListWebsitesRequest]) (*connect.Response[dockwellv1.ListWebsitesResponse], error) {
	res := &dockwellv1.ListWebsitesResponse{}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		all, err := h.sites(ctx, tx)
		if err != nil {
			return err
		}
		for i := range all {
			info := all[i].info()
			if len(all[i].placed) > 0 {
				srv, err := tx.GetServer(ctx, all[i].placed[0])
				if err != nil {
					return err
				}
				info.ServerId, info.ServerName = srv.ID, srv.Name
			}
			res.Websites = append(res.Websites, info)
		}
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	h.reach(ctx, res.GetWebsites())
	slices.SortFunc(res.Websites, func(a, b *dockwellv1.WebsiteInfo) int {
		return cmp.Or(cmp.Compare(a.GetDomain(), b.GetDomain()), cmp.Compare(a.GetName(), b.GetName()))
	})
	return connect.NewResponse(res), nil
}

// sites reads every project made as a website, with what's in its environment.
func (h *Handler) sites(ctx context.Context, tx *store.Tx) ([]site, error) {
	tree, err := scope.Load(ctx, tx)
	if err != nil {
		return nil, err
	}
	var out []site
	for _, p := range tree.Projects {
		r, err := tx.GetResource(ctx, string(scope.ProjectKind), tree.Organization.ID, p.Name)
		if err != nil {
			return nil, err
		}
		spec, err := h.decode(ctx, tx, r)
		if err != nil {
			return nil, err
		}
		project, _ := spec.(*resourcev1.Project)
		if project.GetWebsite() == nil || len(p.Environments) == 0 {
			continue
		}
		s := site{org: tree.Organization.ID, project: p, spec: project, env: p.Environments[0].ID}
		if s.routes, err = tx.ListResources(ctx, s.env, string(route.Kind)); err != nil {
			return nil, err
		}
		if s.services, err = tx.ListResources(ctx, s.env, string(service.Kind)); err != nil {
			return nil, err
		}
		if s.networks, err = tx.ListResources(ctx, s.env, string(network.Kind)); err != nil {
			return nil, err
		}
		if s.secrets, err = tx.ListResources(ctx, s.env, string(variable.SecretKind)); err != nil {
			return nil, err
		}
		if s.policies, err = tx.ListResources(ctx, s.env, string(backuppolicy.Kind)); err != nil {
			return nil, err
		}
		for i := range s.services {
			name := s.services[i].Name
			if name != website.WebService && name != website.PHPService {
				continue
			}
			spec, err := h.decode(ctx, tx, s.services[i])
			if err != nil {
				return nil, err
			}
			if name == website.WebService {
				s.web = spec.(*resourcev1.Service).GetApp()
			} else {
				s.php = spec.(*resourcev1.Service).GetApp()
			}
		}
		s.redirects, s.specs = map[string]string{}, map[string]*resourcev1.Route{}
		for i := range s.routes {
			spec, err := h.decode(ctx, tx, s.routes[i])
			if err != nil {
				return nil, err
			}
			rt := spec.(*resourcev1.Route)
			s.specs[s.routes[i].Name] = rt
			if rt.GetRedirect() != nil && rt.GetPath() == "" && slices.Contains(project.GetWebsite().GetRedirectFrom(), rt.GetDomain()) {
				s.redirects[rt.GetDomain()] = s.routes[i].Name
			}
			// Its own route, or else the first that serves something, as it gives
			// the site its domain.
			if s.routes[i].Name == website.RouteName || s.route == nil && rt.GetRedirect() == nil {
				s.route, s.rt = &s.routes[i], rt
			}
		}
		// Its list wrote only a redirect to the site itself: one a person made to
		// somewhere else is theirs, whatever the list names.
		for d, name := range s.redirects {
			if u, err := url.Parse(s.specs[name].GetRedirect().GetTo()); err != nil || s.rt == nil || u.Hostname() != s.rt.GetDomain() {
				delete(s.redirects, d)
			}
		}
		if s.route != nil {
			if s.placed, err = tx.Placement(ctx, s.route.ID, s.route.Revision); err != nil {
				return nil, err
			}
		}
		live, err := tx.PageResources(ctx, "", s.env, "", 1000)
		if err != nil {
			return nil, err
		}
		for i := range live {
			if live[i].UpdatedAt.After(s.updated) {
				s.updated = live[i].UpdatedAt
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// find is the website a request names, by its project's name or ID.
func (h *Handler) find(ctx context.Context, name string) (*site, error) {
	var out *site
	err := h.db.View(ctx, func(tx *store.Tx) error {
		all, err := h.sites(ctx, tx)
		if err != nil {
			return err
		}
		out = findSite(all, name)
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if out == nil {
		return nil, siteNotFound(name)
	}
	return out, nil
}

func findSite(all []site, name string) *site {
	var found *site
	for i := range all {
		if all[i].project.Name == name || all[i].project.ID == name || (all[i].rt != nil && all[i].rt.GetDomain() == name) {
			found = &all[i]
		}
	}
	return found
}

// FolderOwner resolves the owner for an audited Files operation on a saved website root.
func (h *Handler) FolderOwner(ctx context.Context, websiteID, serverID, path string) (string, error) {
	s, err := h.find(ctx, websiteID)
	if err != nil {
		return "", err
	}
	root, php := folderOf(s.spec.GetWebsite())
	if s.project.ID != websiteID || root == "" || root != path || len(s.placed) == 0 || s.placed[0] != serverID {
		return "", authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("the path or server doesn't match this website's saved folder. Reopen the website and try again"), "website_folder_changed")
	}
	spec := s.spec.GetWebsite()
	owner := spec.GetFolder().GetOwner()
	if php {
		owner = cmp.Or(spec.GetPhp().GetUser(), website.DefaultPHPUser)
	}
	if owner == "" {
		return "", nil
	}
	uid, gid, err := resource.ParseOwner(owner)
	if err != nil {
		return "", authapi.Invalid(fmt.Errorf("the website's saved folder owner is invalid, so the folder wasn't made: %w", err))
	}
	if uid == 0 || gid == 0 {
		if php {
			return "", authapi.Invalid(errors.New("the website's saved PHP user or group is root, so the folder wasn't made. Set a non-root user and group with dockwell websites update, then try again"))
		}
		// A static site's saved owner can come from its parent. Let the
		// ordinary Files operation inherit the parent as it is now.
		return "", nil
	}
	return owner, nil
}

func siteNotFound(name string) error {
	return authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no website %s. Run dockwell websites list to see them", name), "not_found")
}

// ListWebsiteRuntimes says which versions of PHP a website can run.
func (h *Handler) ListWebsiteRuntimes(context.Context, *connect.Request[dockwellv1.ListWebsiteRuntimesRequest]) (*connect.Response[dockwellv1.ListWebsiteRuntimesResponse], error) {
	res := &dockwellv1.ListWebsiteRuntimesResponse{}
	for _, r := range website.PHPRuntimes() {
		res.Runtimes = append(res.Runtimes, &dockwellv1.WebsiteRuntime{
			Id: "php", Language: "PHP", Version: r.Version, Release: r.Release, Image: r.Image,
			Extensions: slices.Clone(website.PHPExtensions), OptionalExtensions: slices.Clone(website.PHPExtensions),
		})
	}
	// And the languages an app from a folder runs on (ADR 0058).
	for _, r := range service.Runtimes() {
		lang, _ := service.LanguageOf(r.Language)
		res.Runtimes = append(res.Runtimes, &dockwellv1.WebsiteRuntime{
			Id: r.Language, Language: lang.Name, Version: r.Version, Release: r.Release, Image: r.Image,
			Install: lang.Install, Start: lang.Start, Port: lang.Port, Env: lang.EnvNames(), Retired: r.Retired,
		})
	}
	return connect.NewResponse(res), nil
}

// PreviewWebsite says what a website's web server would run, planning nothing.
func (h *Handler) PreviewWebsite(ctx context.Context, req *connect.Request[dockwellv1.PreviewWebsiteRequest]) (*connect.Response[dockwellv1.PreviewWebsiteResponse], error) {
	spec := proto.CloneOf(req.Msg.GetWebsite())
	if err := website.Check(spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	if err := h.checkSubpathUpstreams(ctx, spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	caddyValidated := false
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	if strings.TrimSpace(spec.GetCustomCaddy()) != "" && serverID != "" {
		if err := h.checkPreviewServerAccess(ctx, serverID); err != nil {
			return nil, err
		}
		ok, err := h.validateCustomCaddyOnServer(ctx, serverID, spec)
		if err != nil {
			return nil, err
		}
		caddyValidated = ok
	}
	return connect.NewResponse(&dockwellv1.PreviewWebsiteResponse{Website: spec, Config: website.Config(spec), CaddyValidated: caddyValidated}), nil
}

// checkPreviewServerAccess checks that a caller requesting server-side Caddy adapter
// validation holds admin access on the install or on at least one project placed on serverID (L2).
func (h *Handler) checkPreviewServerAccess(ctx context.Context, serverID string) error {
	c, ok := place.CallerFrom(ctx)
	if !ok {
		return nil
	}
	if place.Holds(c.Grants, place.Install) == store.RoleAdmin {
		return nil
	}
	allowed := false
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range tree.Projects {
			if place.Holds(c.Grants, place.Place{Project: p.ID}) != store.RoleAdmin {
				continue
			}
			for _, e := range p.Environments {
				for _, kind := range []string{string(route.Kind), string(service.Kind)} {
					list, err := tx.ListResources(ctx, e.ID, kind)
					if err != nil {
						return err
					}
					for i := range list {
						placed, err := tx.Placement(ctx, list[i].ID, list[i].Revision)
						if err != nil {
							return err
						}
						if slices.Contains(placed, serverID) {
							allowed = true
							return nil
						}
					}
				}
			}
		}
		return nil
	}); err != nil {
		return h.internal(ctx, err)
	}
	if !allowed {
		return connect.NewError(connect.CodePermissionDenied, errors.New("validating custom Caddy config on a server requires admin access on a project running on that server"))
	}
	return nil
}

// CreateWebsite plans a new website as a project of its own.
func (h *Handler) CreateWebsite(ctx context.Context, req *connect.Request[dockwellv1.CreateWebsiteRequest]) (*connect.Response[dockwellv1.CreateWebsiteResponse], error) {
	m := req.Msg
	domain := strings.ToLower(strings.TrimSpace(m.GetDomain()))
	if err := route.CheckDomain(domain); err != nil {
		return nil, authapi.Invalid(err)
	}
	spec := proto.CloneOf(m.GetWebsite())
	if err := website.Check(spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	if err := h.checkSubpathUpstreams(ctx, spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	if err := website.CheckRedirects(spec, domain); err != nil {
		return nil, authapi.Invalid(err)
	}
	var made []revision.Edit
	var env, name, taken string
	var refused error
	var subpathMembers []*resourcev1.NetworkMember
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		for _, d := range append([]string{domain}, spec.GetRedirectFrom()...) {
			if taken, err = h.holder(ctx, tx, tree, d, ""); err != nil || taken != "" {
				return err
			}
		}
		all, err := h.sites(ctx, tx)
		if err != nil {
			return err
		}
		root, php := folderOf(spec)
		if refused = overlaps(all, "", root, php, m.GetServers()); refused != nil {
			return nil //nolint:nilerr // the caller's mistake, which goes back to it as one, and not the store's
		}
		if subpathMembers, refused = h.resolveSubpathMembers(ctx, tx, tree, spec, m.GetServers()); refused != nil {
			return nil //nolint:nilerr // caller's mistake returned as Invalid below
		}
		if name, err = h.freeName(ctx, tx, tree.Organization.ID, website.ProjectName(domain)); err != nil {
			return err
		}
		made, env, err = h.engine.NewProject(ctx, tx, tree.Organization.ID, name, "")
		return err
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if taken != "" {
		return nil, authapi.ReasonError(connect.CodeAlreadyExists, errors.New(taken), "domain_taken")
	}
	if refused != nil {
		var cerr *connect.Error
		if errors.As(refused, &cerr) {
			return nil, cerr
		}
		return nil, authapi.Invalid(refused)
	}
	var targetServer string
	if len(m.GetServers()) > 0 {
		targetServer = m.GetServers()[0]
	}
	if _, err := h.validateCustomCaddyOnServer(ctx, targetServer, spec); err != nil {
		return nil, err
	}
	secretEdits, err := prepareBasicAuthSecrets(env, nil, spec, req.Msg.GetBasicAuthPasswords(), nil)
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	made[0].Spec = &resourcev1.Project{DisplayName: domain, Website: spec}
	front := publishedFront(website.Front{TLS: m.GetTls(), TrustedProxies: m.GetTrustedProxies(), PlainForAnyone: m.GetPlainForAnyone(), SubpathMembers: subpathMembers}, m.GetPublish())
	serving := website.Resources(spec, domain, front)
	edits := slices.Concat(secretEdits, puts(env, serving, m.GetServers(), redirectNames(serving, nil, nil)))
	// A provider that doesn't serve the new project yet serves it from this change.
	served, err := h.servedBy(ctx, m.GetPublish(), made[0].ID)
	if err != nil {
		return nil, err
	}
	edits = append(edits, served...)
	summary := cmp.Or(strings.TrimSpace(m.GetSummary()), "Add the website "+domain)
	notes := slices.Concat(folderNotes(env, spec), frontNotes(serving, nil), visitorNotes(env, nil, spec))
	c, err := h.changes.Propose(ctx, summary, edits, serversField, changes.Also{Edits: made, Notes: notes, WebsiteCustomCaddyValidated: true})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.CreateWebsiteResponse{Change: c}), nil
}

// publishedFront is a website's front with how its domain is published, where publish
// says (ADR 0104): through Cloudflare's proxy with a certificate of its own, the
// provider proves it by DNS (ADR 0088), as a proxied name can't be proven over HTTP
// at the server.
func publishedFront(front website.Front, publish *resourcev1.RoutePublish) website.Front {
	if publish == nil {
		return front
	}
	front.Publish = proto.CloneOf(publish)
	// Behind Cloudflare's proxy the internet reaches Cloudflare, not the server, so
	// the certificate comes by DNS, through the provider that publishes it (ADR 0104,
	// the review's B-H1).
	if publish.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY && front.TLS == "" {
		front.Proof = route.ProofDNS
	}
	return front
}

// domainFront changes the way in and keeps the settings it can still use.
func domainFront(was website.Front, asked *dockwellv1.WebsiteDomainFront) website.Front {
	sameWay := was.TLS == asked.GetTls() && was.Publish.GetWay() == asked.GetPublish().GetWay()
	was.TLS, was.TrustedProxies = asked.GetTls(), asked.GetTrustedProxies()
	was.Publish = nil
	if was.TLS == ingress.TLSOff {
		was.Proof = ""
		switch {
		case asked.PlainForAnyone != nil:
			was.PlainForAnyone = asked.GetPlainForAnyone()
		case asked.GetPublish().GetWay() != resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED && asked.GetPublish().GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT:
			// Behind a tunnel or Cloudflare's proxy, plain HTTP stays closed to anyone
			// at the server unless the person asks for it again.
			was.PlainForAnyone = false
		}
	} else {
		was.PlainForAnyone = false
	}
	front := publishedFront(was, asked.GetPublish())
	if sameWay {
		front.Proof = was.Proof
	}
	return front
}

// keepRedirectFronts preserves the way in for each existing alias as the site is
// edited, including the old main domain when it becomes a redirect.
func keepRedirectFronts(serving website.Serving, s *site) {
	for domain, r := range serving.Redirects {
		was := s.specs[s.redirects[domain]]
		if domain == s.rt.GetDomain() {
			was = s.rt
		}
		if was != nil {
			setRedirectFront(r, website.FrontOf(was))
		}
	}
}

func setRedirectFront(r *resourcev1.Route, front website.Front) {
	r.Tls, r.TrustedProxies, r.PlainForAnyone = front.TLS, front.TrustedProxies, front.PlainForAnyone
	r.Publish, r.Proof, r.CustomCert = front.Publish, front.Proof, proto.CloneOf(front.CustomCert)
}

// dropUncoveredRedirectPublish leaves Publish off a newly added redirect whose
// inherited provider doesn't cover that domain, so adding a name outside the
// connected zones falls back to a manual route instead of refusing with no way
// forward (review of #1203, D3).
func (h *Handler) dropUncoveredRedirectPublish(ctx context.Context, serving website.Serving, s *site, requested *dockwellv1.WebsiteDomainFront) {
	if h.DNS == nil {
		return
	}
	asked := strings.ToLower(strings.TrimSpace(requested.GetDomain()))
	for d, redir := range serving.Redirects {
		if _, had := s.redirects[d]; had || d == s.rt.GetDomain() {
			continue
		}
		if requested != nil && asked == d {
			continue
		}
		pub := redir.GetPublish()
		if pub == nil || pub.GetProvider() == "" || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
			continue
		}
		saved, err := h.DNS.Named(ctx, pub.GetProvider())
		if err != nil {
			continue
		}
		if !slices.ContainsFunc(saved.Spec.GetZones(), func(z string) bool { return dnsprovider.Covers(z, d) }) {
			redir.Publish = nil
			if redir.Proof == route.ProofDNS {
				redir.Proof = ""
			}
		}
	}
}

// servedBy is the edit that has publish's DNS provider serve project, where it
// doesn't yet: an admin's, as a provider is, so the plan shows it as its own step.
func (h *Handler) servedBy(ctx context.Context, publish *resourcev1.RoutePublish, project string) ([]*dockwellv1.Edit, error) {
	if publish.GetProvider() == "" || h.DNS == nil || project == "" {
		return nil, nil
	}
	saved, err := h.DNS.Named(ctx, publish.GetProvider())
	if err != nil {
		return nil, authapi.Invalid(fmt.Errorf("%s isn't a connected DNS provider. Connect it under Integrations, or pick another", publish.GetProvider()))
	}
	spec := dnsprovider.Serving(saved.Spec, project)
	if spec == nil {
		return nil, nil
	}
	return []*dockwellv1.Edit{{
		Resource: &dockwellv1.ResourceRef{Kind: string(dnsprovider.Kind), Name: saved.Name},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_DnsProvider{DnsProvider: spec}},
	}}, nil
}

// freeName is a project's name that nothing has, nor had: a project deleted before
// keeps its ID, and would bring back what it had.
func (h *Handler) freeName(ctx context.Context, tx *store.Tx, org, want string) (string, error) {
	name := want
	for n := 2; ; n++ {
		_, err := tx.GetResource(ctx, string(scope.ProjectKind), org, name)
		if errors.Is(err, store.ErrNotFound) {
			return name, nil
		}
		if err != nil {
			return "", err
		}
		name = want + "-" + strconv.Itoa(n)
	}
}

// UpdateWebsite plans changing what a website serves, keeping its domain.
func (h *Handler) UpdateWebsite(ctx context.Context, req *connect.Request[dockwellv1.UpdateWebsiteRequest]) (*connect.Response[dockwellv1.UpdateWebsiteResponse], error) {
	m := req.Msg
	spec := proto.CloneOf(m.GetWebsite())
	if err := website.Check(spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	if err := h.checkSubpathUpstreams(ctx, spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	s, err := h.find(ctx, m.GetId())
	if err != nil {
		return nil, err
	}
	if s.route == nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("%s has no route left to give it a domain, so there's nowhere to serve it. Delete the website, and add it again", s.project.Name), "no_route")
	}
	was := s.rt.GetDomain()
	domain := cmp.Or(strings.ToLower(strings.TrimSpace(m.GetDomain())), was)
	if domain != was {
		if err := route.CheckDomain(domain); err != nil {
			return nil, authapi.Invalid(err)
		}
		// Moving to one of its other domains, as making www the main one does,
		// takes it out of that list.
		spec.RedirectFrom = slices.DeleteFunc(spec.RedirectFrom, func(d string) bool { return strings.EqualFold(strings.TrimSpace(d), domain) })
	}
	if err := website.CheckRedirects(spec, domain); err != nil {
		return nil, authapi.Invalid(err)
	}
	// A domain the list named whose redirect a person pointed elsewhere is theirs
	// now: it leaves the list, and its route stays as they made it (ADR 0070).
	left := s.leftTheList()
	spec.RedirectFrom = slices.DeleteFunc(spec.RedirectFrom, func(d string) bool { _, gone := left[d]; return gone })
	var all []site
	var taken string
	var subpathMembers []*resourcev1.NetworkMember
	var subpathErr error
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		if all, err = h.sites(ctx, tx); err != nil {
			return err
		}
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		// A domain it serves already is its own; another is claimed as any route's,
		// and one a route beside it serves, as a person made it, is said in words.
		for _, d := range append([]string{domain}, spec.GetRedirectFrom()...) {
			if _, had := s.redirects[d]; had || d == was {
				continue
			}
			if taken = s.besideHolds(d); taken != "" {
				return nil
			}
			if taken, err = h.holder(ctx, tx, tree, d, s.env); err != nil || taken != "" {
				return err
			}
		}
		if subpathMembers, subpathErr = h.resolveSubpathMembers(ctx, tx, tree, spec, s.placed); subpathErr != nil {
			return nil //nolint:nilerr // returned as Invalid below
		}
		return nil
	}); err != nil {
		return nil, h.internal(ctx, err)
	}
	if taken != "" {
		return nil, authapi.ReasonError(connect.CodeAlreadyExists, errors.New(taken), "domain_taken")
	}
	if subpathErr != nil {
		var cerr *connect.Error
		if errors.As(subpathErr, &cerr) {
			return nil, cerr
		}
		return nil, authapi.Invalid(subpathErr)
	}
	root, php := folderOf(spec)
	if err := overlaps(all, s.project.ID, root, php, s.placed); err != nil {
		return nil, authapi.Invalid(err)
	}
	var targetServer string
	if len(s.placed) > 0 {
		targetServer = s.placed[0]
	}
	if _, err := h.validateCustomCaddyOnServer(ctx, targetServer, spec); err != nil {
		return nil, err
	}
	secretEdits, err := prepareBasicAuthSecrets(s.env, s.spec.GetWebsite(), spec, req.Msg.GetBasicAuthPasswords(), s.secrets)
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	requested := m.GetDomainFront()
	if requested != nil && m.GetPublish() != nil {
		return nil, authapi.Invalid(errors.New("choose publishing for the whole website or give one domain its own way in"))
	}
	asked := strings.ToLower(strings.TrimSpace(requested.GetDomain()))
	if requested != nil && asked != domain && !slices.Contains(spec.GetRedirectFrom(), asked) {
		return nil, authapi.Invalid(errors.New("the domain with its own way in needs to be the website's main domain or one of its redirects"))
	}
	front := publishedFront(website.FrontOf(s.rt), m.GetPublish())
	front.SubpathMembers = subpathMembers
	if requested != nil && asked == domain {
		front = domainFront(front, requested)
	}
	serving := website.Resources(spec, domain, front)
	if m.GetPublish() == nil {
		keepRedirectFronts(serving, s)
	}
	if requested != nil && asked != domain {
		redirect := serving.Redirects[asked]
		setRedirectFront(redirect, domainFront(website.FrontOf(redirect), requested))
	}
	if m.GetPublish() == nil {
		h.dropUncoveredRedirectPublish(ctx, serving, s, requested)
	}
	keepEdits(serving, s)
	served, err := h.servedBy(ctx, m.GetPublish(), s.project.ID)
	if err != nil {
		return nil, err
	}
	// A website made at its domain is named for it, and follows it.
	display := s.spec.GetDisplayName()
	if display == was {
		display = domain
	}
	edits := []*dockwellv1.Edit{{
		Resource: &dockwellv1.ResourceRef{Kind: string(scope.ProjectKind), Scope: s.org, Name: s.project.Name},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{DisplayName: display, Catalog: s.spec.GetCatalog(), Website: spec}}},
	}}
	// Secrets added/updated go before services that reference them; deleted secrets go at the end.
	var deleteSecrets []*dockwellv1.Edit
	for _, se := range secretEdits {
		if se.GetDelete() {
			deleteSecrets = append(deleteSecrets, se)
		} else {
			edits = append(edits, se)
		}
	}
	// What it makes runs where its route does, and what it has stays there.
	edits = append(edits, puts(s.env, serving, s.placed, redirectNames(serving, s.redirects, s.routes))...)
	edits = append(edits, served...)
	// Deletions run last, in reverse: its services go before the networks they
	// were on.
	for _, r := range s.networks {
		if serving.Networks[r.Name] == nil {
			edits = append(edits, &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(network.Kind), Scope: s.env, Name: r.Name}, Delete: true})
		}
	}
	edits = append(edits, deleteSecrets...)
	for _, r := range s.services {
		if serving.Services[r.Name] == nil {
			edits = append(edits, &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Scope: s.env, Name: r.Name}, Delete: true})
		}
	}
	// Only the routes its list wrote, never one a person added.
	for _, d := range slices.Sorted(maps.Keys(s.redirects)) {
		if serving.Redirects[d] == nil {
			edits = append(edits, &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: s.redirects[d]}, Delete: true})
		}
	}
	summary := cmp.Or(strings.TrimSpace(m.GetSummary()), updateSummary(s.spec.GetWebsite(), spec, was, domain))
	c, err := h.changes.Propose(ctx, summary, edits, serversField, changes.Also{
		IfNothing:                   fault.New(revision.ErrInvalid, "%s serves that already, so there's nothing to change", domain),
		Notes:                       slices.Concat(folderNotes(s.env, spec), scriptsStop(s.env, s.spec.GetWebsite(), spec), frontNotes(serving, s.redirects), leftNotes(left), visitorNotes(s.env, s.spec.GetWebsite(), spec)),
		WebsiteCustomCaddyValidated: true,
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.UpdateWebsiteResponse{Change: c}), nil
}

// DeleteWebsite plans deleting a website: its routes, its services and its project.
func (h *Handler) DeleteWebsite(ctx context.Context, req *connect.Request[dockwellv1.DeleteWebsiteRequest]) (*connect.Response[dockwellv1.DeleteWebsiteResponse], error) {
	m := req.Msg
	extra := m.GetAdditionalIds()
	if len(extra) > 49 {
		return nil, authapi.Invalid(errors.New("select up to 50 websites"))
	}
	var selected []*site
	err := h.db.View(ctx, func(tx *store.Tx) error {
		all, err := h.sites(ctx, tx)
		if err != nil {
			return err
		}
		first := findSite(all, m.GetId())
		if first == nil {
			return siteNotFound(m.GetId())
		}
		selected = append(selected, first)
		// Additional targets are checked by project ID by the API's scope guard.
		byID := make(map[string]*site, len(all))
		for i := range all {
			byID[all[i].project.ID] = &all[i]
		}
		seen := map[string]bool{first.project.ID: true}
		for _, id := range extra {
			item, ok := byID[id]
			if !ok {
				return siteNotFound(id)
			}
			if seen[id] {
				return authapi.Invalid(fmt.Errorf("website %s is listed twice. Select it once", id))
			}
			seen[id] = true
			selected = append(selected, item)
		}
		return nil
	})
	var rpcError *connect.Error
	if errors.As(err, &rpcError) {
		return nil, rpcError
	}
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	var edits []*dockwellv1.Edit
	for _, item := range selected {
		edits = append(edits, websiteDeleteEdits(item)...)
	}
	summary := strings.TrimSpace(m.GetSummary())
	if summary == "" {
		if len(selected) == 1 {
			first := selected[0]
			summary = "Delete the website " + cmp.Or(first.spec.GetDisplayName(), first.project.Name)
		} else {
			summary = fmt.Sprintf("Delete %d websites", len(selected))
		}
	}
	c, err := h.changes.Propose(ctx, summary, edits, serversField, changes.Also{})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.DeleteWebsiteResponse{Change: c}), nil
}

func websiteDeleteEdits(s *site) []*dockwellv1.Edit {
	// Deletions run in reverse: routes first, then services, networks, secrets/policies, and finally the project.
	edits := []*dockwellv1.Edit{{Resource: &dockwellv1.ResourceRef{Kind: string(scope.ProjectKind), Scope: s.org, Name: s.project.Name}, Delete: true}}
	edits = append(edits, deleteSiteExtras(s)...)
	for _, r := range s.networks {
		edits = append(edits, &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(network.Kind), Scope: s.env, Name: r.Name}, Delete: true})
	}
	for _, r := range s.services {
		edits = append(edits, &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Scope: s.env, Name: r.Name}, Delete: true})
	}
	for _, r := range s.routes {
		edits = append(edits, &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: r.Name}, Delete: true})
	}
	return edits
}

// puts are the edits that make an environment hold what serves a website: its
// networks, then its services, as they join them, then the route, as it sends to
// them.
func puts(env string, serving website.Serving, servers []string, redirects map[string]string) []*dockwellv1.Edit {
	var out []*dockwellv1.Edit
	for _, name := range slices.Sorted(maps.Keys(serving.Networks)) {
		out = append(out, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(network.Kind), Scope: env, Name: name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Network{Network: serving.Networks[name]}},
			Servers:  servers,
		})
	}
	for _, name := range slices.Sorted(maps.Keys(serving.Services)) {
		out = append(out, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(service.Kind), Scope: env, Name: name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: serving.Services[name]}},
			Servers:  servers,
		})
	}
	out = append(out, &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: env, Name: website.RouteName},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: serving.Route}},
		Servers:  servers,
	})
	// Its redirects after it, as each lands on its domain.
	for _, d := range slices.Sorted(maps.Keys(serving.Redirects)) {
		out = append(out, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: env, Name: redirects[d]},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: serving.Redirects[d]}},
			Servers:  servers,
		})
	}
	return out
}

// redirectNames names the routes serving's redirects take, by domain: one the
// list wrote keeps its name, and a new one takes its domain's, with a number when
// a route in the environment has that already.
func redirectNames(serving website.Serving, had map[string]string, routes []store.Resource) map[string]string {
	taken := map[string]bool{website.RouteName: true}
	for i := range routes {
		taken[routes[i].Name] = true
	}
	out := map[string]string{}
	for _, d := range slices.Sorted(maps.Keys(serving.Redirects)) {
		if name, ok := had[d]; ok {
			out[d] = name
			continue
		}
		want := website.RedirectName(d)
		name := want
		for n := 2; taken[name]; n++ {
			name = want + "-" + strconv.Itoa(n)
		}
		taken[name] = true
		out[d] = name
	}
	return out
}

// updateSummary says what an update changes, for the timeline.
func updateSummary(was, is *resourcev1.Website, from, to string) string {
	if from != to {
		return "Move the website " + from + " to " + to
	}
	a, b := proto.CloneOf(was), proto.CloneOf(is)
	a.RedirectFrom, b.RedirectFrom = nil, nil
	if proto.Equal(a, b) {
		return "Change the domains that redirect to " + to
	}
	return "Change what " + to + " serves"
}

// serversField is the request's field for a choice of server.
func serversField(choice *scope.ChoiceError, _ string) string {
	if choice.Level == scope.ServerLevel {
		return "servers"
	}
	return ""
}

func (h *Handler) decode(ctx context.Context, tx *store.Tx, r store.Resource) (proto.Message, error) {
	return h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
}

func (h *Handler) internal(ctx context.Context, err error) error {
	var said *connect.Error
	if errors.As(err, &said) {
		return said
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	h.logger.ErrorContext(ctx, "website call failed", slog.String("error", err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't complete the request; try again, and check its logs if it keeps failing"))
}

// holder says who serves a domain already, in words for whoever asked for it, or
// nothing when it's free. A website takes the whole of its domain, so a route to
// any path of it holds it. Routes in the environment except are the website's own.
func (h *Handler) holder(ctx context.Context, tx *store.Tx, tree scope.Tree, domain, except string) (string, error) {
	routes, err := tx.ListKind(ctx, string(route.Kind))
	if err != nil {
		return "", err
	}
	for i := range routes {
		if routes[i].Scope == except {
			continue
		}
		spec, err := h.decode(ctx, tx, routes[i])
		if err != nil {
			return "", err
		}
		rt := spec.(*resourcev1.Route)
		if rt.GetDomain() != domain {
			continue
		}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				if e.ID != routes[i].Scope {
					continue
				}
				r, err := tx.GetResource(ctx, string(scope.ProjectKind), tree.Organization.ID, p.Name)
				if err != nil {
					return "", err
				}
				ps, err := h.decode(ctx, tx, r)
				if err != nil {
					return "", err
				}
				project, _ := ps.(*resourcev1.Project)
				name := cmp.Or(project.GetDisplayName(), p.Name)
				switch {
				case !readsProject(ctx, p.ID):
					// Words that name nothing of what's out of reach, as the claims check's (ADR 0048).
					return domain + " is in use by a project you can't see. Use another domain, or ask an admin", nil
				case rt.GetRedirect() != nil:
					to := rt.GetRedirect().GetTo()
					if u, err := url.Parse(to); err == nil && u.Host != "" {
						to = u.Host + strings.TrimSuffix(u.EscapedPath(), "/")
					}
					return fmt.Sprintf("%s redirects to %s already. Stop sending it there first, or use another domain", domain, to), nil
				case project.GetWebsite() != nil:
					return domain + " is a website already. Open it in Websites, or use another domain", nil
				case rt.GetService() != "":
					return fmt.Sprintf("%s is the domain of the app %s in %s already. Open it, or use another domain", domain, rt.GetService(), name), nil
				default:
					return fmt.Sprintf("%s is the domain of a port on a server, from %s, already. Open it in Domains, or use another domain", domain, name), nil
				}
			}
		}
		return domain + " is served already. Open it in Domains, or use another domain", nil
	}
	return "", nil
}

// readsProject says whether the caller may read a project, by ID: a role on the
// whole install reads every one.
func readsProject(ctx context.Context, project string) bool {
	c, ok := place.CallerFrom(ctx)
	if !ok || place.Holds(c.Grants, place.Install) != "" {
		return true
	}
	return place.Holds(c.Grants, place.Place{Project: project}) != ""
}

// reach fills in what each website's server last found of what it sends to,
// asking again what's older than reachFresh, and waiting a moment for what has no
// answer yet.
func (h *Handler) reach(ctx context.Context, sites []*dockwellv1.WebsiteInfo) {
	var waits []chan struct{}
	for _, w := range sites {
		call, key, ok := probeOf(w)
		if !ok {
			continue
		}
		if done := h.ask(key, call); done != nil {
			waits = append(waits, done)
		}
	}
	if len(waits) > 0 {
		timer := time.NewTimer(reachWait)
		defer timer.Stop()
	wait:
		for _, done := range waits {
			select {
			case <-done:
			case <-timer.C:
				break wait
			case <-ctx.Done():
				break wait
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range sites {
		if _, key, ok := probeOf(w); ok {
			if e := h.reached[key]; e != nil && e.got != nil {
				w.Reach = proto.CloneOf(e.got)
			}
		}
	}
}

// probeOf is what a website's server would ask, and the key its answer is kept
// by.
func probeOf(w *dockwellv1.WebsiteInfo) (*agentv1.ProbeCall, reachKey, bool) {
	if w.GetServerId() == "" || w.GetSpec().GetPaused() {
		return nil, reachKey{}, false
	}
	p := w.GetSpec().GetProxy()
	switch {
	case p.GetPort() != 0:
		return &agentv1.ProbeCall{Target: &agentv1.ProbeCall_Port{Port: p.GetPort()}}, reachKey{w.GetServerId(), "port:" + strconv.Itoa(int(p.GetPort()))}, true
	case p.GetUrl() != "":
		return &agentv1.ProbeCall{Target: &agentv1.ProbeCall_Url{Url: p.GetUrl() + "/"}}, reachKey{w.GetServerId(), "url:" + p.GetUrl()}, true
	}
	return nil, reachKey{}, false
}

// ask starts asking a server, unless what it found is fresh or it's being asked
// now. It returns what to wait on when there's no answer yet to list.
func (h *Handler) ask(key reachKey, call *agentv1.ProbeCall) chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.reached[key]
	if e == nil {
		e = &reachEntry{}
		h.reached[key] = e
	}
	switch {
	case e.done != nil:
	case time.Since(e.at) < reachFresh:
		return nil
	default:
		e.done = make(chan struct{})
		go h.probe(key, call, e.done)
	}
	if e.got == nil {
		return e.done
	}
	return nil
}

// probe asks a server, and keeps what it found. A server that isn't connected, or
// an agent too old to know the call, leaves nothing to list.
func (h *Handler) probe(key reachKey, call *agentv1.ProbeCall, done chan struct{}) {
	defer close(done)
	var got *dockwellv1.WebsiteReach
	if h.agents != nil {
		h.probing <- struct{}{}
		if session, ok := h.agents.Session(key.server); ok {
			ctx, cancel := context.WithTimeout(context.Background(), agentapi.ProbeTimeout)
			r, err := session.Probe(ctx, call)
			cancel()
			if err == nil {
				got = &dockwellv1.WebsiteReach{Answered: r.GetAnswered(), Said: r.GetSaid(), CheckTime: timestamppb.Now()}
			}
		}
		<-h.probing
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.reached[key]
	e.at, e.done = time.Now(), nil
	if got != nil {
		e.got = got
	}
}

// publishesRoute reports whether Dockwell publishes r at a DNS provider (through
// a tunnel, Cloudflare's proxy, or DNS-only records) rather than leaving routing
// to a manual front.
func publishesRoute(r *resourcev1.Route) bool {
	w := r.GetPublish().GetWay()
	return w != resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED && w != resourcev1.RouteWay_ROUTE_WAY_FRONT
}

// folderNotes say, in the plan, that a website's folder is made with its owner when
// it isn't there, as the agent does before its services start.
// frontNotes says, of each other domain a change adds to a site behind a manual
// tunnel or proxy, that it answers only once what's in front sends it here too
// (ADR 0070): a redirect behind a front Dockwell doesn't manage needs a manual
// rule there, whereas one Dockwell publishes (ADR 0104) is written in the same
// plan. had are the domains its list wrote before.
func frontNotes(serving website.Serving, had map[string]string) []revision.Note {
	r := serving.Route
	mainManualFront := r.GetTls() == ingress.TLSOff && !r.GetPlainForAnyone() && !publishesRoute(r)
	var out []revision.Note
	for _, d := range slices.Sorted(maps.Keys(serving.Redirects)) {
		if _, ok := had[d]; ok {
			continue
		}
		redir := serving.Redirects[d]
		if redir.GetTls() != ingress.TLSOff || redir.GetPlainForAnyone() || publishesRoute(redir) {
			continue
		}
		msg := fmt.Sprintf("%s is behind your tunnel or proxy. It answers only once that sends it here: add %s there too", d, d)
		if mainManualFront {
			msg = fmt.Sprintf("%s is behind your tunnel or proxy, as %s is. It answers only once that sends it here: add %s there too", d, r.GetDomain(), d)
		}
		out = append(out, revision.Note{
			Reason:  "add_to_front",
			Message: msg,
			Names:   []string{d},
		})
	}
	return out
}

func folderNotes(env string, w *resourcev1.Website) []revision.Note {
	root, owner, whose := w.GetFolder().GetRoot(), w.GetFolder().GetOwner(), ","
	if p := w.GetPhp(); p != nil {
		root, owner, whose = p.GetRoot(), p.GetUser(), ", the user PHP runs as,"
	}
	if owner == "" {
		return nil
	}
	return []revision.Note{{
		Reason:  "makes_folder",
		Message: fmt.Sprintf("%s is made, owned by %s%s if it isn't there. A folder that's there keeps its owner", root, owner, whose),
		Ref:     resource.Ref{Kind: service.Kind, Scope: env, Name: website.WebService},
		Names:   []string{root, owner},
	}}
}

// scriptsStop says, in the plan, that a PHP website that becomes files in a folder
// runs its scripts no more, and hides them, as their source would be sent otherwise.
func scriptsStop(env string, was, is *resourcev1.Website) []revision.Note {
	if was.GetPhp() == nil || is.GetFolder() == nil {
		return nil
	}
	return []revision.Note{{
		Reason:  "scripts_stop",
		Message: "Its scripts stop running, and are hidden. What ends .php answers 404, and so does an address its PHP answered with no file of its own",
		Ref:     resource.Ref{Kind: service.Kind, Scope: env, Name: website.WebService},
	}}
}

// overlaps says whether a website's folder holds another's, or sits in one, where
// either runs PHP, which writes in its folder, on a server they share: one site's
// code could then change the other's files. It names the other website.
func overlaps(all []site, self, root string, php bool, servers []string) error {
	if root == "" {
		return nil
	}
	for i := range all {
		o := &all[i]
		other, otherPHP := folderOf(o.spec.GetWebsite())
		if o.project.ID == self || other == "" || (!php && !otherPHP) {
			continue
		}
		if len(servers) > 0 && len(o.placed) > 0 && !slices.ContainsFunc(servers, func(s string) bool { return slices.Contains(o.placed, s) }) {
			continue
		}
		name := cmp.Or(o.spec.GetDisplayName(), o.project.Name)
		switch {
		case root == other:
			return fmt.Errorf("%s is the folder of %s already, which %s. Give each website a folder of its own", root, name, runsPHP(otherPHP))
		case within(root, other):
			return fmt.Errorf("%s is inside %s, the folder of %s, which %s. Give each website a folder of its own, beside the other's", root, other, name, runsPHP(otherPHP))
		case within(other, root):
			return fmt.Errorf("%s holds %s, the folder of %s, which %s. Give each website a folder of its own, beside the other's", root, other, name, runsPHP(otherPHP))
		}
	}
	return nil
}

func runsPHP(php bool) string {
	if php {
		return "runs PHP, and its code could change this one's files"
	}
	return "this one's PHP could change"
}

// folderOf is a website's folder, and whether it runs PHP. Empty for one with none.
func folderOf(w *resourcev1.Website) (string, bool) {
	if p := w.GetPhp(); p != nil {
		return p.GetRoot(), true
	}
	return w.GetFolder().GetRoot(), false
}

// within reports a folder inside another.
func within(inner, outer string) bool {
	return strings.HasPrefix(inner, strings.TrimSuffix(outer, "/")+"/")
}
