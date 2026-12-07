// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/resource"
)

// checkedSummary only keeps a message when it describes the edits Dockwell
// plans and renders exactly the stored English. The caller still owns its text.
func checkedSummary(summary string, message *v1.ChangeSummary, refs []resource.Ref, items []item, notes []Note) *v1.ChangeSummary {
	kind := message.GetKind()
	for _, ref := range refs {
		at := slices.IndexFunc(items, func(it item) bool { return it.ref == ref })
		if at < 0 {
			continue
		}
		it := &items[at]
		if !summaryShape(kind, it.ref.Kind, refs) {
			continue
		}
		candidate := editSummary(kind, it, notes)
		if candidate != nil && proto.Equal(candidate, message) && changesummary.English(candidate) == summary {
			return candidate
		}
	}
	return nil
}

func summaryShape(kind v1.ChangeSummaryKind, target resource.Kind, refs []resource.Ref) bool {
	switch kind {
	case changesummary.BuildApp, changesummary.RunImage, changesummary.RunFolder:
		return target == "service" && !slices.ContainsFunc(refs, func(ref resource.Ref) bool {
			return ref.Kind != "volume" && ref.Kind != "service"
		}) && countEditsOfKind(refs, "service") == 1
	case changesummary.RouteDomain, changesummary.RouteFollowedDomain, changesummary.RedirectDomain:
		return target == "route" && countEditsOfKind(refs, "route") == len(refs)
	default:
		return len(refs) == 1
	}
}

func countEditsOfKind(refs []resource.Ref, kind resource.Kind) int {
	n := 0
	for _, ref := range refs {
		if ref.Kind == kind {
			n++
		}
	}
	return n
}

func editSummary(kind v1.ChangeSummaryKind, it *item, notes []Note) *v1.ChangeSummary {
	name := it.ref.Name
	parts := map[string]string{"name": name}
	svc, _ := it.spec.(*resourcev1.Service)
	route, _ := it.spec.(*resourcev1.Route)
	switch kind {
	case changesummary.BuildApp, changesummary.RunImage, changesummary.RunFolder:
		if it.current != nil || svc.GetApp() == nil {
			return nil
		}
		switch kind {
		case changesummary.BuildApp:
			parts["repository"] = repositoryInSummary(svc.GetBuild().GetGit().GetUrl())
		case changesummary.RunImage:
			if svc.GetBuild() != nil || svc.GetRuntime() != nil {
				return nil
			}
			parts["image"] = svc.GetApp().GetImage()
		default: // RunFolder
			parts["path"] = svc.GetRuntime().GetFolder()
		}
	case changesummary.RouteDomain:
		parts = map[string]string{"domain": route.GetDomain(), "service": route.GetService()}
	case changesummary.RedirectDomain:
		parts = map[string]string{"domain": route.GetDomain(), "target": route.GetRedirect().GetTo()}
	case changesummary.RouteFollowedDomain:
		for i := range notes {
			note := &notes[i]
			m := note.AddressSummary
			if m != nil && note.Ref.Scope == it.ref.Scope && m.GetParts()["domain"] == route.GetDomain() &&
				m.GetParts()["service"] == route.GetService() {
				return m
			}
		}
		return nil
	case changesummary.AddDNSProvider:
		if it.ref.Kind != "dns.provider" || it.current != nil || it.spec == nil {
			return nil
		}
	case changesummary.RunScheduledTask:
		if it.ref.Kind != "task" || it.current != nil || it.spec == nil {
			return nil
		}
	case changesummary.ResourceAction:
		verb := "update"
		switch {
		case it.spec == nil:
			verb = "delete"
		case it.current == nil:
			verb = "create"
		}
		parts = map[string]string{"verb": verb, "kind": string(it.ref.Kind), "name": cmp.Or(route.GetDomain(), name)}
	default:
		return nil
	}
	return changesummary.New(kind, parts)
}

var (
	scpRepository = regexp.MustCompile(`^[\w.-]+@([^:/]+):(.+)$`)
	sshRepository = regexp.MustCompile(`^ssh://(?:[^/@]+@)?`)
)

func repositoryInSummary(url string) string {
	url = strings.TrimSpace(url)
	if parts := scpRepository.FindStringSubmatch(url); parts != nil {
		url = parts[1] + "/" + parts[2]
	} else {
		url = sshRepository.ReplaceAllString(strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://"), "")
	}
	return strings.TrimSuffix(strings.TrimRight(url, "/"), ".git")
}

// wrappedSummary carries the original message when the old plan had one.
func wrappedSummary(kind v1.ChangeSummaryKind, plan *Plan) *v1.ChangeSummary {
	if plan == nil {
		return nil
	}
	return changesummary.Wrap(kind, plan.SummaryMessage)
}
