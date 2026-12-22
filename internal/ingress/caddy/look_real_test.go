// SPDX-License-Identifier: AGPL-3.0-only

package caddy_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/testport"
)

// lookRuntime runs the Caddy binary as Docker runs the image, on the test's
// paths.
type lookRuntime struct {
	caddy.Runtime
	bin   string
	paths caddy.Paths
	t     *testing.T
}

func (r *lookRuntime) Paths() caddy.Paths { return r.paths }
func (r *lookRuntime) Status(context.Context) (ingress.Status, error) {
	return ingress.Status{Running: true, Exists: true}, nil
}

func (r *lookRuntime) Run(_ context.Context, config string) error {
	cmd := exec.Command(r.bin, "run", "--config", config, "--resume")
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+r.paths.Data, "XDG_CONFIG_HOME="+r.paths.Config, caddy.AdminEnv(r.paths))
	if err := cmd.Start(); err != nil {
		return err
	}
	r.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return nil
}

// lookCertificate is a CA of the test's own and a certificate it signed for
// names, in PEM, with the pool that trusts it.
func lookCertificate(t *testing.T, names ...string) (chain, key []byte, roots *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "look test CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(caCert)
	chain = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})...)
	return chain, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), roots
}

// An agent's look at another server is judged as the control plane judges its
// own (ADR 0147): against real Caddy, the agent's look over its own probe client
// and the control plane's ProbeDomain agree on every answer, a route that
// serves, one with nothing behind it, the proxy's own answer for a path nothing
// covers, a certificate that isn't trusted, and an answer slower than a look
// waits, as both wait ingress.LookWait.
func TestAnAgentsLookIsJudgedAsTheControlPlanesOnRealCaddy(t *testing.T) {
	bin := os.Getenv("DOCKWELL_TEST_CADDY")
	if bin == "" {
		t.Skipf("DOCKWELL_TEST_CADDY isn't set, so this doesn't run against real Caddy. Set it to a Caddy %s binary to run it", caddy.Tag)
	}
	dir, err := os.MkdirTemp("", "dwl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	const shop, bare = "shop.look.test", "bare.look.test"
	paths := caddy.Paths{Data: filepath.Join(dir, "data"), Config: filepath.Join(dir, "config"), Boot: filepath.Join(dir, "boot"), Run: filepath.Join(dir, "run")}
	c := &caddy.Caddy{Dir: dir, Runtime: &lookRuntime{bin: bin, paths: paths, t: t}, HTTPPort: testport.Free(t), HTTPSPort: testport.Free(t)}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	if err := c.Start(ctx, nil, false); err != nil {
		out, _ := os.ReadFile(filepath.Join(dir, "caddy.out"))
		t.Fatalf("%v\n%s", err, out)
	}
	chain, key, roots := lookCertificate(t, shop, bare)
	if err := c.SetCertificates(ctx, []ingress.DNSCert{{ID: "look", Name: shop, Names: []string{shop, bare}, Serves: []string{shop, bare}, Chain: chain, Key: key, NotAfter: time.Now().Add(time.Hour)}}, []string{shop, bare}); err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Longer than a look waits, but within what the agent's probe client
		// would wait on its own.
		if r.URL.Path == "/slow" {
			time.Sleep(ingress.LookWait + 500*time.Millisecond)
		}
		_, _ = w.Write([]byte("shop"))
	}))
	t.Cleanup(app.Close)
	up := strings.TrimPrefix(app.URL, "http://")
	for _, r := range []ingress.Route{
		{ID: "dockwell.env.www", Domain: shop, Upstreams: []string{up}},
		{ID: "dockwell.env.down", Domain: shop, Path: "/down", Upstreams: []string{"127.0.0.1:" + strconv.Itoa(testport.Free(t))}},
		{ID: "dockwell.env.api", Domain: bare, Path: "/api", Upstreams: []string{up}},
	} {
		if err := c.PutRoute(ctx, r); err != nil {
			t.Fatalf("PutRoute(%s): %v", r.ID, err)
		}
	}
	port := strconv.Itoa(c.HTTPSPort)
	for range 100 {
		if fleetingress.ProbeDomain(ctx, "127.0.0.1", port, shop, nil, roots) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, tc := range []struct {
		name, domain string
		paths        []string
		roots        *x509.CertPool
		serving      bool
	}{
		{"a route that serves", shop, nil, roots, true},
		{"one with nothing behind it", shop, []string{"", "/down"}, roots, false},
		{"a path nothing covers", bare, nil, roots, false},
		{"a path a route covers", bare, []string{"/api"}, roots, true},
		{"a certificate that isn't trusted", shop, nil, x509.NewCertPool(), false},
		{"an answer slower than a look waits", shop, []string{"/slow"}, roots, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := fleetingress.ProbeDomain(ctx, "127.0.0.1", port, tc.domain, tc.paths, tc.roots)
			look := agent.FleetLook(ctx, &agentv1.FleetLookCall{Domain: tc.domain, Address: "127.0.0.1", Paths: tc.paths}, tc.roots, port)
			if own != tc.serving {
				t.Fatalf("the control plane's own look says %v", own)
			}
			if look.GetServing() != own {
				t.Errorf("the agent's look says %v (%s), the control plane's %v", look.GetServing(), look.GetReason(), own)
			}
			if !look.GetServing() && look.GetReason() == "" {
				t.Error("a look that didn't find it served says nothing of why")
			}
		})
	}
}
