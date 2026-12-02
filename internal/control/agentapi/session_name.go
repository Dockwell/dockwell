// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import "sync/atomic"

// sessionName is a server's name as its session says it, in its errors and logs.
// A rename changes it while the stream stays up (ADR 0128).
type sessionName struct{ v atomic.Pointer[string] }

func newSessionName(name string) *sessionName {
	n := &sessionName{}
	n.v.Store(&name)
	return n
}

// String is the name as it is now.
func (n *sessionName) String() string {
	if n == nil {
		return ""
	}
	if p := n.v.Load(); p != nil {
		return *p
	}
	return ""
}

// Renamed says the server is now called name, so what its sessions say from now
// on uses it.
func (a *Agents) Renamed(server, name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s, ok := a.sessions[server]; ok {
		s.name.v.Store(&name)
	}
}
