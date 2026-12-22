// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

// LookWait bounds one look at whether a server serves a fleet domain, all its
// paths together: the control plane's own looks and an agent's look for it
// (ADR 0147) wait the same, so they can't disagree on a slow answer.
const LookWait = 3 * time.Second

// LookPaths are the paths a look at a fleet domain asks for: each of its fleet
// routes' paths, with a leading slash, or the root where it has none.
func LookPaths(paths []string) []string {
	if len(paths) == 0 {
		return []string{"/"}
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		out = append(out, p)
	}
	return out
}

// LookURL is what a look asks for at path: the domain's own name, over HTTPS.
func LookURL(domain, path string) string {
	return (&url.URL{Scheme: "https", Host: domain, Path: path}).String()
}

// LookAnswer judges one answer to a look at whether a server serves a fleet
// domain as a visitor finds it (ADR 0120): the route answered, not the proxy for
// what no route covers, which says so in NoSiteHeader, and not with a 502, 503 or
// 504, which is what a route with nothing behind it, or one held or closed,
// answers. The control plane's looks and an agent's look for it (ADR 0147) both
// judge by it, so a look from another server counts as the control plane's own.
// why says, in a few words, why an answer isn't serving.
func LookAnswer(status int, header http.Header) (serving bool, why string) {
	switch {
	case header.Get(NoSiteHeader) != "":
		return false, "no route there serves it"
	case status == http.StatusBadGateway, status == http.StatusServiceUnavailable, status == http.StatusGatewayTimeout:
		return false, "it answered " + http.StatusText(status)
	}
	return true, ""
}
