// SPDX-License-Identifier: AGPL-3.0-only

// Package route53test serves the SDK's STS and Route 53 calls on an
// httptest server or beside the e2e fake Docker engine.
package route53test

import (
	"cmp"
	"encoding/xml"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// Account and ZoneID identify the default public hosted zone.
const (
	Account = "123456789012"
	ZoneID  = "ZDOCKWELL"
)

// Set is a simple record set in Route 53's XML representation.
type Set struct {
	Name   string
	Type   string
	TTL    int
	Values []string `xml:"ResourceRecords>ResourceRecord>Value"`
}

// MarshalXML emits a ResourceRecord per value, as the SDK expects.
func (s Set) MarshalXML(enc *xml.Encoder, start xml.StartElement) error {
	type value struct{ Value string }
	var records []value
	for _, v := range s.Values {
		records = append(records, value{v})
	}
	return enc.EncodeElement(struct {
		Name    string
		Type    string
		TTL     int
		Records []value `xml:"ResourceRecords>ResourceRecord"`
	}{s.Name, s.Type, s.TTL, records}, start)
}

type zone struct {
	ID      string `xml:"Id"`
	Name    string
	Private bool `xml:"Config>PrivateZone"`
}

// API has one account. ROOT identifies its root and RESTRICTED may not
// list zones. All other test keys identify IAM users on the same account.
type API struct {
	Mu       sync.Mutex
	zones    []zone
	sets     map[string]Set
	FailNext string
	DenyType string
	Requests []string
	Keys     []string
	Ambient  bool
	Batches  int
}

// New starts with one public zone.
func New(name string) *API {
	a := &API{sets: map[string]Set{}}
	a.AddZone(ZoneID, name, false)
	return a
}

// AddZone adds a listing fixture before serving.
func (a *API) AddZone(id, name string, private bool) {
	a.zones = append(a.zones, zone{"/hostedzone/" + id, name + ".", private})
}

// Put replaces a set as an outside writer.
func (a *API) Put(s Set) {
	a.Mu.Lock()
	defer a.Mu.Unlock()
	k := s.Name + " " + s.Type
	if len(s.Values) == 0 {
		delete(a.sets, k)
		return
	}
	slices.Sort(s.Values)
	a.sets[k] = s
}

// Records snapshots the default zone.
func (a *API) Records() map[string]Set {
	a.Mu.Lock()
	defer a.Mu.Unlock()
	return maps.Clone(a.sets)
}

func refuse(w http.ResponseWriter, code string) {
	status := http.StatusBadRequest
	if code == "AccessDenied" {
		status = http.StatusForbidden
	}
	if code == "429" {
		status = http.StatusTooManyRequests
		w.Header().Set("Retry-After", "2")
	}
	w.WriteHeader(status)
	if code == "InvalidChangeBatch" {
		// Route 53 uses its own root and message list for this error.
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<InvalidChangeBatch xmlns="https://route53.amazonaws.com/doc/2013-04-01/">
<Messages><Message>The record set does not match the change.</Message></Messages>
<RequestId>fake</RequestId></InvalidChangeBatch>`)
		return
	}
	_, _ = fmt.Fprintf(w, "<ErrorResponse><Error><Type>Sender</Type><Code>%s</Code><Message>refused</Message></Error><RequestId>fake</RequestId></ErrorResponse>", code)
}

// Route 53 starts at or after the requested name (labels reversed,
// including the trailing dot), then type, even when there is no exact hit.
func compareSets(a, b Set) int {
	reversed := func(name string) string {
		labels := strings.Split(name, ".")
		slices.Reverse(labels)
		return strings.Join(labels, ".") + "."
	}
	if order := strings.Compare(reversed(a.Name), reversed(b.Name)); order != 0 {
		return order
	}
	return cmp.Compare(dns.StringToType[a.Type], dns.StringToType[b.Type])
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Mu.Lock()
	defer a.Mu.Unlock()
	w.Header().Set("Content-Type", "text/xml")
	_, auth, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	key, _, _ := strings.Cut(auth, "/")
	a.Keys = append(a.Keys, key)
	a.Requests = append(a.Requests, r.Method+" "+r.URL.RequestURI())
	if strings.Contains(fmt.Sprint(r.Header), "ambient") {
		a.Ambient = true
	}
	if key == "" {
		refuse(w, "InvalidClientTokenId")
		return
	}
	if a.FailNext != "" {
		code := a.FailNext
		a.FailNext = ""
		refuse(w, code)
		return
	}
	if r.URL.Path == "/" && r.FormValue("Action") == "GetCallerIdentity" {
		principal := "user/dockwell"
		if key == "ROOT" {
			principal = "root"
		}
		_, _ = fmt.Fprintf(w, "<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:iam::%s:%s</Arn><Account>%s</Account><UserId>test</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>", Account, principal, Account)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/2013-04-01")
	q := r.URL.Query()
	if path == "/hostedzone" {
		if key == "RESTRICTED" {
			refuse(w, "AccessDenied")
			return
		}
		start, _ := strconv.Atoi(q.Get("marker"))
		if q.Get("maxitems") != "100" || start < 0 || start >= len(a.zones) {
			refuse(w, "InvalidInput")
			return
		}
		end := min(start+100, len(a.zones))
		_ = xml.NewEncoder(w).Encode(struct {
			XMLName     xml.Name `xml:"ListHostedZonesResponse"`
			Zones       []zone   `xml:"HostedZones>HostedZone"`
			IsTruncated bool
			NextMarker  int
		}{Zones: a.zones[start:end], IsTruncated: end < len(a.zones), NextMarker: end})
		return
	}
	for _, z := range a.zones {
		if path == z.ID {
			_ = xml.NewEncoder(w).Encode(struct {
				XMLName    xml.Name `xml:"GetHostedZoneResponse"`
				HostedZone zone
				NS         []string `xml:"DelegationSet>NameServers>NameServer"`
			}{HostedZone: z, NS: []string{"NS1.example.org.", "ns2.example.org."}})
			return
		}
	}
	if path != "/hostedzone/"+ZoneID+"/rrset" {
		refuse(w, "NoSuchHostedZone")
		return
	}
	if r.Method == http.MethodGet {
		if q.Get("maxitems") != "1" {
			refuse(w, "InvalidInput")
			return
		}
		var sets []Set
		start := Set{Name: strings.TrimSuffix(q.Get("name"), "."), Type: q.Get("type")}
		for _, s := range a.sets {
			if compareSets(s, start) >= 0 {
				sets = append(sets, s)
			}
		}
		slices.SortFunc(sets, compareSets)
		truncated := len(sets) > 1
		if len(sets) > 0 {
			sets = sets[:1]
			sets[0].Name += "."
		}
		_ = xml.NewEncoder(w).Encode(struct {
			XMLName     xml.Name `xml:"ListResourceRecordSetsResponse"`
			Sets        []Set    `xml:"ResourceRecordSets>ResourceRecordSet"`
			IsTruncated bool
		}{Sets: sets, IsTruncated: truncated})
		return
	}
	a.change(w, r)
}

func (a *API) change(w http.ResponseWriter, r *http.Request) {
	var batch struct {
		Changes []struct {
			Action string
			Set    Set `xml:"ResourceRecordSet"`
		} `xml:"ChangeBatch>Changes>Change"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch.Changes) == 0 {
		refuse(w, "InvalidInput")
		return
	}
	// Authorize the whole batch before validating even its first change.
	for _, c := range batch.Changes {
		if c.Set.Type == a.DenyType {
			refuse(w, "AccessDenied")
			return
		}
	}
	next := maps.Clone(a.sets)
	for _, c := range batch.Changes {
		s := c.Set
		s.Name = strings.TrimSuffix(s.Name, ".")
		slices.Sort(s.Values)
		k := s.Name + " " + s.Type
		old, ok := next[k]
		switch {
		case c.Action == "CREATE" && !ok && len(s.Values) > 0:
			next[k] = s
		case c.Action == "DELETE" && ok && old.TTL == s.TTL && slices.Equal(old.Values, s.Values):
			delete(next, k)
		default:
			refuse(w, "InvalidChangeBatch")
			return
		}
	}
	a.sets = next
	a.Batches++
	_, _ = fmt.Fprintf(w, "<ChangeResourceRecordSetsResponse><ChangeInfo><Id>/change/test</Id><Status>PENDING</Status><SubmittedAt>%s</SubmittedAt></ChangeInfo></ChangeResourceRecordSetsResponse>", time.Now().UTC().Format(time.RFC3339))
}
