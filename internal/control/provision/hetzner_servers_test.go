// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Hetzner seen through Servers sends exactly the requests Provider does, byte
// for byte, and those are the requests main sent before ADR 0146 (pinned
// below), so Hetzner's behaviour doesn't change.
func TestHetznerRequestsAreTheSameThroughServers(t *testing.T) {
	t.Parallel()
	record := func(run func(Provider, Servers)) []string {
		var mu sync.Mutex
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Authorization")+" "+r.Header.Get("Content-Type")+" "+string(body))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/servers":
				_, _ = io.WriteString(w, `{"server":{"id":7,"name":"edge-1","status":"initializing","labels":{"dockwell-owner":"dw-1"}},"action":{"id":12,"status":"running"}}`)
			case r.URL.Path == "/servers/7" && r.Method == http.MethodGet:
				_, _ = io.WriteString(w, `{"server":{"id":7,"name":"edge-1","status":"running","labels":{"dockwell-owner":"dw-1"}}}`)
			case r.URL.Path == "/servers/7":
				_, _ = io.WriteString(w, `{"action":{"id":13,"status":"running"}}`)
			case strings.HasPrefix(r.URL.Path, "/actions/"):
				_, _ = io.WriteString(w, `{"action":{"id":12,"status":"success"}}`)
			case r.URL.Path == "/servers":
				_, _ = io.WriteString(w, `{"servers":[{"id":7,"name":"edge-1","labels":{"dockwell-owner":"dw-1"}}]}`)
			case r.URL.Path == "/pricing":
				_, _ = io.WriteString(w, `{"pricing":{"currency":"EUR"}}`)
			default:
				_, _ = io.WriteString(w, `{"locations":[],"server_types":[],"images":[],"ssh_keys":[],"load_balancer_types":[]}`)
			}
		}))
		defer srv.Close()
		h := &hetzner{token: fakeToken, base: srv.URL, client: *srv.Client(), interval: time.Millisecond}
		run(h, asHetznerServers(h))
		return seen
	}
	spec := ServerSpec{Name: "edge-1", Location: "fsn1", Type: "cx23", Image: "ubuntu-24.04", SSHKey: "k", UserData: "#cloud-config\n", Owner: "dw-1", Labels: map[string]string{"pool": "edge"}}
	direct := record(func(p Provider, _ Servers) {
		ctx := t.Context()
		_ = p.Check(ctx)
		_, _ = p.Catalog(ctx)
		_, _, _ = p.CreateServer(ctx, spec)
		_, _ = p.Server(ctx, 7)
		_, _ = p.ServerNameTaken(ctx, "edge-1")
		_, _ = p.FindServer(ctx, "dw-1")
		_ = p.Wait(ctx, 12)
		_, _ = p.DeleteServer(ctx, 7)
	})
	adapted := record(func(_ Provider, s Servers) {
		ctx := t.Context()
		_, _ = s.Check(ctx)
		_, _ = s.Catalog(ctx)
		_, _, _ = s.CreateServer(ctx, spec)
		_, _ = s.Server(ctx, "7")
		_, _ = s.ServerNameTaken(ctx, "edge-1")
		_, _ = s.FindServers(ctx, "dw-1")
		_ = s.Wait(ctx, "12")
		_, _ = s.DeleteServer(ctx, "7")
	})
	if !slices.Equal(direct, adapted) {
		t.Fatalf("requests through Servers differ:\n%s\nfrom Provider's:\n%s", strings.Join(adapted, "\n"), strings.Join(direct, "\n"))
	}
	auth := "Bearer " + fakeToken
	pinned := []string{
		"GET /servers?per_page=1 " + auth + "  ",
		"GET /pricing " + auth + "  ",
		"GET /locations?page=1&per_page=50 " + auth + "  ",
		"GET /server_types?page=1&per_page=50 " + auth + "  ",
		"GET /images?page=1&per_page=50&type=system " + auth + "  ",
		"GET /ssh_keys?page=1&per_page=50 " + auth + "  ",
		"GET /load_balancer_types?page=1&per_page=50 " + auth + "  ",
		"POST /servers " + auth + ` application/json {"image":"ubuntu-24.04","labels":{"dockwell-owner":"dw-1","pool":"edge"},"location":"fsn1","name":"edge-1","public_net":{"enable_ipv4":true,"enable_ipv6":true},"server_type":"cx23","ssh_keys":["k"],"user_data":"#cloud-config\n"}`,
		"GET /servers/7 " + auth + "  ",
		"GET /servers?name=edge-1&page=1&per_page=50 " + auth + "  ",
		"GET /servers?label_selector=dockwell-owner%3Ddw-1&page=1&per_page=50 " + auth + "  ",
		"GET /actions/12 " + auth + "  ",
		"DELETE /servers/7 " + auth + "  ",
	}
	if !slices.Equal(direct, pinned) {
		t.Fatalf("Hetzner's requests changed:\n%s", strings.Join(direct, "\n"))
	}
}
