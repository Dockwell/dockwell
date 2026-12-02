// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

type returnProof struct {
	Install string                                `json:"install"`
	Move    string                                `json:"move"`
	Number  int64                                 `json:"generation"`
	ID      string                                `json:"generation_id"`
	URL     string                                `json:"control_url"`
	Servers map[string]identity.ReturnCertificate `json:"servers"`
}

func (p returnProof) matches(move string, gen *agentv1.Generation, url string) bool {
	return p.Move == move && p.Number == gen.GetNumber() && p.ID == gen.GetId() && p.URL == url
}

func returnMAC(key *seal.Key, raw []byte) []byte {
	k := key.Derive("control undo return proof")
	defer clear(k)
	h := hmac.New(sha256.New, k)
	h.Write(raw)
	return h.Sum(nil)
}

func makeReturnDecision(key *seal.Key, install, move string, gen *agentv1.Generation, url string, servers []store.Server) (store.ControlUndo, error) {
	p := returnProof{
		Install: install, Move: move, Number: gen.GetNumber(), ID: gen.GetId(), URL: url,
		Servers: make(map[string]identity.ReturnCertificate, len(servers)),
	}
	for i := range servers {
		s := &servers[i]
		p.Servers[s.ID] = identity.ReturnCertificate{Current: s.CertSerial, Previous: s.PrevCertSerial, KeyHash: s.CertKeyHash, NotAfter: s.CertNotAfter}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return store.ControlUndo{}, err
	}
	return store.ControlUndo{Move: move, Proof: raw, MAC: returnMAC(key, raw)}, nil
}

func verifyReturnDecision(key *seal.Key, install string, d store.ControlUndo) (returnProof, error) {
	var p returnProof
	if !hmac.Equal(d.MAC, returnMAC(key, d.Proof)) {
		return p, errors.New("the certificate return proof isn't signed by this install")
	}
	if err := json.Unmarshal(d.Proof, &p); err != nil {
		return p, err
	}
	if p.Install != install || p.Move != d.Move || p.ID == "" || p.Number <= 0 || p.Servers == nil {
		return p, errors.New("the certificate return proof doesn't name this install's undo")
	}
	return p, nil
}
