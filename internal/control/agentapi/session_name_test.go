// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"fmt"
	"testing"
)

// A server renamed while its agent is connected is called by its new name in what
// its session says from then on (ADR 0128).
func TestASessionSaysTheNameAServerWasRenamedTo(t *testing.T) {
	s := &Session{server: "srv_1", name: newSessionName("web-1")}
	a := &Agents{sessions: map[string]*Session{"srv_1": s}}
	if got := s.Name(); got != "web-1" {
		t.Fatalf("it says %q", got)
	}
	a.Renamed("srv_1", "web-2")
	a.Renamed("srv_gone", "web-3")
	if got, said := s.Name(), fmt.Sprintf("%s's agent", s.name); got != "web-2" || said != "web-2's agent" {
		t.Errorf("after the rename it says %q and %q", got, said)
	}
	var none *sessionName
	if none.String() != "" {
		t.Error("no name says something")
	}
}
