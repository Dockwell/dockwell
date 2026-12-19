// SPDX-License-Identifier: AGPL-3.0-only

// Package rfc2136test provides a signed, in-memory primary on miekg/dns.
// Only the record operations used by the guarded conformance suite are served.
package rfc2136test

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// Secret signs requests to this disposable primary only.
const Secret = "ZHVtbXktdGVzdC1vbmx5LWRvY2t3ZWxsLWtleQ==" //nolint:gosec // fixed test fixture, never a production key

type key struct {
	name string
	typ  uint16
}

// Server is an in-memory signed primary for a single zone.
type Server struct {
	Addr    string
	srv     *dns.Server
	mu      sync.Mutex
	zone    string
	records map[key][]dns.RR
	denied  map[key]bool
	serial  uint32
}

// Start opens a TCP listener and waits until it can accept a request.
func Start(addr, zone string) (*Server, error) {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{Addr: l.Addr().String(), zone: dns.Fqdn(zone), records: map[key][]dns.RR{}, denied: map[key]bool{}, serial: 1}
	s.srv = &dns.Server{Listener: l, Handler: s, TsigSecret: map[string]string{"dockwell.": Secret}}
	ready := make(chan struct{})
	s.srv.MsgAcceptFunc = func(h dns.Header) dns.MsgAcceptAction {
		if h.Qdcount == 1 && int(h.Bits>>11)&15 == dns.OpcodeUpdate {
			return dns.MsgAccept
		}
		return dns.DefaultMsgAcceptFunc(h)
	}
	s.srv.NotifyStartedFunc = func() { close(ready) }
	go func() { _ = s.srv.ActivateAndServe() }()
	<-ready
	return s, nil
}

// Close stops the primary.
func (s *Server) Close() { _ = s.srv.Shutdown() }

// Deny simulates an update policy at a name and type.
func (s *Server) Deny(name, typ string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denied[key{dns.Fqdn(name), dns.StringToType[typ]}] = true
}

// SetSerial sets the SOA serial for the next read.
func (s *Server) SetSerial(serial uint32) { s.mu.Lock(); defer s.mu.Unlock(); s.serial = serial }

// Seed adds an owner record in zone-file syntax.
func (s *Server) Seed(line string) error {
	rr, err := dns.NewRR(line)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := of(rr)
	s.records[k] = append(s.records[k], rr)
	return nil
}

// SetTTL changes an RRset's TTL as an owner would at the server, outside any
// update Dockwell sends.
func (s *Server) SetTTL(name string, typ uint16, ttl uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rr := range s.records[key{strings.ToLower(dns.Fqdn(name)), typ}] {
		rr.Header().Ttl = ttl
	}
}

func of(rr dns.RR) key { return key{strings.ToLower(rr.Header().Name), rr.Header().Rrtype} }

// ServeDNS answers signed queries and applies conditional updates.
func (s *Server) ServeDNS(w dns.ResponseWriter, q *dns.Msg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := new(dns.Msg).SetReply(q)
	r.Authoritative = true
	sig := q.IsTsig()
	if sig == nil || w.TsigStatus() != nil {
		r.Rcode = dns.RcodeNotAuth
		if sig != nil {
			r.SetTsig("dockwell.", dns.HmacSHA256, 300, time.Now().Unix())
			r.IsTsig().Error = dns.RcodeBadSig
			if sig.Hdr.Name != "dockwell." {
				r.IsTsig().Error = dns.RcodeBadKey
			}
			if errors.Is(w.TsigStatus(), dns.ErrTime) {
				r.IsTsig().Error = dns.RcodeBadTime
			}
		}
		_ = w.WriteMsg(r)
		return
	}
	r.SetTsig(sig.Hdr.Name, sig.Algorithm, 300, time.Now().Unix())
	question := q.Question[0]
	switch {
	case !dns.IsSubDomain(s.zone, question.Name) || q.RecursionDesired:
		r.Rcode = dns.RcodeNotAuth
	case q.Opcode == dns.OpcodeUpdate:
		r.Rcode = s.update(q)
	case question.Qtype == dns.TypeSOA:
		r.Answer = []dns.RR{&dns.SOA{Hdr: dns.RR_Header{Name: s.zone, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60}, Ns: "ns." + s.zone, Mbox: "admin." + s.zone, Serial: s.serial}}
	case question.Qtype == dns.TypeNS:
		r.Answer = []dns.RR{&dns.NS{Hdr: dns.RR_Header{Name: s.zone, Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: 60}, Ns: "ns." + s.zone}}
	default:
		r.Answer = s.records[key{question.Name, question.Qtype}]
		if len(r.Answer) == 0 && question.Name != s.zone {
			r.Rcode = dns.RcodeNameError
			for k, records := range s.records {
				if k.name == question.Name && len(records) > 0 {
					r.Rcode = dns.RcodeSuccess
					break
				}
			}
			if r.Rcode == dns.RcodeNameError {
				_, parent, _ := strings.Cut(question.Name, ".")
				for k, records := range s.records {
					if k.name != "*."+parent || len(records) == 0 {
						continue
					}
					r.Rcode = dns.RcodeSuccess
					if k.typ == question.Qtype {
						for _, rr := range records {
							answer := dns.Copy(rr)
							answer.Header().Name = question.Name
							r.Answer = append(r.Answer, answer)
						}
					}
				}
			}
		}
	}
	_ = w.WriteMsg(r)
}

func (s *Server) update(m *dns.Msg) int {
	required := map[key][]dns.RR{}
	for _, rr := range m.Answer {
		k := of(rr)
		if rr.Header().Class == dns.ClassNONE {
			if k.typ == dns.TypeANY {
				for existing, list := range s.records {
					if existing.name == k.name && len(list) > 0 {
						return dns.RcodeYXDomain
					}
				}
			}
			if len(s.records[k]) != 0 {
				return dns.RcodeYXRrset
			}
		} else {
			required[k] = append(required[k], rr)
		}
	}
	for k, want := range required {
		if len(want) != len(s.records[k]) {
			return dns.RcodeNXRrset
		}
		for _, v := range want {
			if !slices.ContainsFunc(s.records[k], func(rr dns.RR) bool { return dns.IsDuplicate(v, rr) }) {
				return dns.RcodeNXRrset
			}
		}
	}
	for _, rr := range m.Ns {
		if s.denied[of(rr)] {
			return dns.RcodeRefused
		}
	}
	changed := false
	for _, rr := range m.Ns {
		k := of(rr)
		old := s.records[k]
		n := len(old)
		switch rr.Header().Class {
		case dns.ClassANY:
			delete(s.records, k)
		case dns.ClassNONE:
			rr.Header().Class = dns.ClassINET
			s.records[k] = slices.DeleteFunc(old, func(x dns.RR) bool { return dns.IsDuplicate(x, rr) })
		case dns.ClassINET:
			s.records[k] = append(old, rr)
		}
		changed = changed || n != len(s.records[k])
	}
	if changed {
		s.serial++
	}
	return dns.RcodeSuccess
}
