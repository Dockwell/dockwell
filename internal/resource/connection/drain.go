// SPDX-License-Identifier: AGPL-3.0-only

package connection

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
)

// DrainURL returns the complete ingest endpoint, or empty for other kinds.
func DrainURL(c *r.ConnectionSpec) string {
	if c.GetLoki() != nil {
		return c.GetLoki().GetUrl()
	}
	return c.GetOtlp().GetUrl()
}

var headerName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,62}$`)

func checkDrain(c *r.ConnectionSpec) error {
	if (c.GetKind() == r.LinkKind_LINK_KIND_LOKI) != (c.GetLoki() != nil) || (c.GetKind() == r.LinkKind_LINK_KIND_OTLP) != (c.GetOtlp() != nil) || (c.GetLoki() != nil) == (c.GetOtlp() != nil) || c.GetCustom() != nil || c.GetS3() != nil || c.GetSmtp() != nil || c.GetShared() || c.GetSharedWithPreviews() {
		return errors.New("choose a dedicated Loki or OTLP connection that no app shares")
	}
	u, err := url.Parse(DrainURL(c))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || len(u.String()) > 2048 || netguard.Forbidden(u.Host, netguard.Options{Private: true}) != "" {
		return errors.New("use a reachable HTTPS ingest URL without credentials, a query or a fragment")
	}
	if p := c.GetOtlp().GetProtocol(); p != "" && p != "http/protobuf" && p != "grpc" {
		return errors.New("choose http/protobuf or grpc as the OTLP protocol")
	}
	m := c.GetLoki()
	if strings.ContainsAny(m.GetUser()+m.GetTenant()+m.GetPassword(), "\r\n\x00") || strings.Contains(m.GetUser(), ":") || len(m.GetUser())+len(m.GetPassword())+len(m.GetTenant()) > 8192 {
		return errors.New("use a single line for each Loki credential")
	}
	seen := map[string]bool{"host": true, "content-length": true, "content-type": true, "content-encoding": true, "connection": true, "transfer-encoding": true, "te": true, "trailer": true, "upgrade": true, "expect": true}
	size := 0
	for _, h := range c.GetOtlp().GetHeaders() {
		name := strings.ToLower(h.GetName())
		size += len(name) + len(h.GetValue())
		if !headerName.MatchString(name) || seen[name] || strings.HasPrefix(name, "proxy-") || strings.ContainsAny(h.GetValue(), "\r\n\x00") || size > 8192 {
			return errors.New("use distinct OTLP authentication headers on one line each, up to 8 KiB in all")
		}
		seen[name] = true
	}
	return checkReach(c)
}

func newDrain(c *r.ConnectionSpec) error {
	if c.GetLoki().GetUser() != "" && c.GetLoki().GetPassword() == "" {
		return errors.New("enter the Loki password")
	}
	for _, h := range c.GetOtlp().GetHeaders() {
		if h.GetValue() == "" {
			return errors.New("enter every OTLP header value")
		}
	}
	return nil
}

func keepDrain(was, is *r.ConnectionSpec) (resource.Kept, error) {
	missing := errors.New("the destination changed. Enter the ingest key again")
	if was.GetKind() != is.GetKind() {
		return resource.Kept{}, missing
	}
	same := DrainURL(was) == DrainURL(is) && was.GetLoki().GetTenant() == is.GetLoki().GetTenant() && was.GetOtlp().GetProtocol() == is.GetOtlp().GetProtocol()
	kept := resource.Kept{Reason: "kept_key", Words: "keeps the key saved for this endpoint"}
	if m := is.GetLoki(); m != nil {
		if m.GetPassword() != "" || was.GetLoki().GetPassword() == "" && m.GetUser() == "" {
			return resource.Kept{}, nil
		}
		if !same || m.GetUser() != "" {
			return resource.Kept{}, missing
		}
		m.User, m.Password = was.GetLoki().GetUser(), was.GetLoki().GetPassword()
		return kept, nil
	}
	from, to := was.GetOtlp().GetHeaders(), is.GetOtlp().GetHeaders()
	if len(from) > 0 && len(to) == 0 {
		return resource.Kept{}, missing
	}
	if newDrain(is) == nil {
		return resource.Kept{}, nil
	}
	if !same || len(from) != len(to) {
		return resource.Kept{}, missing
	}
	for i, h := range to {
		if h.GetName() != from[i].GetName() {
			return resource.Kept{}, missing
		}
	}
	for i, h := range to {
		if h.GetValue() == "" {
			h.Value = from[i].GetValue()
		}
	}
	return kept, nil
}

// DrainHeldByApp recognizes raw secrets and tokens in authorization headers.
func DrainHeldByApp(c *r.ConnectionSpec, values []string) bool {
	keys := []string{c.GetLoki().GetPassword()}
	for _, h := range c.GetOtlp().GetHeaders() {
		keys = append(keys, h.GetValue(), strings.TrimPrefix(h.GetValue(), "Bearer "))
	}
	for _, key := range keys {
		if key != "" {
			for _, v := range values {
				if v == key {
					return true
				}
			}
		}
	}
	return false
}
