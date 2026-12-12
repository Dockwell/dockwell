// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
)

type delegationServer struct {
	mu          sync.Mutex
	delegations map[string]dnsproviders.DelegationResult
	auth        map[string]dnsproviders.AuthoritativeAnswer
	zoneTTLs    map[string]uint32
	signed      map[string]string
	cf          *cftest.API
	hz          *hztest.API
}

func authOverrideKey(ns, name, rrType string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(ns)), ".") + "|" +
		strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".") + "|" +
		strings.ToUpper(strings.TrimSpace(rrType))
}

// serveDelegation serves a steerable loopback HTTP stand-in for public NS
// delegation, parent referrals, zone TTLs and authoritative DNS lookups
// (DOCKWELL_TEST_DELEGATION, ADR 0138). By default every zone reports
// "unavailable" so existing e2e flows that do not steer delegation keep exact
// two-provider disambiguation behavior.
func serveDelegation(addr string, cf *cftest.API, hz *hztest.API) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		log.Fatalf("can't serve delegation stand-in at the address FAKEDOCKER_DELEGATION names: %v", err)
	}
	ds := &delegationServer{
		delegations: map[string]dnsproviders.DelegationResult{},
		auth:        map[string]dnsproviders.AuthoritativeAnswer{},
		zoneTTLs:    map[string]uint32{},
		signed:      map[string]string{},
		cf:          cf,
		hz:          hz,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/delegation", ds.handleDelegation)
	mux.HandleFunc("/authoritative", ds.handleAuthoritative)
	mux.HandleFunc("/zone-ttl", ds.handleZoneTTL)
	mux.HandleFunc("/dnskey", ds.handleDNSKEY)
	mux.HandleFunc("/reset", ds.handleReset)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
}

func (d *delegationServer) handleDelegation(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		zone := strings.TrimRight(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("zone"))), ".")
		d.mu.Lock()
		res, ok := d.delegations[zone]
		d.mu.Unlock()
		if !ok {
			res = dnsproviders.DelegationResult{
				Zone:        zone,
				State:       dnsproviders.DelegationUnavailable,
				Reason:      dnsproviders.DelegationReasonNoReply,
				ParentState: dnsproviders.DelegationUnavailable,
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	case http.MethodPost:
		var body struct {
			Zone              string                       `json:"zone"`
			State             dnsproviders.DelegationState `json:"state"`
			Reason            string                       `json:"reason"`
			Nameservers       []string                     `json:"nameservers"`
			ParentState       dnsproviders.DelegationState `json:"parent_state"`
			ParentNameservers []string                     `json:"parent_nameservers"`
			ParentTTL         uint32                       `json:"parent_ttl"`
			DSPresent         bool                         `json:"ds_present"`
			Detail            string                       `json:"detail"`
			Clear             bool                         `json:"clear"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		zone := strings.TrimRight(strings.ToLower(strings.TrimSpace(body.Zone)), ".")
		d.mu.Lock()
		if body.Clear {
			delete(d.delegations, zone)
		} else {
			res := dnsproviders.DelegationResult{
				Zone:              zone,
				State:             body.State,
				Reason:            body.Reason,
				Nameservers:       dnsproviders.NormalizeNameservers(body.Nameservers),
				ParentState:       body.ParentState,
				ParentNameservers: dnsproviders.NormalizeNameservers(body.ParentNameservers),
				ParentTTL:         body.ParentTTL,
				DSPresent:         body.DSPresent,
				Detail:            body.Detail,
			}
			if res.State == dnsproviders.DelegationAgreed && res.ParentState == "" && len(res.ParentNameservers) == 0 {
				res.ParentState = dnsproviders.DelegationAgreed
				res.ParentNameservers = slices.Clone(res.Nameservers)
			}
			d.delegations[zone] = res
		}
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (d *delegationServer) handleZoneTTL(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		zone := strings.TrimRight(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("zone"))), ".")
		d.mu.Lock()
		ttl := d.zoneTTLs[zone]
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]uint32{"ttl": ttl})
	case http.MethodPost:
		var body struct {
			Zone  string `json:"zone"`
			TTL   uint32 `json:"ttl"`
			Clear bool   `json:"clear"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		zone := strings.TrimRight(strings.ToLower(strings.TrimSpace(body.Zone)), ".")
		d.mu.Lock()
		if body.Clear || body.TTL == 0 {
			delete(d.zoneTTLs, zone)
		} else {
			d.zoneTTLs[zone] = body.TTL
		}
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleDNSKEY says whether the source zone serves DNSKEY records. A zone is
// unsigned unless a flow sets it "present" or "unknown".
func (d *delegationServer) handleDNSKEY(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		zone := strings.TrimRight(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("zone"))), ".")
		d.mu.Lock()
		state := d.signed[zone]
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"present": state == "present", "known": state != "unknown"})
	case http.MethodPost:
		var body struct {
			Zone  string `json:"zone"`
			State string `json:"state"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		zone := strings.TrimRight(strings.ToLower(strings.TrimSpace(body.Zone)), ".")
		d.mu.Lock()
		if body.State == "" {
			delete(d.signed, zone)
		} else {
			d.signed[zone] = body.State
		}
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (d *delegationServer) handleAuthoritative(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ns := strings.TrimRight(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("ns"))), ".")
		name := strings.TrimRight(strings.ToLower(strings.TrimSpace(r.URL.Query().Get("name"))), ".")
		rrType := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("type")))
		d.mu.Lock()
		ans, ok := d.auth[authOverrideKey(ns, name, rrType)]
		d.mu.Unlock()
		if !ok {
			ans = d.liveFromStandIns(ns, name, rrType)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ans)
	case http.MethodPost:
		var body struct {
			Nameserver    string   `json:"nameserver"`
			Name          string   `json:"name"`
			Type          string   `json:"type"`
			Authoritative bool     `json:"authoritative"`
			RCode         int      `json:"rcode"`
			Addresses     []string `json:"addresses"`
			Clear         bool     `json:"clear"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		key := authOverrideKey(body.Nameserver, body.Name, body.Type)
		d.mu.Lock()
		if body.Clear {
			delete(d.auth, key)
		} else {
			d.auth[key] = dnsproviders.AuthoritativeAnswer{
				Nameserver:    strings.TrimRight(strings.ToLower(strings.TrimSpace(body.Nameserver)), "."),
				Name:          strings.TrimRight(strings.ToLower(strings.TrimSpace(body.Name)), "."),
				Type:          strings.ToUpper(strings.TrimSpace(body.Type)),
				Authoritative: body.Authoritative,
				RCode:         body.RCode,
				Addresses:     body.Addresses,
			}
		}
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (d *delegationServer) handleReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	d.mu.Lock()
	clear(d.delegations)
	clear(d.auth)
	clear(d.zoneTTLs)
	clear(d.signed)
	d.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (d *delegationServer) liveFromStandIns(ns, name, rrType string) dnsproviders.AuthoritativeAnswer {
	out := dnsproviders.AuthoritativeAnswer{
		Nameserver:    ns,
		Name:          name,
		Type:          rrType,
		Authoritative: true,
		RCode:         0,
	}
	hzNS := dnsproviders.NormalizeNameservers(hztest.DefaultNameservers)
	if d.hz != nil && slices.Contains(hzNS, ns) {
		for _, zone := range []string{"example.com", "example.org"} {
			if name != zone && !strings.HasSuffix(name, "."+zone) {
				continue
			}
			rel := "@"
			if name != zone {
				rel = strings.TrimSuffix(name, "."+zone)
			}
			for _, rr := range d.hz.RRSets(zone) {
				if strings.EqualFold(rr.Name, rel) && strings.EqualFold(rr.Type, rrType) {
					for _, rec := range rr.Records {
						out.Addresses = append(out.Addresses, rec.Value)
					}
				}
			}
		}
		return out
	}
	cfNS := dnsproviders.NormalizeNameservers(cftest.DefaultNameservers)
	if d.cf != nil && slices.Contains(cfNS, ns) {
		for _, zone := range []string{"example.com", "example.org"} {
			if name != zone && !strings.HasSuffix(name, "."+zone) {
				continue
			}
			for _, rec := range d.cf.Records(zone) {
				if strings.EqualFold(rec.Name, name) && strings.EqualFold(rec.Type, rrType) {
					out.Addresses = append(out.Addresses, rec.Content)
				}
			}
		}
		return out
	}
	return out
}
