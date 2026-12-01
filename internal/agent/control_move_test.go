// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// The agent follows no control plane below the highest generation it has seen,
// keeps a higher one across restarts, and, once it has seen one, follows no
// control plane that says none.
func TestTheAgentFollowsNoControlPlaneBelowItsGeneration(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	g, err := loadGenerations(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Accept(nil); err != nil {
		t.Fatalf("an agent that has seen none refused a control plane that says none: %v", err)
	}
	first := &agentv1.Generation{Number: 10, Id: "gen_a", Mac: []byte("m")}
	if err := g.Accept(first); err != nil {
		t.Fatal(err)
	}
	var lower errLowerGeneration
	for name, offered := range map[string]*agentv1.Generation{
		"none":                      nil,
		"lower":                     {Number: 9, Id: "gen_z"},
		"the same number, other ID": {Number: 10, Id: "gen_b"},
	} {
		if err := g.Accept(offered); !errors.As(err, &lower) {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
	if err := g.Accept(&agentv1.Generation{Number: 10, Id: "gen_a"}); err != nil {
		t.Fatalf("the same generation was refused: %v", err)
	}
	if err := g.Raise(&agentv1.Generation{Number: 20, Id: "gen_m"}); err != nil {
		t.Fatal(err)
	}
	if err := g.Raise(&agentv1.Generation{Number: 15, Id: "gen_l"}); err != nil {
		t.Fatal(err)
	}
	again, err := loadGenerations(dir)
	if err != nil || again.Seen().GetNumber() != 20 || again.Seen().GetId() != "gen_m" {
		t.Fatalf("after a restart the agent keeps %v, %v; want generation 20", again.Seen(), err)
	}
	if err := again.Accept(first); !errors.As(err, &lower) {
		t.Fatalf("the control plane a move left = %v, want refused", err)
	}
}

func TestEndingTheWayBackDropsOnlyTheMovesKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	moved := filepath.Join(dir, MovedFolder)
	if err := os.MkdirAll(moved, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mov_1.key", "mov_1.bundle"} {
		if err := os.WriteFile(filepath.Join(moved, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if dropped, err := endControlWayBack(dir, "mov_1"); err != nil || !dropped {
		t.Fatalf("ending the way back = %v, %v; want dropped", dropped, err)
	}
	if _, err := os.Stat(filepath.Join(moved, "mov_1.bundle")); err != nil {
		t.Fatalf("the sealed copy went with the key: %v", err)
	}
	if dropped, err := endControlWayBack(dir, "mov_1"); err != nil || dropped {
		t.Fatalf("ending it again = %v, %v; want nothing to drop", dropped, err)
	}
	for _, id := range []string{"", "../mov_1", "mov.1"} {
		if _, err := endControlWayBack(dir, id); err == nil {
			t.Errorf("endControlWayBack(%q) took it", id)
		}
	}
}
