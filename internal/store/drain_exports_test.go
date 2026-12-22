// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	_ "github.com/dockwell/dockwell/internal/control/audit" // production projections
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestOnlyExportingWritersMutateEvents(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		"insertEvent": 1, "UpdateEvent": 1, "CreateChange": 1, "StartApplying": 1, "SetChangeProgress": 1, "SetStepProgress": 1, "SetChangeState": 1,
		"RecordCIDeploy": 1, "EnqueueCIStatusForChange": 1, "CIStatusMarkDelivered": 3,
		"CIStatusMarkRetry": 1, "CIStatusMarkSuperseded": 1, "CIStatusMarkFinal": 1, "CIStatusRequeueLatest": 1,
		// Preview groups don't name changes. Restore edits an offline copy.
		"EnqueuePreviewCIStatus": 1, "ClearPendingCIStatusesInSnapshot": 1,
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, _ := d.(*ast.FuncDecl)
			key := ""
			if fn != nil {
				key = fn.Name.Name
			}
			writes, hook := exportWrites(d)
			if writes > 0 {
				want[key] -= writes
			}
			if writes > 0 && !hook && key != "EnqueuePreviewCIStatus" && key != "ClearPendingCIStatusesInSnapshot" {
				t.Errorf("%s: %s writes without exporting", name, key)
			}
		}
	}
	for name, n := range want {
		if n != 0 {
			t.Errorf("unreviewed mutation in %s (difference %d)", name, n)
		}
	}
}

func exportChange(id string) store.Change {
	return store.Change{ID: id, Actor: "user:usr_a", Summary: "test", State: store.ChangePlanned, Plan: []byte("{}"), Fingerprint: "test", CreatedAt: time.Now()}
}

func subscribe(t *testing.T, db *store.DB, name string, sources ...string) {
	t.Helper()
	ctx := t.Context()
	spec, err := proto.Marshal(&r.DrainSpec{Connection: "logs", Sources: sources, Install: true})
	if err != nil {
		t.Fatal(err)
	}
	revise(t, db, func(tx *store.RevisionTx) error {
		c := exportChange("chg_" + name)
		c.Actor = "dockwell"
		if err := tx.CreateChange(ctx, c); err != nil {
			return err
		}
		_, err := tx.AddRevision(ctx, store.NewRevision{Kind: "drain", Scope: "org_1", ID: "drn_" + name, Name: name, Spec: spec, Change: c.ID, At: time.Now()})
		return err
	})
}

func page(t *testing.T, db *store.DB, p store.DrainPosition) []store.DrainExport {
	t.Helper()
	var rows []store.DrainExport
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		_, err := tx.ReadDrainPage(t.Context(), p, func(e store.DrainExport) bool { rows = append(rows, e); return true })
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestDrainAuditMutations(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		record := func(id string) store.Event {
			return store.Event{ID: id, At: time.Now(), Actor: "user:usr_a", Action: "auth.sign_in", Subject: "usr_a", Detail: "first"}
		}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.RecordEvent(ctx, record("old")) }); err != nil {
			t.Fatal(err)
		}
		subscribe(t, db, "both", drain.SourceActivity, drain.SourceAudit)
		rollback := errors.New("abort")
		write := func(tx *store.Tx) error {
			if err := tx.RecordEvent(ctx, record("evt_a")); err != nil {
				return err
			}
			for _, want := range []bool{true, false} {
				got, err := tx.RecordEventOnce(ctx, record("evt_b"))
				if err != nil {
					return err
				}
				if got != want {
					return fmt.Errorf("insert once: %v", got)
				}
			}
			return tx.UpdateEvent(ctx, store.Event{ID: "evt_a", Action: "auth.sign_in", At: time.Now(), Detail: "second"})
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := write(tx); err != nil {
				return err
			}
			return rollback
		}); !errors.Is(err, rollback) {
			t.Fatal(err)
		}
		if err := db.Update(ctx, write); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			e := record("audit_only")
			e.Action = "auth.refused"
			return tx.RecordEvent(ctx, e)
		}); err != nil {
			t.Fatal(err)
		}
		rows := page(t, db, store.DrainPosition{Source: drain.SourceAudit})
		if len(rows) != 4 || rows[0].Seq != 1 || rows[2].Subject != "evt_a" || !rows[2].Rewrite || rows[0].Rewrite {
			t.Fatal(rows)
		}
		for i, want := range []string{"first", "first", "second", "first"} {
			var e v.AuditEvent
			if err := protojson.Unmarshal([]byte(rows[i].Payload), &e); err != nil || e.GetDetail() != want || e.GetSubject() != "usr_a" || e.GetEvent().GetId() != rows[i].Subject {
				t.Fatalf("%v %v", rows[i], err)
			}
		}
		if got := page(t, db, store.DrainPosition{Source: drain.SourceActivity}); len(got) != 3 || !got[2].Rewrite || strings.Contains(got[0].Payload, "first") {
			t.Fatal(got)
		}
		// A store error must still roll back the mutation, even if the caller
		// ignores it. Simulate an outbox that cannot accept its next entry.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := store.ExecForTest(ctx, tx, "DELETE FROM drain_streams WHERE source='audit-log'"); err != nil {
				return err
			}
			_ = tx.RecordEvent(ctx, record("bad"))
			return nil
		}); err == nil {
			t.Fatal("committed a mutation without its export")
		}
	})
}

func TestDrainChangeTransitions(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		subscribe(t, db, "timeline", drain.SourceActivity)
		write := func(tx *store.RevisionTx) error {
			for i, state := range []string{store.ChangeApplied, store.ChangeFailed, store.ChangeDiscarded, store.ChangeApplied} {
				c := exportChange(fmt.Sprintf("chg_%d", i))
				if i == 3 {
					c.Reverts = "chg_0"
				}
				if err := tx.CreateChange(ctx, c); err != nil {
					return err
				}
				if state != store.ChangeDiscarded {
					if err := tx.StartApplying(ctx, c.ID, c.Actor, "panel", []byte("{}"), time.Now()); err != nil {
						return err
					}
					if err := tx.SetChangeProgress(ctx, c.ID, []byte("{}")); err != nil {
						return err
					}
				}
				if err := tx.SetChangeState(ctx, c.ID, state, "", time.Now()); err != nil {
					return err
				}
			}
			return nil
		}
		abort := errors.New("rollback")
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := write(tx); err != nil {
				return err
			}
			return abort
		}); !errors.Is(err, abort) {
			t.Fatal(err)
		}
		revise(t, db, write)
		rows := page(t, db, store.DrainPosition{Source: drain.SourceActivity})
		var got []string
		for i, row := range rows {
			var e v.Event
			if err := protojson.Unmarshal([]byte(row.Payload), &e); err != nil || row.Seq != int64(i+1) || row.Rewrite == (e.GetAction() == "change.planned") {
				t.Fatalf("%+v: %v", row, err)
			}
			got = append(got, strings.TrimPrefix(e.GetAction(), "change.")+e.GetChange().GetUndoneBy())
		}
		if !slices.Equal(got, strings.Fields("planned applying applied planned applying failed planned discarded planned applying applied appliedchg_3")) {
			t.Fatal(got)
		}
	})
}

func TestDrainCommitOrderAndFence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, location := storetest.Open(t, b)
		subscribe(t, db, "audit", drain.SourceAudit)
		other, err := store.OpenExisting(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		var order []string
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i := range 24 {
			wg.Go(func() {
				writer := []*store.DB{db, other}[i%2]
				if err := writer.Update(ctx, func(tx *store.Tx) error {
					id := fmt.Sprintf("evt_%d", i)
					if err := tx.RecordEvent(ctx, store.Event{ID: id, Action: "auth.sign_in", At: time.Now()}); err != nil {
						return err
					}
					mu.Lock()
					order = append(order, id)
					mu.Unlock()
					return nil
				}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		rows := page(t, db, store.DrainPosition{Source: drain.SourceAudit})
		if len(rows) != 24 {
			t.Fatal(len(rows))
		}
		for i, r := range rows {
			if r.Seq != int64(i+1) || r.Subject != order[i] {
				t.Fatal(i, r, order)
			}
		}
		var first store.DrainLease
		var p store.DrainPosition
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			first, err = tx.ClaimDrainSender(ctx, "one", time.Now())
			if err != nil {
				return err
			}
			p, _, err = tx.DrainPosition(ctx, "drn_audit", drain.SourceAudit, 1)
			if err != nil {
				return err
			}
			if p.Seq != 0 {
				return fmt.Errorf("first: %v", p)
			}
			p.DrainCursor = rows[4].DrainCursor
			return tx.SaveDrainPosition(ctx, first, p)
		}); err != nil {
			t.Fatal(err)
		}
		if err := other.Update(ctx, func(tx *store.Tx) error {
			second, err := tx.ClaimDrainSender(ctx, "two", time.Now().Add(time.Minute))
			if err != nil {
				return err
			}
			if second.Epoch <= first.Epoch {
				return fmt.Errorf("takeover: %v", second)
			}
			return tx.PruneDrainExports(ctx, second, time.Now())
		}); err != nil {
			t.Fatal(err)
		}
		p.DrainCursor = rows[10].DrainCursor
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.SaveDrainPosition(ctx, first, p) }); !errors.Is(err, store.ErrDrainLease) {
			t.Fatal("late save", err)
		}
		restarted, err := store.OpenExisting(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		if err := restarted.View(ctx, func(tx *store.Tx) error {
			saved, ok, err := tx.DrainPosition(ctx, p.Drain, p.Source, 1)
			if err != nil || !ok || saved.Seq != 5 {
				t.Errorf("restart: %v %v", saved, err)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if left := page(t, restarted, store.DrainPosition{Source: p.Source}); len(left) != 19 || left[0].Seq != 6 {
			t.Fatal(left)
		}
	})
}

func TestDrainUpgradeFrom88(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		loc := storetest.New(t, b)
		old, err := store.OpenAt(ctx, loc, 88)
		if err != nil {
			t.Fatal(err)
		}
		if err := old.Update(ctx, func(tx *store.Tx) error {
			if err := store.ExecForTest(ctx, tx, "INSERT INTO audit_events (id,at,actor,action,subject) VALUES ('evt_old',1,'dockwell','auth.sign_in','old')"); err != nil {
				return err
			}
			plan := "X'7b7d'"
			if b == store.Postgres {
				plan = "decode('7b7d','hex')"
			}
			return store.ExecForTest(ctx, tx, "INSERT INTO changes (id,summary,actor,state,fingerprint,plan,created_at) VALUES ('chg_old','old','dockwell','applied','f',"+plan+",1)")
		}); err != nil {
			t.Fatal(err)
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.View(ctx, func(tx *store.Tx) error {
			e, err := tx.GetEvent(ctx, "evt_old")
			if err != nil {
				return err
			}
			if e.Subject != "old" {
				return fmt.Errorf("audit: %v", e)
			}
			c, err := tx.GetChange(ctx, "chg_old")
			if err != nil {
				return err
			}
			if c.Summary != "old" {
				return fmt.Errorf("change: %v", c)
			}
			work, err := tx.DrainWork(ctx)
			if work {
				t.Error("backfilled history")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDrainActivationAndResume(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		subscribe(t, db, "existing", drain.SourceActivity, drain.SourceAudit)
		write := func(id string) {
			t.Helper()
			if err := db.Update(ctx, func(tx *store.Tx) error {
				return tx.RecordEvent(ctx, store.Event{ID: id, At: time.Now(), Action: "auth.sign_in"})
			}); err != nil {
				t.Fatal(err)
			}
		}
		write("evt_old")
		subscribe(t, db, "next", drain.SourceAudit)
		write("evt_first")
		edit := func(rev int, paused bool) {
			t.Helper()
			revise(t, db, func(tx *store.RevisionTx) error {
				c := exportChange(fmt.Sprintf("chg_edit_%d", rev))
				c.Actor = "dockwell"
				if err := tx.CreateChange(ctx, c); err != nil {
					return err
				}
				raw, err := proto.Marshal(&r.DrainSpec{Connection: "logs", Sources: []string{drain.SourceAudit}, Install: true, Pace: 1 << 20, Paused: paused})
				if err != nil {
					return err
				}
				_, err = tx.AddRevision(ctx, store.NewRevision{Kind: "drain", Scope: "org_1", Name: "next", Spec: raw, Change: c.ID, At: time.Now(), Number: rev})
				return err
			})
		}
		position := func(rev, tail, run int64) store.DrainPosition {
			t.Helper()
			var p store.DrainPosition
			if err := db.View(ctx, func(tx *store.Tx) error {
				var err error
				p, _, err = tx.DrainPosition(ctx, "drn_next", drain.SourceAudit, rev)
				return err
			}); err != nil || p.Seq != tail || p.Run != run {
				t.Fatalf("revision %d: %v %v", rev, p, err)
			}
			return p
		}
		start := position(1, 2, 1)
		if got := page(t, db, start); len(got) != 1 || got[0].Subject != "evt_first" {
			t.Fatal(got)
		}
		edit(2, false)
		position(2, 2, 1)
		edit(3, true)
		write("evt_paused")
		edit(4, false)
		resumed := position(4, 6, 4)
		write("evt_resumed")
		if got := page(t, db, resumed); len(got) != 1 || got[0].Subject != "evt_resumed" {
			t.Fatal(got)
		}
	})
}

func TestDrainHoldsAcrossConnectionEdit(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		subscribe(t, db, "keep", drain.SourceAudit)
		write := func(id string) {
			t.Helper()
			if err := db.Update(ctx, func(tx *store.Tx) error {
				return tx.RecordEvent(ctx, store.Event{ID: id, At: time.Now(), Actor: "user:usr_a", Action: "auth.sign_in", Subject: "usr_a"})
			}); err != nil {
				t.Fatal(err)
			}
		}
		write("evt_sent")
		var lease store.DrainLease
		var prior store.DrainPosition
		sent := page(t, db, store.DrainPosition{Source: drain.SourceAudit})[0]
		if err := db.Update(ctx, func(tx *store.Tx) error {
			var err error
			lease, err = tx.ClaimDrainSender(ctx, "old", time.Now())
			if err != nil {
				return err
			}
			prior, _, err = tx.DrainPosition(ctx, "drn_keep", drain.SourceAudit, 1)
			if err != nil {
				return err
			}
			prior.DrainCursor = sent.DrainCursor
			prior.Blocked = true
			return tx.SaveDrainPosition(ctx, lease, prior)
		}); err != nil {
			t.Fatal(err)
		}
		write("evt_before")
		// The connection "logs" gets a new revision, as a key rotation makes.
		revise(t, db, func(tx *store.RevisionTx) error {
			c := exportChange("chg_rotate")
			c.Actor = "dockwell"
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			_, err := tx.AddRevision(ctx, store.NewRevision{Kind: "connection", Scope: "org_1", ID: "con_logs", Name: "logs", Spec: []byte("x"), Change: c.ID, At: time.Now()})
			return err
		})
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.SaveDrainPosition(ctx, lease, prior) }); !errors.Is(err, store.ErrDrainLease) {
			t.Fatalf("stale sender during hold: %v", err)
		}
		write("evt_while_held_1")
		write("evt_while_held_2")
		// The drain approved again (its next revision).
		spec, err := proto.Marshal(&r.DrainSpec{Connection: "logs", Sources: []string{drain.SourceAudit}, Install: true})
		if err != nil {
			t.Fatal(err)
		}
		revise(t, db, func(tx *store.RevisionTx) error {
			c := exportChange("chg_reapprove")
			c.Actor = "dockwell"
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			_, err := tx.AddRevision(ctx, store.NewRevision{Kind: "drain", Scope: "org_1", ID: "drn_keep", Name: "keep", Spec: spec, Change: c.ID, At: time.Now(), Number: 2})
			return err
		})
		write("evt_after")
		var p store.DrainPosition
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			p, _, err = tx.DrainPosition(ctx, "drn_keep", drain.SourceAudit, 2)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		rows := page(t, db, p)
		var subjects []string
		for _, r := range rows {
			subjects = append(subjects, r.Subject)
		}
		if p.Run != 1 || p.Blocked || p.DrainCursor != prior.DrainCursor || !slices.Equal(subjects, strings.Fields("evt_before evt_while_held_1 evt_while_held_2 evt_after")) {
			t.Fatalf("run=%d pending=%v", p.Run, subjects)
		}
	})
}

var exportWrite = regexp.MustCompile(`(?i)\b(INSERT(?:\s+OR\s+\w+)?\s+INTO|REPLACE\s+INTO|UPDATE)\s+(audit_events|changes|change_step_progress|ci_deploy_origins|ci_status_outbox)\b`)

// Fold concatenations before counting all statements in each SQL string.
// Keep unknown fragments separate so a dynamic column list doesn't hide a write.
func sqlFragment(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			literal, _ := strconv.Unquote(e.Value)
			return literal
		}
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			return sqlFragment(e.X) + sqlFragment(e.Y)
		}
	case *ast.ParenExpr:
		return sqlFragment(e.X)
	case *ast.Ident:
		if e.Obj != nil {
			switch decl := e.Obj.Decl.(type) {
			case *ast.ValueSpec:
				if len(decl.Values) == 1 && decl.End() < e.Pos() {
					return sqlFragment(decl.Values[0])
				}
			case *ast.AssignStmt:
				if len(decl.Rhs) == 1 && decl.End() < e.Pos() {
					return sqlFragment(decl.Rhs[0])
				}
			}
		}
	}
	return " "
}

func exportWrites(d ast.Decl) (writes int, hook bool) {
	// Count a reused statement again when a writer executes it twice.
	used := map[token.Pos]bool{}
	ast.Inspect(d, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.BinaryExpr:
			if e.Op == token.ADD {
				writes += len(exportWrite.FindAllString(sqlFragment(e), -1))
				return false
			}
		case *ast.BasicLit:
			writes += len(exportWrite.FindAllString(sqlFragment(e), -1))
		case *ast.CallExpr:
			if len(e.Args) > 1 {
				if q, ok := e.Args[1].(*ast.Ident); ok && q.Obj != nil {
					if used[q.Obj.Pos()] {
						writes += len(exportWrite.FindAllString(sqlFragment(q), -1))
					}
					used[q.Obj.Pos()] = true
				}
			}
		case *ast.SelectorExpr:
			switch e.Sel.Name {
			case "exportMutation", "markDrainProgress", "exportCIStatus":
				hook = true
			}
		}
		return true
	})
	return writes, hook
}

func TestExportWriterGuard(t *testing.T) {
	for _, test := range []struct {
		code string
		want int
	}{
		{`tx.exec(ctx,"UPDATE " + "changes SET state=?")`, 1},
		{`const table="changes";tx.exec(ctx,"UPDATE "+table+" SET state=?")`, 1},
		{`tx.exec(ctx,"UPDATE changes SET state=?; UPDATE changes SET state=?"); tx.exportMutation()`, 2},
		{`tx.exec(ctx,"UPDATE ci_status_outbox SET delivery_state=?")`, 1},
		{`table:="changes";tx.exec(ctx,"UPDATE "+table+" SET state=?")`, 1},
		{`q:="UPDATE changes SET state=?";tx.exec(ctx,q);tx.exportMutation();tx.exec(ctx,q)`, 2},
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "test.go", "package store; func write(){"+test.code+"}", 0)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := exportWrites(f.Decls[0]); n != test.want {
			t.Errorf("%s: got %d writes, want %d", test.code, n, test.want)
		}
	}
}

func TestDrainProgressVolume(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		subscribe(t, db, "timeline", drain.SourceActivity)
		c := exportChange("chg_big")
		c.CreatedAt = time.Unix(1700000000, 0)
		progress := revision.Progress{}
		for i := range 200 {
			name := fmt.Sprintf("app-%03d", i)
			item := store.ChangeItem{ResourceID: "svc_" + name, Kind: "service", Name: name, Scope: "env_a"}
			c.Items = append(c.Items, item)
			progress.Steps = append(progress.Steps, revision.StepProgress{Server: "srv_a", ResourceID: item.ResourceID, State: revision.StepQueued})
		}
		encode := func() []byte {
			raw, err := json.Marshal(progress)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		revise(t, db, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, c.ID, c.Actor, "panel", encode(), c.CreatedAt); err != nil {
				return err
			}
			for i := range progress.Steps {
				progress.Steps[i].State = revision.StepDone
				if err := tx.SetChangeProgress(ctx, c.ID, encode()); err != nil {
					return err
				}
			}
			return tx.SetChangeState(ctx, c.ID, store.ChangeApplied, "", c.CreatedAt)
		})
		var head store.DrainCursor
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			head, err = tx.ReadDrainPage(ctx, store.DrainPosition{Source: drain.SourceActivity}, func(store.DrainExport) bool { return true })
			return err
		}); err != nil {
			t.Fatal(err)
		}
		t.Logf("200 items: %d entries, %d payload bytes", head.Ordinal, head.Bytes)
		if head.Ordinal != 3 {
			t.Error("progress multiplied the outbox between sender turns")
		}
	})
}

func TestDrainRenderingFailureDoesNotStrandChange(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		c := exportChange("chg_broken")
		revise(t, db, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			return tx.StartApplying(ctx, c.ID, c.Actor, "panel", []byte("not-json-sensitive"), time.Now())
		})
		subscribe(t, db, "timeline", drain.SourceActivity)
		revise(t, db, func(tx *store.RevisionTx) error {
			return tx.SetChangeState(ctx, c.ID, store.ChangeFailed, "", time.Now())
		})
		rows := page(t, db, store.DrainPosition{Source: drain.SourceActivity})
		if len(rows) != 1 || !rows[0].Cut || !strings.Contains(rows[0].Payload, "couldn't be rendered") || !strings.Contains(rows[0].Payload, c.ID) || strings.Contains(rows[0].Payload, "sensitive") {
			t.Fatal(rows)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.GetChange(ctx, c.ID)
			if got.State != store.ChangeFailed {
				t.Error(got.State)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDrainCIProjection(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		subscribe(t, db, "timeline", drain.SourceActivity)
		c := exportChange("chg_ci")
		now := time.Now()
		revise(t, db, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			repo := "https://github.com/acme/web"
			if err := tx.RecordCIDeploy(ctx, store.CIDeployOrigin{CIDeployKey: store.CIDeployKey{Service: "svc_a", Digest: "sha256:" + strings.Repeat("a", 64), Commit: strings.Repeat("b", 40)}, Provider: 1, Repository: repo, Ref: "refs/heads/main", Image: "ghcr.io/acme/web:1.0"}, c.ID); err != nil {
				return err
			}
			if _, err := tx.EnqueueCIStatusForChange(ctx, c.ID, store.CIStatusQueued, store.CIStatusEnqueueOpts{ServiceName: "web", EnvironmentName: "production", AllowedRepository: repo}, now); err != nil {
				return err
			}
			entries, err := tx.CIStatusAllForChange(ctx, c.ID)
			if err != nil {
				return err
			}
			return tx.CIStatusMarkDelivered(ctx, entries[0].ID, c.ID, entries[0].Transition, "700", repo+"/runs/700", "github_app:gha_1/7", now)
		})
		rows := page(t, db, store.DrainPosition{Source: drain.SourceActivity})
		if len(rows) != 4 {
			t.Fatalf("got %d entries for creation, origin, enqueue and delivery", len(rows))
		}
		var last *v.DeployStatus
		for i, row := range rows {
			var e v.Event
			if err := protojson.Unmarshal([]byte(row.Payload), &e); err != nil {
				t.Fatal(err)
			}
			ch := e.GetChange()
			if (ch.GetDeployOrigin() != nil) != (i > 0) || (ch.GetDeployStatus() != nil) != (i > 1) || i == 3 && proto.Equal(last, ch.GetDeployStatus()) {
				t.Fatalf("entry %d: %v", i, ch)
			}
			last = ch.GetDeployStatus()
		}
	})
}

func TestDrainProgressStartsAtActivation(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		subscribe(t, db, "first", drain.SourceActivity)
		c := exportChange("chg_busy")
		revise(t, db, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, c.ID, c.Actor, "panel", []byte(`{"steps":[{"state":1}]}`), time.Now()); err != nil {
				return err
			}
			return tx.SetStepProgress(ctx, c.ID, 0, []byte(`{"state":2,"message":"before activation"}`))
		})
		subscribe(t, db, "second", drain.SourceActivity)
		var p store.DrainPosition
		if err := db.View(ctx, func(tx *store.Tx) error {
			var err error
			p, _, err = tx.DrainPosition(ctx, "drn_second", drain.SourceActivity, 1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if rows := page(t, db, store.DrainPosition{Source: p.Source}); len(rows) != 3 || !strings.Contains(rows[2].Payload, "before activation") || p.Seq != rows[2].Seq {
			t.Fatal(p, rows)
		}
	})
}
