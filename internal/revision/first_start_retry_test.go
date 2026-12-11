// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestWriteProgressRecordsFirstStartRetriesIdempotently(t *testing.T) {
	t.Parallel()
	db, _ := storetest.Open(t, store.SQLite)

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	const changeID = "chg_retry_idempotent"
	if err := db.Revise(t.Context(), func(tx *store.RevisionTx) error {
		return tx.CreateChange(t.Context(), store.Change{
			ID:        changeID,
			CreatedAt: now,
			Actor:     SystemActor,
			Summary:   "Run MongoDB",
			State:     store.ChangeApplying,
			Plan:      []byte("{}"),
		})
	}); err != nil {
		t.Fatal(err)
	}

	p := &Progress{
		Steps: []StepProgress{{
			Server:     "srv_1",
			ResourceID: "svc_db",
			Action:     resource.ActionCreate,
			State:      StepDone,
			FirstStartRetries: []resource.FirstStartRetry{
				{ExitCode: 48, Attempt: 1},
			},
		}},
	}

	// Write progress twice (as happens across step completion, finishWith, and
	// resumed work) and assert (change, step, server, attempt) records once.
	for i := range 2 {
		at := now.Add(time.Duration(i) * time.Second)
		if err := db.Revise(t.Context(), func(tx *store.RevisionTx) error {
			return writeProgress(t.Context(), tx, changeID, p, at)
		}); err != nil {
			t.Fatalf("writeProgress #%d: %v", i+1, err)
		}
	}

	retries := firstStartRetryEvents(t, db)
	if len(retries) != 1 {
		t.Fatalf("recorded %d %s events across duplicate writes, want 1: %+v", len(retries), ActionFirstStartRetried, retries)
	}
	parsed, ok := ReadFirstStartRetry(retries[0].Detail)
	if !ok {
		t.Fatalf("event detail %q failed ReadFirstStartRetry", retries[0].Detail)
	}
	if parsed.ChangeID != changeID || parsed.Step != 0 || parsed.ExitCode != 48 || parsed.Attempt != 1 {
		t.Errorf("unexpected parsed retry event: %+v", parsed)
	}
	if retries[0].Subject != "svc_db" || retries[0].Target != "srv_1" {
		t.Errorf("event subject/target = %q/%q, want svc_db/srv_1", retries[0].Subject, retries[0].Target)
	}
}

// If the control plane stops after receiving a FirstStartRetry outcome and
// before the step finishes its post-retry health wait, the retry is already
// persisted in a revision transaction, and a resumed engine that finds the
// service already running finishes with the retry intact and no duplicate
// audit event (N7).
func TestFirstStartRetryPersistsAcrossControlRestartDuringHealthWait(t *testing.T) {
	t.Parallel()
	e, f, db := setup(t, store.SQLite, "srv_A")
	plain := f["srv_A"].agent
	retried := make(chan struct{}, 1)
	f["srv_A"].agent = hooked{Agent: plain, apply: func(ctx context.Context, step resource.Step, desired proto.Message) error {
		if step.Ref.Name != "db" {
			return nil
		}
		if err := plain.Apply(ctx, step, desired); err != nil {
			return err
		}
		resource.Report(ctx, resource.Outcome{
			FirstStartRetry: &resource.FirstStartRetry{ExitCode: 48, Attempt: 1},
		})
		retried <- struct{}{}
		<-ctx.Done() // simulate control process stopping during post-retry health wait
		return ctx.Err()
	}}

	_, env, err := tree(t, db).Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	edit := Edit{
		Ref:     resource.Ref{Kind: "service", Scope: env.ID, Name: "db"},
		Servers: []string{"srv_A"},
		Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image:   "mongo:8.0",
			Restart: resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED,
		}}},
	}
	p := propose(t, e, "Run MongoDB", edit)
	if err := e.Start(t.Context(), p.Change, By{Actor: "user:usr_mira", Via: ViaPanel}); err != nil {
		t.Fatal(err)
	}
	<-retried

	// Before the step ends or the engine stops, the retry must already be
	// persisted in both the change progress and the audit log.
	beforeStop := firstStartRetryEvents(t, db)
	if len(beforeStop) != 1 {
		t.Fatalf("retry audit events before control stop = %d, want 1", len(beforeStop))
	}

	grace, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := e.Stop(grace); err != nil {
		t.Fatalf("Stop = %v", err)
	}

	// Restart a fresh engine over the same database; the service is already
	// running on srv_A, so Resume completes without re-running the step or
	// emitting a second retry outcome.
	f["srv_A"].agent = plain
	next := newEngine(db, f)
	if err := next.Resume(t.Context()); err != nil {
		t.Fatalf("Resume = %v", err)
	}
	next.Wait()

	c := stored(t, db, p.Change)
	if c.State != store.ChangeApplied {
		t.Fatalf("change after Resume = %s (%s), want applied", c.State, c.Error)
	}
	prog, err := decodeProgress(c.Progress)
	if err != nil {
		t.Fatal(err)
	}
	var gotRetries []resource.FirstStartRetry
	for _, s := range prog.Steps {
		if s.Ref.Name == "db" {
			gotRetries = append(gotRetries, s.FirstStartRetries...)
		}
	}
	if len(gotRetries) != 1 || gotRetries[0].ExitCode != 48 || gotRetries[0].Attempt != 1 {
		t.Fatalf("persisted step first_start_retries after Resume = %+v, want [{ExitCode:48 Attempt:1}]", gotRetries)
	}
	afterResume := firstStartRetryEvents(t, db)
	if len(afterResume) != 1 {
		t.Fatalf("retry audit events after Resume = %d, want 1", len(afterResume))
	}
}

func firstStartRetryEvents(t *testing.T, db *store.DB) []store.Event {
	t.Helper()
	var rows []store.Event
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		rows, err = tx.ListEvents(t.Context(), 50)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var out []store.Event
	for i := range rows {
		if rows[i].Action == ActionFirstStartRetried {
			out = append(out, rows[i])
		}
	}
	return out
}
