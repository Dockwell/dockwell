// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"testing"
	"time"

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
				{ExitCode: 48, Attempt: 2},
			},
		}},
	}

	// Write progress twice (as happens across step completion, finishWith, and
	// resumed work) and assert each (change, step, server, attempt) records once.
	for i := range 2 {
		at := now.Add(time.Duration(i) * time.Second)
		if err := db.Revise(t.Context(), func(tx *store.RevisionTx) error {
			return writeProgress(t.Context(), tx, changeID, p, at)
		}); err != nil {
			t.Fatalf("writeProgress #%d: %v", i+1, err)
		}
	}

	var rows []store.Event
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		rows, err = tx.ListEvents(t.Context(), 50)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var retries []store.Event
	for _, row := range rows {
		if row.Action == ActionFirstStartRetried {
			retries = append(retries, row)
		}
	}
	if len(retries) != 2 {
		t.Fatalf("recorded %d %s events across duplicate writes, want 2: %+v", len(retries), ActionFirstStartRetried, retries)
	}
	for _, row := range retries {
		parsed, ok := ReadFirstStartRetry(row.Detail)
		if !ok {
			t.Fatalf("event detail %q failed ReadFirstStartRetry", row.Detail)
		}
		if parsed.ChangeID != changeID || parsed.Step != 0 || parsed.ExitCode != 48 || (parsed.Attempt != 1 && parsed.Attempt != 2) {
			t.Errorf("unexpected parsed retry event: %+v", parsed)
		}
		if row.Subject != "svc_db" || row.Target != "srv_1" {
			t.Errorf("event subject/target = %q/%q, want svc_db/srv_1", row.Subject, row.Target)
		}
	}
}
