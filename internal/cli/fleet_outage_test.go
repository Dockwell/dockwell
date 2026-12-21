// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"testing"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// Stop serving anyway from the command line: dockwell changes apply carries the
// plan's code it was given to the apply it rebuilds (ADR 0147).
func TestApplyCarriesTheFleetOutageCode(t *testing.T) {
	codes := make(chan string, 3)
	stub := &stubChanges{
		get: func(string) *dockwellv1.Change {
			return &dockwellv1.Change{Id: stubChange, State: dockwellv1.ChangeState_CHANGE_STATE_PLANNED, Plan: &dockwellv1.Plan{Fingerprint: "1234567890", FleetOutage: true, Summary: &dockwellv1.PlanSummary{Change: 1}}}
		},
		apply: func(req *dockwellv1.ApplyChangeRequest) { codes <- req.GetAcceptFleetOutage() },
	}
	r := run(t, serveChanges(t, stub), "changes", "apply", stubChange, "--accept-fleet-outage", "12345678", "--yes")
	if len(codes) != 1 {
		t.Fatalf("applied %d times, said %s", len(codes), r.err)
	}
	if got := <-codes; got != "12345678" {
		t.Errorf("the apply carried the code %q, not 12345678", got)
	}
}
