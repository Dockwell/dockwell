// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/store"
)

// The move's ticket never goes on a command line, where every user of the
// machine can read it: receive takes it from DOCKWELL_RECEIVE, as the install
// script hands it over, or from standard input, and refuses one given as an
// argument without echoing it (L5).
func TestReceiveTakesTheTicketOffTheCommandLine(t *testing.T) {
	t.Parallel()
	r := run(t, map[string]string{"DOCKWELL_DATA_DIR": t.TempDir()}, "control", "receive", "dwm1.secretpart")
	if r.code == exitOK || !strings.Contains(r.err, "doesn't take the ticket on the command line") || strings.Contains(r.err, "secretpart") {
		t.Fatalf("receive with the ticket as an argument = %d, %q", r.code, r.err)
	}
	piped := IO{Getenv: func(string) string { return "" }, In: strings.NewReader("  dwm1.piped\n"), Interactive: func() bool { return false }, Err: &bytes.Buffer{}}
	if got, err := receiveTicket(piped); err != nil || got != "dwm1.piped" {
		t.Fatalf("a piped ticket = %q, %v", got, err)
	}
	asked := &bytes.Buffer{}
	typed := IO{Getenv: func(string) string { return "" }, In: strings.NewReader("dwm1.typed\n"), Interactive: func() bool { return true }, Err: asked}
	if got, err := receiveTicket(typed); err != nil || got != "dwm1.typed" || !strings.Contains(asked.String(), "Paste the ticket") {
		t.Fatalf("a typed ticket = %q, %v, asked %q", got, err, asked.String())
	}
	fromEnv := IO{Getenv: func(k string) string { return map[string]string{envReceive: "dwm1.env"}[k] }, In: strings.NewReader("dwm1.stdin\n"), Interactive: func() bool { return false }}
	if got, err := receiveTicket(fromEnv); err != nil || got != "dwm1.env" {
		t.Fatalf("a ticket in %s = %q, %v", envReceive, got, err)
	}
	none := IO{Getenv: func(string) string { return "" }, In: strings.NewReader(""), Interactive: func() bool { return false }}
	if _, err := receiveTicket(none); err == nil {
		t.Fatal("no ticket at all was taken")
	}
}

// newControlPlane is a control plane's data directory, with its key and store,
// as a first start leaves it.
func newControlPlane(t *testing.T) (datadir.Dir, *store.DB) {
	t.Helper()
	dir := datadir.Dir{Root: t.TempDir()}
	if err := datadir.Ensure(dir.Control()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir.SealKey(), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	return dir, db
}

// A machine is set aside for a move only when the control plane it made at its
// install is empty: a store kept elsewhere, as in Postgres, or one holding a
// change, is refused with why (L10, L11).
func TestOnlyAnEmptyControlPlaneIsSetAsideForAMove(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	quiet := IO{Getenv: func(string) string { return "" }}
	elsewhere := datadir.Dir{Root: t.TempDir()}
	if err := datadir.Ensure(elsewhere.Control()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(elsewhere.SealKey(), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := setAsideNewInstall(ctx, quiet, elsewhere, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("a control plane kept in Postgres = %v, want refused, naming PostgreSQL", err)
	}

	dir, db := newControlPlane(t)
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		return tx.CreateChange(ctx, store.Change{ID: "chg_1", Summary: "s", Actor: "tests", State: store.ChangeApplied, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := setAsideNewInstall(ctx, quiet, dir, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "services or changes") {
		t.Fatalf("a control plane with a change = %v, want refused", err)
	}
	if _, err := os.Stat(dir.Control()); err != nil {
		t.Fatalf("a refused control plane was set aside: %v", err)
	}

	empty, db := newControlPlane(t)
	_ = db.Close()
	out := &bytes.Buffer{}
	if _, err := setAsideNewInstall(ctx, quiet, empty, out); err != nil || !strings.Contains(out.String(), "Set aside") {
		t.Fatalf("an empty control plane = %v, %q; want it set aside", err, out.String())
	}
}

// A store whose control plane moved away doesn't lead again, as one restored
// from a backup of its files or a snapshot would; a handover a stop left behind
// is given back as it starts (L4, L1).
func TestAStoreThatMovedAwayDoesntLeadAgain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, db := newControlPlane(t)
	defer db.Close()
	if err := checkMovedAway(ctx, logger, db); err != nil {
		t.Fatalf("a store that never moved: %v", err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateControlMove(ctx, store.ControlMove{
			ID: "mov_1", Address: "https://203.0.113.9:7443", PlanDigest: "d", SecretHash: []byte("h"),
			ExpiresAt: now.Add(time.Hour), Actor: "tests", CreatedAt: now, FromServer: "srv_old",
		}); err != nil {
			return err
		}
		_, err := tx.PrepareControlMove(ctx, "mov_1", "new", []byte("k"), 5, "gen_5", now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkMovedAway(ctx, logger, db); err != nil {
		t.Fatalf("a handover left behind: %v", err)
	}
	var m store.ControlMove
	if err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, "mov_1"); return err }); err != nil || m.State != store.ControlMoveReady {
		t.Fatalf("the handover left behind = %+v, %v; want given back", m, err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.PrepareControlMove(ctx, "mov_1", "new", []byte("k"), 5, "gen_5", now); err != nil {
			return err
		}
		_, err := tx.CommitControlMove(ctx, "mov_1", []byte("d"), now, now.Add(time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkMovedAway(ctx, logger, db); err == nil || !strings.Contains(err.Error(), "moved to https://203.0.113.9:7443") {
		t.Fatalf("a store that moved away = %v, want refused, naming where it went", err)
	}
}
