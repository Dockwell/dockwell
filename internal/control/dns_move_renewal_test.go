// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/crypto/acme"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/certificates"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// fakeACME is an in-process RFC 8555 ACME CA for DNS-01 move handoff tests.
// On challenge validation it checks the TXT record strictly at whichever DNS
// provider public delegation points to, failing the order if Dockwell wrote
// _acme-challenge to the wrong provider.
type fakeACME struct {
	srv    *httptest.Server
	caKey  *ecdsa.PrivateKey
	caCert *x509.Certificate
	now    func() time.Time

	mu           sync.Mutex
	nonce        int64
	serial       int64
	thumbprint   string
	orders       map[string]*fakeACMEOrder
	verifiedBy   []string
	failed       []string
	beforeVerify func(host string)
	verifyTXT    func(host, want string) (provider string, ok bool, detail string)
}

type fakeACMEOrder struct {
	id          string
	status      string
	identifiers []fakeACMEIdent
	authzs      []*fakeACMEAuthz
	certPEM     []byte
}

type fakeACMEIdent struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type fakeACMEAuthz struct {
	ident    fakeACMEIdent
	wildcard bool
	token    string
	status   string
	errType  string
	errMsg   string
}

func newFakeACME(t *testing.T, now func() time.Time) *fakeACME {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Dockwell Test ACME CA"},
		NotBefore:             time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeACME{
		caKey:  key,
		caCert: cert,
		now:    now,
		orders: map[string]*fakeACMEOrder{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeACME) nextNonce() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonce++
	return fmt.Sprintf("nonce-%d", f.nonce)
}

func (f *fakeACME) provers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.verifiedBy)
}

func (f *fakeACME) failures() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.failed)
}

func decodeJWS(r *http.Request) (protected, payload []byte, err error) {
	var body struct {
		Protected string `json:"protected"`
		Payload   string `json:"payload"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, nil, err
	}
	protected, err = base64.RawURLEncoding.DecodeString(body.Protected)
	if err != nil {
		return nil, nil, err
	}
	if body.Payload != "" {
		payload, err = base64.RawURLEncoding.DecodeString(body.Payload)
		if err != nil {
			return nil, nil, err
		}
	}
	return protected, payload, nil
}

func (f *fakeACME) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Replay-Nonce", f.nextNonce())
	base := f.srv.URL
	switch {
	case r.URL.Path == "/directory":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"newNonce":   base + "/nonce",
			"newAccount": base + "/acct",
			"newOrder":   base + "/order",
		})
	case r.URL.Path == "/nonce":
		w.WriteHeader(http.StatusOK)
	case r.URL.Path == "/acct":
		prot, _, err := decodeJWS(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var hdr struct {
			JWK struct {
				X string `json:"x"`
				Y string `json:"y"`
			} `json:"jwk"`
		}
		if err := json.Unmarshal(prot, &hdr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		xb, err := base64.RawURLEncoding.DecodeString(hdr.JWK.X)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		yb, err := base64.RawURLEncoding.DecodeString(hdr.JWK.Y)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(xb) > 32 || len(yb) > 32 {
			http.Error(w, "invalid P-256 coordinate length", http.StatusBadRequest)
			return
		}
		raw := make([]byte, 65)
		raw[0] = 0x04
		copy(raw[33-len(xb):33], xb)
		copy(raw[65-len(yb):65], yb)
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tp, err := acme.JWKThumbprint(pub)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.thumbprint = tp
		f.mu.Unlock()
		w.Header().Set("Location", base+"/acct/1")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "valid"})
	case r.URL.Path == "/order":
		_, payload, err := decodeJWS(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			Identifiers []fakeACMEIdent `json:"identifiers"`
		}
		if err := json.Unmarshal(payload, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.serial++
		oid := strconv.FormatInt(f.serial, 10)
		ord := &fakeACMEOrder{id: oid, status: "pending", identifiers: req.Identifiers}
		var authzURLs []string
		for i, id := range req.Identifiers {
			val := id.Value
			wild := false
			if rest, ok := strings.CutPrefix(val, "*."); ok {
				val, wild = rest, true
			}
			ord.authzs = append(ord.authzs, &fakeACMEAuthz{
				ident:    fakeACMEIdent{Type: id.Type, Value: val},
				wildcard: wild,
				token:    fmt.Sprintf("tok-%s-%d", oid, i),
				status:   "pending",
			})
			authzURLs = append(authzURLs, fmt.Sprintf("%s/authz/%s/%d", base, oid, i))
		}
		f.orders[oid] = ord
		f.mu.Unlock()
		w.Header().Set("Location", base+"/order/"+oid)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         ord.status,
			"identifiers":    ord.identifiers,
			"authorizations": authzURLs,
			"finalize":       base + "/finalize/" + oid,
		})
	case strings.HasPrefix(r.URL.Path, "/order/"):
		oid := strings.TrimPrefix(r.URL.Path, "/order/")
		f.mu.Lock()
		ord := f.orders[oid]
		if ord == nil {
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		resp := map[string]any{
			"status":      ord.status,
			"identifiers": ord.identifiers,
			"finalize":    base + "/finalize/" + oid,
		}
		if len(ord.certPEM) > 0 {
			resp["certificate"] = base + "/cert/" + oid
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	case strings.HasPrefix(r.URL.Path, "/authz/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/authz/"), "/")
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		idx, _ := strconv.Atoi(parts[1])
		f.mu.Lock()
		ord := f.orders[parts[0]]
		if ord == nil || idx < 0 || idx >= len(ord.authzs) {
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		az := ord.authzs[idx]
		chal := map[string]any{
			"type":   "dns-01",
			"url":    fmt.Sprintf("%s/chal/%s/%d", base, parts[0], idx),
			"token":  az.token,
			"status": az.status,
		}
		if az.errType != "" {
			chal["error"] = map[string]string{"type": az.errType, "detail": az.errMsg}
		}
		resp := map[string]any{
			"status":     az.status,
			"identifier": az.ident,
			"wildcard":   az.wildcard,
			"challenges": []any{chal},
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	case strings.HasPrefix(r.URL.Path, "/chal/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/chal/"), "/")
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		idx, _ := strconv.Atoi(parts[1])
		f.mu.Lock()
		ord := f.orders[parts[0]]
		if ord == nil || idx < 0 || idx >= len(ord.authzs) {
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		az := ord.authzs[idx]
		host := az.ident.Value
		sum := sha256.Sum256([]byte(az.token + "." + f.thumbprint))
		want := base64.RawURLEncoding.EncodeToString(sum[:])
		before := f.beforeVerify
		verify := f.verifyTXT
		f.mu.Unlock()

		if before != nil {
			before(host)
		}
		prov, ok, detail := "", false, "no verifyTXT configured"
		if verify != nil {
			prov, ok, detail = verify(host, want)
		}

		f.mu.Lock()
		if ok {
			az.status = "valid"
			f.verifiedBy = append(f.verifiedBy, prov)
			allValid := true
			for _, other := range ord.authzs {
				if other.status != "valid" {
					allValid = false
					break
				}
			}
			if allValid {
				ord.status = "ready"
			}
		} else {
			az.status = "invalid"
			az.errType = "urn:ietf:params:acme:error:dns"
			az.errMsg = detail
			ord.status = "invalid"
			f.failed = append(f.failed, host)
		}
		resp := map[string]any{
			"type":   "dns-01",
			"url":    fmt.Sprintf("%s/chal/%s/%d", base, parts[0], idx),
			"token":  az.token,
			"status": az.status,
		}
		if az.errType != "" {
			resp["error"] = map[string]string{"type": az.errType, "detail": az.errMsg}
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	case strings.HasPrefix(r.URL.Path, "/finalize/"):
		oid := strings.TrimPrefix(r.URL.Path, "/finalize/")
		_, payload, err := decodeJWS(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req struct {
			CSR string `json:"csr"`
		}
		if err := json.Unmarshal(payload, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		csrDER, err := base64.RawURLEncoding.DecodeString(req.CSR)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		csr, err := x509.ParseCertificateRequest(csrDER)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		now := time.Now()
		if f.now != nil {
			now = f.now()
		}
		f.mu.Lock()
		ord := f.orders[oid]
		if ord == nil {
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		f.serial++
		serial := f.serial
		f.mu.Unlock()

		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial + 100),
			Subject:      pkix.Name{CommonName: csr.Subject.CommonName},
			DNSNames:     csr.DNSNames,
			NotBefore:    now.Add(-time.Minute),
			NotAfter:     now.Add(90 * 24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, f.caCert, csr.PublicKey, f.caKey)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		f.mu.Lock()
		ord.certPEM = certPEM
		ord.status = "valid"
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":      "valid",
			"identifiers": ord.identifiers,
			"finalize":    base + "/finalize/" + oid,
			"certificate": base + "/cert/" + oid,
		})
	case strings.HasPrefix(r.URL.Path, "/cert/"):
		oid := strings.TrimPrefix(r.URL.Path, "/cert/")
		f.mu.Lock()
		ord := f.orders[oid]
		var certPEM []byte
		if ord != nil {
			certPEM = ord.certPEM
		}
		f.mu.Unlock()
		if len(certPEM) == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		_, _ = w.Write(certPEM)
	default:
		http.NotFound(w, r)
	}
}

func cfHasTXT(cf *cftest.API, zone, host, want string) bool {
	name := "_acme-challenge." + host
	for _, r := range cf.Records(zone) {
		if r.Type == "TXT" && strings.EqualFold(r.Name, name) && strings.Trim(r.Content, "\"") == want {
			return true
		}
	}
	return false
}

func cfTXTCount(cf *cftest.API) int {
	n := 0
	for _, r := range cf.Records("example.com") {
		if r.Type == "TXT" {
			n++
		}
	}
	return n
}

func hzHasTXT(hz *hztest.API, zone, host, want string) bool {
	rel := strings.TrimSuffix("_acme-challenge."+host, "."+zone)
	for _, rr := range hz.RRSets(zone) {
		if rr.Type != "TXT" || !strings.EqualFold(rr.Name, rel) {
			continue
		}
		for _, rec := range rr.Records {
			if strings.Trim(rec.Value, "\"") == want {
				return true
			}
		}
	}
	return false
}

func hzTXTCount(hz *hztest.API) int {
	n := 0
	for _, rr := range hz.RRSets("example.com") {
		if rr.Type == "TXT" {
			n += len(rr.Records)
		}
	}
	return n
}

// wireMoveACME creates a stand whose certificate manager orders from an
// in-process fake ACME CA that verifies _acme-challenge strictly at whichever
// provider public delegation currently points to.
func newMoveRenewalStand(t *testing.T, backend store.Backend, extra ...func(*dnsMoveStand, *Server)) (*dnsMoveStand, *fakeACME) {
	t.Helper()
	var stand *dnsMoveStand
	ca := newFakeACME(t, func() time.Time {
		if stand != nil {
			return stand.curTime()
		}
		return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	})
	setup := append([]func(*dnsMoveStand, *Server){
		func(ms *dnsMoveStand, srv *Server) {
			srv.certificates.Directory = ca.srv.URL + "/directory"
			srv.certificates.HTTP = ca.srv.Client()
			srv.certificates.Now = ms.curTime
			srv.certificates.Propagation = nil
		},
	}, extra...)
	ms := newDNSMoveStandOn(t, backend, setup...)
	stand = ms
	ca.verifyTXT = func(host, want string) (string, bool, string) {
		delRes, err := ms.del.Delegation(t.Context(), "example.com")
		if err != nil {
			return "", false, "delegation read error: " + err.Error()
		}
		if delRes.State == dnsproviders.DelegationAgreed && delRes.ParentState == dnsproviders.DelegationAgreed {
			if dnsproviders.NameserversMatch(delRes.Nameservers, dnsproviders.HetznerDefaultNameservers) &&
				dnsproviders.NameserversMatch(delRes.ParentNameservers, dnsproviders.HetznerDefaultNameservers) {
				if hzHasTXT(ms.hz, "example.com", host, want) {
					return "hetzner", true, ""
				}
				return "", false, "TXT record not found at Hetzner"
			}
			if dnsproviders.NameserversMatch(delRes.Nameservers, cftest.DefaultNameservers) &&
				dnsproviders.NameserversMatch(delRes.ParentNameservers, cftest.DefaultNameservers) {
				if cfHasTXT(ms.cf, "example.com", host, want) {
					return "cloudflare", true, ""
				}
				return "", false, "TXT record not found at Cloudflare"
			}
		}
		return "", false, fmt.Sprintf("delegation unsettled: %+v", delRes)
	}
	return ms, ca
}

func standingOf(t *testing.T, ms *dnsMoveStand, holder string) *certificates.Standing {
	t.Helper()
	list, err := ms.f.server.certificates.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i := range list {
		if list[i].Holder == holder {
			return &list[i]
		}
	}
	return nil
}

func moveRenewalOf(t *testing.T, ms *dnsMoveStand, domain string, check bool) *dockwellv1.TrafficDnsMoveRenewal {
	t.Helper()
	tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain, CheckDnsMove: check}))
	if err != nil {
		t.Fatal(err)
	}
	return tp.Msg.GetPath().GetDnsMove().GetCertificateRenewal()
}

// ADR 0138, section 8, part d1: a single domain's DNS-01 renewal hands off to
// the destination provider during the quiet period once public delegation
// agrees on the destination, hands back immediately if delegation flips back to
// the source, and stays restored after Cancel. Runs on SQLite and Postgres.
func TestDNSMoveHandsRenewalToDestinationDuringQuietPeriod(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		var cfUnreadable atomic.Bool
		ms, ca := newMoveRenewalStand(t, backend, func(_ *dnsMoveStand, srv *Server) {
			origCF := srv.publisher.Providers.Cloudflare
			srv.publisher.Providers.Cloudflare = func(token string) dnsproviders.API {
				return failingDNSAPI{RecordAPI: origCF(token).(dnsproviders.RecordAPI), fail: &cfUnreadable}
			}
		})
		const domain, name = "handoff.example.com", "handoff"
		holder := certificate.FleetHolder(domain)

		// 1. Seed fleet domain on Cloudflare and issue initial certificate via Cloudflare.
		ms.establishMove(t, name, domain)
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatalf("initial Tick: %v", err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare"}) {
			t.Fatalf("initial issuance proved via %v, want [cloudflare]", got)
		}
		if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "cloudflare" || r.GetHandedOff() ||
			r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE {
			t.Fatalf("before switch Traffic path move renewal = %+v, want cloudflare ON_SOURCE", r)
		}

		// 2. While delegation is split (parent at Hetzner, resolvers still on Cloudflare),
		// Traffic path reports DELEGATION_UNSETTLED and renewal does not hand off early.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:             dnsproviders.DelegationAgreed,
			Nameservers:       cftest.DefaultNameservers,
			ParentState:       dnsproviders.DelegationAgreed,
			ParentNameservers: dnsproviders.HetznerDefaultNameservers,
			ParentTTL:         3600,
		})
		ms.advance(time.Second)
		if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
			t.Fatal(err)
		}
		if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "cloudflare" || r.GetHandedOff() ||
			r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED {
			t.Fatalf("during split Traffic path move renewal = %+v, want cloudflare DELEGATION_UNSETTLED", r)
		}
		routeID := ms.routeID(t, name)
		if prov, _ := ms.f.server.publisher.FollowCertificateProof(t.Context(), routeID, ms.env, domain, "cloudflare"); prov != "" {
			t.Fatalf("during split FollowCertificateProof = %q, want empty (stay on source)", prov)
		}

		// 3. Switch delegation to Hetzner with a long 48 h quiet period (Finish cannot run yet).
		ms.del.SetZoneTTL("example.com", 48*3600)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 48 * 3600,
		})
		for _, ns := range dnsproviders.HetznerDefaultNameservers {
			ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{
				Authoritative: true, Addresses: []string{"203.0.113.10", "198.51.100.20"},
			})
		}
		if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
			t.Fatalf("after switch = %+v, want verified", row)
		}
		if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "hetzner" || !r.GetHandedOff() ||
			r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATED_TO_DESTINATION {
			t.Fatalf("during quiet wait Traffic path move renewal = %+v, want hetzner DELEGATED_TO_DESTINATION", r)
		}

		// 4. Advance clock so renewal falls due right inside the quiet period (after 61 days?
		// Keep within the 48 h quiet period by requesting immediate renewal via RenewDomainNow,
		// and also verify even when Cloudflare's API is unreadable!).
		cfUnreadable.Store(true)
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
			t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatalf("mid-quiet-period Tick: %v", err)
		}
		cfUnreadable.Store(false)
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
			t.Fatalf("mid-quiet-period renewal proved via %v, want [cloudflare hetzner]", got)
		}
		if st := standingOf(t, ms, holder); st == nil || !st.Issued || st.Failed {
			t.Fatalf("certificate standing after Hetzner renewal = %+v, want issued", st)
		}
		if n := hzTXTCount(ms.hz); n != 0 {
			t.Fatalf("Hetzner left %d TXT records behind after renewal", n)
		}

		// 4b. D4: a transient public DNS outage (unavailable) after destination
		// was confirmed keeps the last confirmed side (Hetzner) instead of
		// falling back to the retiring source.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:  dnsproviders.DelegationUnavailable,
			Reason: dnsproviders.DelegationReasonNoReply,
		})
		ms.advance(time.Second)
		if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
			t.Fatal(err)
		}
		if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "hetzner" || !r.GetHandedOff() ||
			r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE {
			t.Fatalf("unavailable after confirmed destination = %+v, want hetzner DELEGATION_UNAVAILABLE handed_off=true", r)
		}
		if prov, _ := ms.f.server.publisher.FollowCertificateProof(t.Context(), routeID, ms.env, domain, "cloudflare"); prov != "hetzner" {
			t.Fatalf("unavailable after confirmed destination FollowCertificateProof = %q, want hetzner", prov)
		}

		// 5. Flip delegation back to Cloudflare (D3): first returning (parent back
		// at Cloudflare, resolvers still caching Hetzner), which stays on the last
		// agreed side (Hetzner), then agreed on Cloudflare inside cancel_quiet_wait.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:             dnsproviders.DelegationAgreed,
			Nameservers:       dnsproviders.HetznerDefaultNameservers,
			ParentState:       dnsproviders.DelegationAgreed,
			ParentNameservers: cftest.DefaultNameservers,
			ParentTTL:         60,
		})
		ms.advance(time.Second)
		if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
			t.Fatal(err)
		}
		if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "hetzner" || !r.GetHandedOff() ||
			r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED {
			t.Fatalf("while returning Traffic path move renewal = %+v, want hetzner DELEGATION_UNSETTLED handed_off=true (D3)", r)
		}
		if prov, _ := ms.f.server.publisher.FollowCertificateProof(t.Context(), routeID, ms.env, domain, "cloudflare"); prov != "hetzner" {
			t.Fatalf("while returning FollowCertificateProof = %q, want hetzner (keep last agreed side, D3)", prov)
		}

		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
		})
		if row := ms.observeMove(t, domain, "source"); row.DelegationState != "source" {
			t.Fatalf("after flip back = %+v, want source", row)
		}
		if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "cloudflare" || r.GetHandedOff() ||
			r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_RETURNED_TO_SOURCE {
			t.Fatalf("after flip back Traffic path move renewal = %+v, want cloudflare RETURNED_TO_SOURCE", r)
		}
		// Renewal due during cancel_quiet_wait immediately proves back through Cloudflare.
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
			t.Fatalf("RenewDomainNow after flip-back = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatalf("flip-back Tick: %v", err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner", "cloudflare"}) {
			t.Fatalf("after flip-back renewal proved via %v, want [cloudflare hetzner cloudflare]", got)
		}
		if n := cfTXTCount(ms.cf); n != 0 {
			t.Fatalf("Cloudflare left %d TXT records behind after flip-back renewal", n)
		}

		// 6. Wait out cancel_quiet_wait (48 h from the earlier 48 h TTL) and Cancel the move.
		ms.probedThrough(t, domain, 48*time.Hour+2*time.Minute)
		ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, "")
		if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
			t.Fatalf("RenewDomainNow after Cancel = (%v, %v)", ok, err)
		}
		if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
			t.Fatalf("after Cancel Tick: %v", err)
		}
		if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner", "cloudflare", "cloudflare"}) {
			t.Fatalf("after Cancel renewal proved via %v, want 4th order via cloudflare", got)
		}
	})
}

// ADR 0138, section 8, part d1: an order already in flight when delegation
// switches finishes against the provider it started with, cleans up its TXT
// record there, and recovers right away without waiting for failure backoff
// once WatchMoves observes the switch and calls RetryDomain.
func TestDNSMoveInFlightRenewalRecoversOnDelegationSwitch(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	const domain, name = "inflight.example.com", "inflight"
	holder := certificate.FleetHolder(domain)

	ms.establishMove(t, name, domain)
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare"}) {
		t.Fatalf("initial issuance = %v, want [cloudflare]", got)
	}

	// Queue a renewal while public DNS is still on Cloudflare, and switch public
	// DNS to Hetzner right after Dockwell writes the Cloudflare TXT record and
	// before the CA verifies it.
	var switched atomic.Bool
	ca.mu.Lock()
	ca.beforeVerify = func(host string) {
		if host == domain && switched.CompareAndSwap(false, true) {
			ms.delegateToHetzner(domain)
		}
	}
	ca.mu.Unlock()

	if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
		t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The in-flight order wrote to Cloudflare, failed because the CA checked
	// Hetzner, cleaned up Cloudflare's TXT record, and entered failure backoff.
	if n := cfTXTCount(ms.cf); n != 0 {
		t.Fatalf("in-flight failed order left %d Cloudflare TXT records behind", n)
	}
	if st := standingOf(t, ms, holder); st == nil || st.Message == "" {
		t.Fatalf("expected failure message after mid-flight switch, got %+v", st)
	}
	// Without advancing past the 2-minute backoff, a tick does not retry yet.
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare"}) {
		t.Fatalf("backed-off holder retried early: %v", got)
	}

	// WatchMoves/EvaluateMove observes the switch to destination, which calls
	// OnRenewalChange -> RetryDomain, clearing backoff immediately (no clock jump!).
	if row := ms.observeMove(t, domain, "destination"); row.DelegationState != "destination" {
		t.Fatalf("observeMove = %+v, want destination", row)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
		t.Fatalf("recovery after RetryDomain proved via %v, want [cloudflare hetzner]", got)
	}
	if st := standingOf(t, ms, holder); st == nil || !st.Issued || st.Message != "" {
		t.Fatalf("standing after recovery = %+v, want clean issued", st)
	}
	if n := hzTXTCount(ms.hz); n != 0 {
		t.Fatalf("Hetzner left %d TXT records behind after recovery", n)
	}
}

// ADR 0138, section 8, part d1: during an active move to a Hetzner connection,
// a second Hetzner account sharing the same nameservers does NOT make renewal
// ambiguous; the move's destination connection proves unambiguously. Narrowing
// that destination connection away from the route's project is also refused.
func TestDNSMoveRenewalWithTwoHetznerAccountsUsesMoveDestination(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	const domain, name = "two-hz.example.com", "two-hz"
	const otherToken = "hetzner-token-b"

	ms.addHetznerAccount(t, otherToken, 5000, "example.com")
	apply(t, ms.person, propose(t, ms.person, "Connect second Hetzner account", dnsEdit("hetzner-b", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: otherToken, Projects: []string{ms.project},
	})))

	ms.establishMove(t, name, domain)

	// D5: before delegation moves (when Cancel is allowed), narrowing the
	// destination connection refuses with the consequence and offers Cancel.
	_, err := ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Narrow Hetzner DNS before switch",
		Edits: []*dockwellv1.Edit{dnsEdit("hetzner", &resourcev1.DnsProvider{
			Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{"prj_other"},
		})},
	}))
	if err == nil || !strings.Contains(err.Error(), "so the certificate stops renewing") || !strings.Contains(err.Error(), "or cancel the move first") {
		t.Fatalf("narrowing destination before switch = %v, want consequence + cancel option", err)
	}

	ms.delegateToHetzner(domain)
	if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("after switch = %+v, want verified", row)
	}

	// Even with hetzner-b holding example.com behind the same Hetzner nameservers,
	// the active move unambiguously proves through its destination connection ("hetzner").
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"hetzner"}) {
		t.Fatalf("with two Hetzner accounts, renewal proved via %v, want [hetzner]", got)
	}

	// D5: once delegation points at the destination (Cancel blocked), narrowing
	// the destination connection refuses with the consequence and does NOT
	// suggest cancelling.
	_, err = ms.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Narrow Hetzner DNS after switch",
		Edits: []*dockwellv1.Edit{dnsEdit("hetzner", &resourcev1.DnsProvider{
			Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{"prj_other"},
		})},
	}))
	if err == nil || !strings.Contains(err.Error(), "so the certificate stops renewing. Keep "+domain+"'s project and zone on hetzner") || strings.Contains(err.Error(), "cancel") {
		t.Fatalf("narrowing destination after switch = %v, want consequence without cancel", err)
	}
}

// ADR 0138, section 8, part d1: a single-server domain with DNS-01 proof hands
// renewal to the destination during the quiet period too, while an HTTP-01
// single-server domain does not show DNS-01 move renewal in Traffic path.
func TestSingleServerDNS01MoveHandsRenewalToDestinationAndSkipsHTTP01(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	const dnsDomain, dnsName = "one-dns01.example.com", "one-dns01"
	const httpDomain, httpName = "one-http01.example.com", "one-http01"
	first := ms.addrs[ms.server].String()

	// Publish one DNS-01 single-server route and one HTTP-01 single-server route.
	for _, tc := range []struct {
		name, domain, proof string
	}{
		{dnsName, dnsDomain, route.ProofDNS},
		{httpName, httpDomain, ""},
	} {
		edit := &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: tc.name},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
				Domain: tc.domain, Service: "web", Port: 8080, Proof: tc.proof,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
			}}},
			Servers: []string{ms.server},
		}
		if got := ms.applyChange(t, propose(t, ms.person, "Publish "+tc.domain, edit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("publish %s: %s (%s)", tc.domain, got.GetState(), got.GetError())
		}
		ms.answersAt(cftest.DefaultNameservers, tc.domain, first)
	}
	ms.del.SetZoneTTL("example.com", 60)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
	})

	// Initial DNS-01 issuance for the server's own certificate proves via Cloudflare.
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare"}) {
		t.Fatalf("initial single-server DNS-01 issuance = %v, want [cloudflare]", got)
	}

	// Start moves on both domains.
	ms.moveAction(t, dnsDomain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
	ms.moveAction(t, httpDomain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")

	// HTTP-01 single-server domain omits dns_move.certificate_renewal; DNS-01 shows ON_SOURCE.
	if r := moveRenewalOf(t, ms, httpDomain, true); r != nil {
		t.Fatalf("HTTP-01 single-server Traffic path move renewal = %+v, want nil", r)
	}
	if r := moveRenewalOf(t, ms, dnsDomain, true); r == nil || r.GetProvider() != "cloudflare" ||
		r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE {
		t.Fatalf("DNS-01 single-server before switch = %+v, want cloudflare ON_SOURCE", r)
	}

	// Switch delegation to Hetzner.
	ms.del.SetZoneTTL("example.com", 3600)
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
		State: dnsproviders.DelegationAgreed, Nameservers: dnsproviders.HetznerDefaultNameservers, ParentTTL: 3600,
	})
	ms.answersAt(dnsproviders.HetznerDefaultNameservers, dnsDomain, first)
	ms.answersAt(dnsproviders.HetznerDefaultNameservers, httpDomain, first)
	if row := ms.observeMove(t, dnsDomain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("dnsDomain after switch = %+v, want verified", row)
	}
	if r := moveRenewalOf(t, ms, dnsDomain, false); r == nil || r.GetProvider() != "hetzner" || !r.GetHandedOff() ||
		r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATED_TO_DESTINATION {
		t.Fatalf("DNS-01 single-server after switch = %+v, want hetzner DELEGATED_TO_DESTINATION", r)
	}
	if r := moveRenewalOf(t, ms, httpDomain, true); r != nil {
		t.Fatalf("HTTP-01 single-server after switch = %+v, want nil", r)
	}

	// Trigger renewal mid-quiet-period -> proves through Hetzner.
	if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), dnsDomain); err != nil || !ok {
		t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
		t.Fatalf("single-server DNS-01 renewal proved via %v, want [cloudflare hetzner]", got)
	}
}

// ADR 0138, section 8, parts d1 & d2: a shared wildcard certificate on a zone
// without a batch holds a standalone move's switch (and does not hand off
// without a batch; full wildcard batch handoff is tested in dns_move_wildcard_test.go).
func TestWildcardCertificateHoldsStandaloneMoveWithoutBatch(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	const domain, name = "wild-app.example.com", "wild-app"

	// Create a shared wildcard certificate on Cloudflare covering *.example.com.
	apply(t, ms.person, propose(t, ms.person, "Add wildcard certificate", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(certificate.Kind), Name: "example-wild"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: &resourcev1.DnsCertificate{
			Domains: []string{"*.example.com"}, DnsProvider: "cloudflare", Projects: []string{ms.project},
		}}},
	}))

	ms.establishMove(t, name, domain)
	// Pre-switch: standalone move holds Copy nameservers because *.example.com uses the zone.
	tpBefore := ms.traffic(t, domain, false)
	if got := tpBefore.GetDnsMove().GetExpectedNameservers(); len(got) != 0 {
		t.Fatalf("standalone move with wildcard cert exposed expected nameservers %v, want empty hold", got)
	}
	if !slices.Contains(tpBefore.GetDnsMove().GetSiblingCertificates(), "*.example.com") {
		t.Fatalf("sibling_certificates = %v, want [*.example.com]", tpBefore.GetDnsMove().GetSiblingCertificates())
	}

	ms.delegateToHetzner(domain)
	if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("after switch = %+v, want verified", row)
	}

	// Traffic path omits single-domain move renewal for a wildcard-covered domain
	// on a standalone move and keeps Finish held.
	tpAfter := ms.traffic(t, domain, false)
	if r := tpAfter.GetDnsMove().GetCertificateRenewal(); r != nil {
		t.Fatalf("wildcard-covered standalone move renewal = %+v, want nil", r)
	}
	if tpAfter.GetDnsMove().GetCanFinish() {
		t.Fatal("standalone move with wildcard cert should hold can_finish after switch")
	}

	// Running certificate manager attempts the wildcard on Cloudflare (fails
	// because delegation is on Hetzner, confirming it did NOT hand off without a batch).
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); len(got) != 0 {
		t.Fatalf("wildcard certificate unexpectedly handed off without a batch: %v", got)
	}
}

// ADR 0138, section 8, part d1: Traffic path reports DELEGATION_UNAVAILABLE,
// DESTINATION_UNAVAILABLE (to_unreadable), and omits certificate_renewal when
// HTTPS is off.
func TestTrafficPathMoveRenewalStates(t *testing.T) {
	t.Parallel()
	ms := newDNSMoveStand(t)
	const domain, name = "states.example.com", "states"
	ms.establishMove(t, name, domain)

	// Public DNS unavailable -> DELEGATION_UNAVAILABLE on source.
	ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNoReply})
	ms.advance(time.Second)
	if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "cloudflare" || r.GetHandedOff() ||
		r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE {
		t.Fatalf("unavailable delegation = %+v, want cloudflare DELEGATION_UNAVAILABLE", r)
	}

	// Delegated to Hetzner while Hetzner token is revoked -> DESTINATION_UNAVAILABLE with handed_off=true.
	ms.delegateToHetzner(domain)
	ms.hz.RevokeToken(hetznerDNSToken)
	ms.advance(5 * time.Minute)
	if r := moveRenewalOf(t, ms, domain, true); r == nil || r.GetProvider() != "hetzner" || !r.GetHandedOff() ||
		r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE {
		t.Fatalf("to_unreadable while delegated = %+v, want hetzner DESTINATION_UNAVAILABLE handed_off=true", r)
	}

	// Route with TLS off omits certificate_renewal.
	ms2 := newDNSMoveStand(t)
	const plainDomain, plainName = "plain-move.example.com", "plain-move"
	first := ms2.addrs[ms2.server].String()
	plainEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms2.env, Name: plainName},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{
			Domain: plainDomain, Service: "web", Port: 8080, Tls: ingress.TLSOff,
			Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		}}},
		Servers: []string{ms2.server},
	}
	if got := ms2.applyChange(t, propose(t, ms2.person, "Publish plain HTTP", plainEdit)); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("publish plain: %s (%s)", got.GetState(), got.GetError())
	}
	ms2.answersAt(cftest.DefaultNameservers, plainDomain, first)
	ms2.moveAction(t, plainDomain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, "hetzner")
	if r := moveRenewalOf(t, ms2, plainDomain, true); r != nil {
		t.Fatalf("TLS-off move renewal = %+v, want nil", r)
	}

	// D8: ListTrafficPaths omits DnsMove.CertificateRenewal (GetTrafficPath only).
	listed, err := ms.dom.ListTrafficPaths(ms.admin, connect.NewRequest(&dockwellv1.ListTrafficPathsRequest{}))
	if err != nil {
		t.Fatalf("ListTrafficPaths: %v", err)
	}
	for _, p := range listed.Msg.GetPaths() {
		if p.GetDomain() == domain && p.GetDnsMove().GetCertificateRenewal() != nil {
			t.Fatalf("ListTrafficPaths unexpectedly populated DnsMove.CertificateRenewal: %+v", p.GetDnsMove().GetCertificateRenewal())
		}
	}

	// D7: Go-side coverage of REASON_SWITCHED (DNSMoveFinishing) and REASON_CANCELLING (DNSMoveCancelling).
	msFin := newDNSMoveStand(t)
	const finDomain, finName = "finishing-state.example.com", "finishing-state"
	msFin.establishMove(t, finName, finDomain)
	msFin.delegateToHetzner(finDomain)
	if row := msFin.observeMove(t, finDomain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("finishing stand = %+v, want verified", row)
	}
	msFin.probedThrough(t, finDomain, 2*time.Minute)
	// Force DNSMoveFinishing by making Cloudflare's cleanup delete fail after Finish commits.
	if err := msFin.f.server.store.Update(t.Context(), func(tx *store.Tx) error {
		cur, err := tx.DNSProviderMoveOf(t.Context(), finDomain)
		if err != nil {
			return err
		}
		cur.Phase = store.DNSMoveFinishing
		return tx.PutDNSProviderMove(t.Context(), cur)
	}); err != nil {
		t.Fatal(err)
	}
	if r := moveRenewalOf(t, msFin, finDomain, false); r == nil || r.GetProvider() != "hetzner" || !r.GetHandedOff() ||
		r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_SWITCHED {
		t.Fatalf("DNSMoveFinishing renewal = %+v, want hetzner REASON_SWITCHED handed_off=true", r)
	}
	if err := msFin.f.server.store.Update(t.Context(), func(tx *store.Tx) error {
		cur, err := tx.DNSProviderMoveOf(t.Context(), finDomain)
		if err != nil {
			return err
		}
		cur.Phase = store.DNSMoveCancelling
		return tx.PutDNSProviderMove(t.Context(), cur)
	}); err != nil {
		t.Fatal(err)
	}
	if r := moveRenewalOf(t, msFin, finDomain, false); r == nil || r.GetProvider() != "cloudflare" || r.GetHandedOff() ||
		r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_CANCELLING {
		t.Fatalf("DNSMoveCancelling renewal = %+v, want cloudflare REASON_CANCELLING handed_off=false", r)
	}
}

// ADR 0138, section 8, part d1 (D2, D7): WaitAt runs ONLY for names whose
// renewal was handed to an active move's destination; normal orders and
// non-handed-off move orders keep using Wait unchanged.
func TestDNSMoveWaitAtRunsOnlyForHandedOffDestination(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	rec := &recordingWaiter{}
	ms.f.server.certificates.Propagation = rec
	const domain, name = "wait-path.example.com", "wait-path"

	// 1. Before delegation switches (still on Cloudflare), order uses Wait, never WaitAt.
	ms.establishMove(t, name, domain)
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare"}) {
		t.Fatalf("before switch proved via %v, want [cloudflare]", got)
	}
	waits, waitAts := rec.snapshot()
	if len(waits) != 1 || len(waitAts) != 0 {
		t.Fatalf("before switch propagation calls: Wait=%v WaitAt=%v, want 1 Wait and 0 WaitAt", waits, waitAts)
	}

	// 2. Once delegated to Hetzner during quiet period, renewal uses WaitAt
	// with Hetzner's assigned nameservers, never Wait.
	ms.delegateToHetzner(domain)
	if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("after switch = %+v, want verified", row)
	}
	if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
		t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
		t.Fatalf("handed-off renewal proved via %v, want [cloudflare hetzner]", got)
	}
	waits, waitAts = rec.snapshot()
	if len(waits) != 1 || len(waitAts) != 1 {
		t.Fatalf("handed-off propagation calls: Wait=%v WaitAt=%v, want 1 Wait and 1 WaitAt", waits, waitAts)
	}
	if !slices.Equal(dnsproviders.NormalizeNameservers(waitAts[0].ns), dnsproviders.HetznerDefaultNameservers) {
		t.Fatalf("WaitAt nameservers = %v, want %v", waitAts[0].ns, dnsproviders.HetznerDefaultNameservers)
	}

	// 3. After Finish (no longer an active move), renewal returns to Wait, never WaitAt.
	ms.probedThrough(t, domain, 2*time.Minute)
	ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, "")
	if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
		t.Fatalf("RenewDomainNow after Finish = (%v, %v)", ok, err)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	waits, waitAts = rec.snapshot()
	if len(waits) != 2 || len(waitAts) != 1 {
		t.Fatalf("after Finish propagation calls: Wait=%v WaitAt=%v, want 2 Wait and 1 WaitAt", waits, waitAts)
	}
}

// ADR 0138, section 8, part d1 (D7): if Finish commits while a source-side
// order is in flight, the in-flight order cleans up Cloudflare's TXT record and
// Committed triggers RetryDomain so the next tick recovers on Hetzner without
// waiting out backoff.
func TestDNSMoveFinishDuringInFlightSourceOrder(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	const domain, name = "inflight-finish.example.com", "inflight-finish"
	holder := certificate.FleetHolder(domain)

	ms.establishMove(t, name, domain)
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare"}) {
		t.Fatalf("initial issuance = %v, want [cloudflare]", got)
	}

	// Start renewal while still on Cloudflare; inside beforeVerify (after
	// Cloudflare TXT is written), switch delegation, pass quiet period, and
	// apply Finish so the in-flight source order fails and Committed triggers retry.
	var finished atomic.Bool
	ca.mu.Lock()
	ca.beforeVerify = func(host string) {
		if host == domain && finished.CompareAndSwap(false, true) {
			ms.delegateToHetzner(domain)
			if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
				t.Errorf("in-flight finish observe = %+v, want verified", row)
				return
			}
			ms.probedThrough(t, domain, 2*time.Minute)
			ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH, "")
		}
	}
	ca.mu.Unlock()

	if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
		t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.failures(); !slices.Equal(got, []string{domain}) {
		t.Fatalf("expected 1 in-flight validation failure for %s, got %v", domain, got)
	}
	if n := cfTXTCount(ms.cf); n != 0 {
		t.Fatalf("in-flight Finish left %d Cloudflare TXT records behind", n)
	}
	// Trigger recovery tick (no clock advance past the 2-minute backoff; safe
	// whether Manager.Run's wake already recovered or this Tick runs it).
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
		t.Fatalf("recovery after in-flight Finish = %v, want [cloudflare hetzner]", got)
	}
	if st := standingOf(t, ms, holder); st == nil || !st.Issued || st.Message != "" {
		t.Fatalf("standing after recovery = %+v, want clean issued", st)
	}
	if n := hzTXTCount(ms.hz); n != 0 {
		t.Fatalf("Hetzner left %d TXT records behind after recovery", n)
	}
}

// ADR 0138, section 8, part d1 (D7): if Cancel commits while a destination-side
// order is in flight, cleanup still removes Hetzner's TXT record and Committed
// triggers RetryDomain so the next tick recovers on Cloudflare without waiting
// out backoff.
func TestDNSMoveCancelDuringInFlightDestinationOrder(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	const domain, name = "inflight-cancel.example.com", "inflight-cancel"
	holder := certificate.FleetHolder(domain)

	ms.establishMove(t, name, domain)
	ms.delegateToHetzner(domain)
	if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("after switch = %+v, want verified", row)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"hetzner"}) {
		t.Fatalf("initial issuance on dest = %v, want [hetzner]", got)
	}

	// Start renewal on Hetzner; inside beforeVerify (after Hetzner TXT is
	// written), flip delegation back to Cloudflare, pass cancel quiet period,
	// and apply Cancel.
	var cancelled atomic.Bool
	ca.mu.Lock()
	ca.beforeVerify = func(host string) {
		if host == domain && cancelled.CompareAndSwap(false, true) {
			ms.del.SetZoneTTL("example.com", 60)
			ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
				State: dnsproviders.DelegationAgreed, Nameservers: cftest.DefaultNameservers, ParentTTL: 60,
			})
			if row := ms.observeMove(t, domain, "source"); row.DelegationState != "source" {
				t.Errorf("in-flight cancel observe = %+v, want source", row)
				return
			}
			ms.probedThrough(t, domain, 2*time.Minute)
			ms.moveAction(t, domain, dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL, "")
		}
	}
	ca.mu.Unlock()

	if ok, err := ms.f.server.certificates.RenewDomainNow(t.Context(), domain); err != nil || !ok {
		t.Fatalf("RenewDomainNow = (%v, %v)", ok, err)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.failures(); !slices.Equal(got, []string{domain}) {
		t.Fatalf("expected 1 in-flight validation failure for %s, got %v", domain, got)
	}
	if n := hzTXTCount(ms.hz); n != 0 {
		t.Fatalf("in-flight Cancel left %d Hetzner TXT records behind", n)
	}
	// Trigger recovery tick (no clock advance past the 2-minute backoff; safe
	// whether Manager.Run's wake already recovered or this Tick runs it).
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"hetzner", "cloudflare"}) {
		t.Fatalf("recovery after in-flight Cancel = %v, want [hetzner cloudflare]", got)
	}
	if st := standingOf(t, ms, holder); st == nil || !st.Issued || st.Message != "" {
		t.Fatalf("standing after recovery = %+v, want clean issued", st)
	}
	if n := cfTXTCount(ms.cf); n != 0 {
		t.Fatalf("Cloudflare left %d TXT records behind after recovery", n)
	}
}

// ADR 0138, section 8, part d1 (D8): an every-project destination whose held
// record is in dns_released_records is authorized consistently via
// revision.CertificateHeld.
func TestDNSMoveEveryProjectDestinationRecognizesReleasedHold(t *testing.T) {
	t.Parallel()
	ms, ca := newMoveRenewalStand(t, store.SQLite)
	const domain, name = "every-proj.example.com", "every-proj"

	// Switch Hetzner to every-project (not naming ms.project explicitly).
	apply(t, ms.person, propose(t, ms.person, "Make Hetzner every-project", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, EveryProject: true,
	})))

	ms.establishMove(t, name, domain)
	ms.delegateToHetzner(domain)
	if row := ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified {
		t.Fatalf("after switch = %+v, want verified", row)
	}
	// Replace Hetzner's live cloudflare_records receipt with a dns_released_records
	// entry for the same route/provider so authorization depends on CertificateHeld
	// counting released records too.
	routeID := ms.routeID(t, name)
	if err := ms.f.server.store.Update(t.Context(), func(tx *store.Tx) error {
		recs, err := tx.CloudflareRecordsOf(t.Context(), routeID)
		if err != nil {
			return err
		}
		var zoneID string
		for i := range recs {
			if recs[i].Provider == "hetzner" {
				zoneID = recs[i].ZoneID
				if err := tx.DeleteCloudflareRecord(t.Context(), recs[i].ID); err != nil {
					return err
				}
			}
		}
		return tx.PutReleasedDNSRecord(t.Context(), routeID, store.ReleasedDNSRecord{
			Provider: "hetzner", ZoneID: zoneID, Name: domain, Type: "A", Address: "203.0.113.10", ServerID: ms.server,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if r := moveRenewalOf(t, ms, domain, false); r == nil || r.GetProvider() != "hetzner" || !r.GetHandedOff() ||
		r.GetReason() != dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATED_TO_DESTINATION {
		t.Fatalf("every-project destination with released hold = %+v, want hetzner DELEGATED_TO_DESTINATION", r)
	}
	if err := ms.f.server.certificates.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := ca.provers(); !slices.Equal(got, []string{"hetzner"}) {
		t.Fatalf("every-project destination with released hold proved via %v, want [hetzner]", got)
	}
}

type waitAtCall struct {
	ns   []string
	name string
}

type recordingWaiter struct {
	mu      sync.Mutex
	waits   []string
	waitAts []waitAtCall
}

func (r *recordingWaiter) Wait(_ context.Context, name, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waits = append(r.waits, name)
	return nil
}

func (r *recordingWaiter) WaitAt(_ context.Context, ns []string, name, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waitAts = append(r.waitAts, waitAtCall{ns: slices.Clone(ns), name: name})
	return nil
}

func (r *recordingWaiter) snapshot() ([]string, []waitAtCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.waits), slices.Clone(r.waitAts)
}

type failingDNSAPI struct {
	dnsproviders.RecordAPI
	fail *atomic.Bool
}

func (f failingDNSAPI) Zones(ctx context.Context) ([]dnsproviders.Zone, error) {
	if f.fail.Load() {
		return nil, errors.New("provider token refused")
	}
	return f.RecordAPI.Zones(ctx)
}

func (f failingDNSAPI) RecordsAt(ctx context.Context, zone dnsproviders.Zone, name string) ([]dnsproviders.Record, error) {
	if f.fail.Load() {
		return nil, errors.New("provider token refused")
	}
	return f.RecordAPI.RecordsAt(ctx, zone, name)
}

func (f failingDNSAPI) ZoneRecords(ctx context.Context, zone dnsproviders.Zone) ([]dnsproviders.Record, error) {
	if f.fail.Load() {
		return nil, errors.New("provider token refused")
	}
	return f.RecordAPI.ZoneRecords(ctx, zone)
}

func (f failingDNSAPI) CreateRecord(ctx context.Context, zone dnsproviders.Zone, rec dnsproviders.Record) (dnsproviders.Record, error) {
	if f.fail.Load() {
		return dnsproviders.Record{}, errors.New("provider token refused")
	}
	return f.RecordAPI.CreateRecord(ctx, zone, rec)
}

func (f failingDNSAPI) Delete(ctx context.Context, zone dnsproviders.Zone, id string) error {
	if f.fail.Load() {
		return errors.New("provider token refused")
	}
	return f.RecordAPI.Delete(ctx, zone, id)
}
