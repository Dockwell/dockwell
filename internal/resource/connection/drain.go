// SPDX-License-Identifier: AGPL-3.0-only

package connection

import (
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/drain/datadog"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
)

// DrainURL returns where a drain connection sends, its complete ingest URL or
// tls://host:port for syslog, or empty for other kinds.
func DrainURL(c *r.ConnectionSpec) string {
	if !IsDrain(c) {
		return ""
	}
	return drain.Endpoint(c)
}

// IsDrain says a connection is one of the kinds a drain sends to (ADR 0141
// section 2).
func IsDrain(c *r.ConnectionSpec) bool {
	return len(drainKinds(c)) > 0 || drainKind(c.GetKind())
}

func drainKind(k r.LinkKind) bool {
	switch k {
	case r.LinkKind_LINK_KIND_OTLP, r.LinkKind_LINK_KIND_LOKI, r.LinkKind_LINK_KIND_DATADOG, r.LinkKind_LINK_KIND_SYSLOG, r.LinkKind_LINK_KIND_HTTPS_JSON:
		return true
	case r.LinkKind_LINK_KIND_UNSPECIFIED, r.LinkKind_LINK_KIND_S3, r.LinkKind_LINK_KIND_SMTP, r.LinkKind_LINK_KIND_CUSTOM:
	}
	return false
}

// drainKinds lists the kinds whose parts the connection holds.
func drainKinds(c *r.ConnectionSpec) []r.LinkKind {
	var out []r.LinkKind
	for _, k := range []struct {
		kind r.LinkKind
		set  bool
	}{
		{r.LinkKind_LINK_KIND_OTLP, c.GetOtlp() != nil},
		{r.LinkKind_LINK_KIND_LOKI, c.GetLoki() != nil},
		{r.LinkKind_LINK_KIND_DATADOG, c.GetDatadog() != nil},
		{r.LinkKind_LINK_KIND_SYSLOG, c.GetSyslog() != nil},
		{r.LinkKind_LINK_KIND_HTTPS_JSON, c.GetHttpsJson() != nil},
	} {
		if k.set {
			out = append(out, k.kind)
		}
	}
	return out
}

var headerName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,62}$`)

// sdName says s is a structured data element's ID or a parameter's name, as
// RFC 5424 has them: printable US-ASCII but =, space, ] and ", at most 32.
func sdName(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for i := range len(s) {
		if c := s[i]; c < 33 || c > 126 || c == '=' || c == ']' || c == '"' {
			return false
		}
	}
	return true
}

// reserved are the headers every drain request sets itself. A format's own,
// as JSON lines' signature, are reserved for that format alone: an OTLP
// connection to Datadog's OTLP intake sends DD-API-KEY itself.
var reserved = map[string]bool{"host": true, "content-length": true, "content-type": true, "content-encoding": true, "connection": true, "transfer-encoding": true, "te": true, "trailer": true, "upgrade": true, "expect": true}

// validHost says host is a DNS name or an IP address, and nothing more: no
// port, whitespace, control character or URL part, and no empty label.
func validHost(host string) bool {
	if _, err := netip.ParseAddr(host); err == nil {
		return !strings.Contains(host, "%")
	}
	// A fully qualified name may end in its root's dot.
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			if c := label[i]; (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func oneLine(values ...string) bool {
	for _, v := range values {
		if strings.ContainsAny(v, "\r\n\x00") {
			return false
		}
	}
	return true
}

func checkHTTPS(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || len(u.String()) > 2048 || netguard.Forbidden(u.Host, netguard.Options{Private: true}) != "" {
		return errors.New("use a reachable HTTPS ingest URL without credentials, a query or a fragment")
	}
	return nil
}

func checkDrain(c *r.ConnectionSpec) error {
	kinds := drainKinds(c)
	if len(kinds) != 1 || kinds[0] != c.GetKind() || c.GetCustom() != nil || c.GetS3() != nil || c.GetSmtp() != nil || c.GetShared() || c.GetSharedWithPreviews() {
		return errors.New("choose a dedicated Loki, OTLP, Datadog, syslog or JSON lines connection that no app shares")
	}
	var err error
	switch kinds[0] {
	case r.LinkKind_LINK_KIND_DATADOG:
		err = checkDatadog(c.GetDatadog())
	case r.LinkKind_LINK_KIND_SYSLOG:
		err = checkSyslog(c.GetSyslog())
	case r.LinkKind_LINK_KIND_HTTPS_JSON:
		err = checkJSONL(c.GetHttpsJson())
	default:
		err = checkOTLPOrLoki(c)
	}
	if err != nil {
		return err
	}
	return checkReach(c)
}

func checkOTLPOrLoki(c *r.ConnectionSpec) error {
	if err := checkHTTPS(DrainURL(c)); err != nil {
		return err
	}
	if p := c.GetOtlp().GetProtocol(); p != "" && p != "http/protobuf" && p != "grpc" {
		return errors.New("choose http/protobuf or grpc as the OTLP protocol")
	}
	m := c.GetLoki()
	if !oneLine(m.GetUser(), m.GetTenant(), m.GetPassword()) || strings.Contains(m.GetUser(), ":") || len(m.GetUser())+len(m.GetPassword())+len(m.GetTenant()) > 8192 {
		return errors.New("use a single line for each Loki credential")
	}
	seen := map[string]bool{}
	size := 0
	for _, h := range c.GetOtlp().GetHeaders() {
		name := strings.ToLower(h.GetName())
		size += len(name) + len(h.GetValue())
		if !headerName.MatchString(name) || seen[name] || reserved[name] || strings.HasPrefix(name, "proxy-") || !oneLine(h.GetValue()) || size > 8192 {
			return errors.New("use distinct OTLP authentication headers on one line each, up to 8 KiB in all")
		}
		seen[name] = true
	}
	return nil
}

func checkDatadog(d *r.ConnectionDatadog) error {
	if !slices.Contains(datadog.Sites, d.GetSite()) {
		return errors.New("choose a Datadog site, such as datadoghq.com or datadoghq.eu")
	}
	if !oneLine(d.GetApiKey()) || len(d.GetApiKey()) > 512 {
		return errors.New("paste the Datadog API key on one line")
	}
	return nil
}

func checkSyslog(s *r.ConnectionSyslog) error {
	// An internationalized name is kept as the Punycode that DNS and TLS use.
	if strings.ContainsFunc(s.GetHost(), func(c rune) bool { return c >= utf8.RuneSelf }) {
		ascii, err := idna.Lookup.ToASCII(s.GetHost())
		if err != nil {
			return errors.New("enter the syslog host as Punycode, such as xn--bcher-kva.example.com")
		}
		s.Host = ascii
	}
	host := s.GetHost()
	if !validHost(host) || s.GetPort() == 0 || s.GetPort() > 65535 ||
		netguard.Forbidden(net.JoinHostPort(host, strconv.FormatUint(uint64(s.GetPort()), 10)), netguard.Options{Private: true}) != "" {
		return errors.New("use a reachable syslog host and its TLS port, such as logs.example.com and 6514")
	}
	if ca := s.GetCa(); ca != "" && (len(ca) > drain.MaxSyslogCA || !x509.NewCertPool().AppendCertsFromPEM([]byte(ca))) {
		return errors.New("paste the CA as PEM, at most 16 KiB, or leave it empty to trust public roots")
	}
	// A token goes in an element of its own, which needs both its names, and
	// never Dockwell's (RFC 5424's SD-NAMEs).
	if s.GetToken() != "" || s.GetTokenElement() != "" || s.GetTokenParam() != "" {
		if !sdName(s.GetTokenElement()) || !sdName(s.GetTokenParam()) || strings.HasPrefix(s.GetTokenElement(), "dockwell@") {
			return errors.New("name the token's structured data element and parameter, such as logtail@11993 and source_token")
		}
	}
	if !oneLine(s.GetToken()) || len(s.GetToken()) > 256 {
		return errors.New("paste the token on one line, at most 256 characters")
	}
	return nil
}

func checkJSONL(j *r.ConnectionHttpsJson) error {
	if err := checkHTTPS(j.GetUrl()); err != nil {
		return err
	}
	if h := strings.ToLower(j.GetHeader()); h != "" && (!headerName.MatchString(h) || reserved[h] || h == "dockwell-signature" || strings.HasPrefix(h, "proxy-")) {
		return errors.New("use a header such as Authorization, not one the request sets itself")
	}
	if !oneLine(j.GetValue(), j.GetSecret()) || len(j.GetValue())+len(j.GetSecret()) > 8192 {
		return errors.New("use a single line for the header's value and the signing secret")
	}
	return nil
}

func newDrain(c *r.ConnectionSpec) error {
	switch {
	case c.GetLoki().GetUser() != "" && c.GetLoki().GetPassword() == "":
		return errors.New("enter the Loki password")
	case c.GetDatadog() != nil && c.GetDatadog().GetApiKey() == "":
		return errors.New("enter the Datadog API key")
	case c.GetSyslog().GetTokenElement() != "" && c.GetSyslog().GetToken() == "":
		return errors.New("enter the syslog token")
	case c.GetHttpsJson().GetHeader() != "" && c.GetHttpsJson().GetValue() == "":
		return errors.New("enter the header's value")
	}
	for _, h := range c.GetOtlp().GetHeaders() {
		if h.GetValue() == "" {
			return errors.New("enter every OTLP header value")
		}
	}
	return nil
}

// sameDestination says an edit keeps everything a connection's secrets were
// saved for: the URL, protocol and tenant, the site, the host, port and CA,
// and the names of what carries them (ADR 0141 section 6).
func sameDestination(was, is *r.ConnectionSpec) bool {
	ws, is3 := was.GetSyslog(), is.GetSyslog()
	return DrainURL(was) == DrainURL(is) && was.GetLoki().GetTenant() == is.GetLoki().GetTenant() && was.GetOtlp().GetProtocol() == is.GetOtlp().GetProtocol() &&
		was.GetDatadog().GetSite() == is.GetDatadog().GetSite() &&
		ws.GetCa() == is3.GetCa() && ws.GetTokenElement() == is3.GetTokenElement() && ws.GetTokenParam() == is3.GetTokenParam() &&
		strings.EqualFold(was.GetHttpsJson().GetHeader(), is.GetHttpsJson().GetHeader())
}

func keepDrain(was, is *r.ConnectionSpec) (resource.Kept, error) {
	missing := errors.New("the destination changed. Enter the ingest key again")
	if was.GetKind() != is.GetKind() {
		return resource.Kept{}, missing
	}
	same := sameDestination(was, is)
	kept := resource.Kept{Reason: "kept_key", Words: "keeps the key saved for this endpoint"}
	// fill takes a saved secret where the edit left it out, while the
	// destination stays: whether it filled one, or refused.
	fill := func(dst *string, saved string) (bool, error) {
		if *dst != "" || saved == "" {
			return false, nil
		}
		if !same {
			return false, missing
		}
		*dst = saved
		return true, nil
	}
	switch {
	case is.GetDatadog() != nil:
		ok, err := fill(&is.GetDatadog().ApiKey, was.GetDatadog().GetApiKey())
		return keptIf(ok, kept), err
	case is.GetSyslog() != nil:
		ok, err := fill(&is.GetSyslog().Token, was.GetSyslog().GetToken())
		if is.GetSyslog().GetTokenElement() == "" {
			is.GetSyslog().Token = ""
			return resource.Kept{}, nil
		}
		return keptIf(ok, kept), err
	case is.GetHttpsJson() != nil:
		j, w := is.GetHttpsJson(), was.GetHttpsJson()
		a := false
		if j.GetHeader() == "" {
			j.Value = ""
		} else if ok, err := fill(&j.Value, w.GetValue()); err != nil {
			return resource.Kept{}, err
		} else {
			a = ok
		}
		b, err := fill(&j.Secret, w.GetSecret())
		return keptIf(a || b, kept), err
	}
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

func keptIf(ok bool, kept resource.Kept) resource.Kept {
	if ok {
		return kept
	}
	return resource.Kept{}
}

// DrainHeldByApp recognizes raw secrets and tokens in authorization headers.
func DrainHeldByApp(c *r.ConnectionSpec, values []string) bool {
	keys := []string{c.GetLoki().GetPassword(), c.GetDatadog().GetApiKey(), c.GetSyslog().GetToken(), c.GetHttpsJson().GetSecret()}
	for _, h := range c.GetOtlp().GetHeaders() {
		keys = append(keys, h.GetValue(), strings.TrimPrefix(h.GetValue(), "Bearer "))
	}
	if v := c.GetHttpsJson().GetValue(); v != "" {
		keys = append(keys, v, strings.TrimPrefix(v, "Bearer "))
	}
	for _, key := range keys {
		if key != "" && slices.Contains(values, key) {
			return true
		}
	}
	return false
}
