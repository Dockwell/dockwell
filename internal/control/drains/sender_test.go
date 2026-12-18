// SPDX-License-Identifier: AGPL-3.0-only

package drains

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/audit"
	"github.com/dockwell/dockwell/internal/control/events"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/connection"
	export "github.com/dockwell/dockwell/internal/resource/drain"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func controlFixture(t *testing.T, b store.Backend, sink *httptest.Server, sources ...string) (*Service, revision.LogDrain, store.DrainLease, string) {
	t.Helper()
	ctx := t.Context()
	db, loc := storetest.Open(t, b)
	c := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_HTTPS_JSON, Reach: r.ConnectionReach_CONNECTION_REACH_EVERY, HttpsJson: &r.ConnectionHttpsJson{Url: sink.URL}}
	d := &r.DrainSpec{Sources: sources, Connection: "receiver", ConnectionRevision: 1, Install: true, Pace: 1 << 20, MinLevel: "info"}
	var lease store.DrainLease
	err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateOrganization(ctx, store.Organization{ID: "org_a", Name: "test", CreatedAt: time.Now()}); err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_1", Actor: "dockwell", Summary: "install", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: time.Now()}); err != nil {
			return err
		}
		for i, spec := range []proto.Message{c, d} {
			raw, err := proto.Marshal(spec)
			if err != nil {
				return err
			}
			_, err = tx.AddRevision(ctx, store.NewRevision{ID: []string{"conn_a", "drn_a"}[i], Name: []string{"receiver", "history"}[i], Kind: []string{"connection", "drain"}[i], Scope: "org_a", Change: "chg_1", At: time.Now(), Spec: raw, Position: i})
			if err != nil {
				return err
			}
		}
		var err error
		lease, err = tx.ClaimDrainSender(ctx, "first", time.Now())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	s := testSender(db, sink)
	rows, err := s.engine.LogDrains(ctx)
	if err != nil || len(rows) != 1 || !active(rows[0]) || len(servers(rows[0].Spec)) != 0 {
		t.Fatalf("placement: %+v %v", rows, err)
	}
	return s, rows[0], lease, loc
}

func testSender(db *store.DB, sink *httptest.Server) *Service {
	engine := revision.New(db, resource.NewRegistry(export.Type{}, connection.Type{}), nil, nil, nil)
	s := New(db, engine, nil)
	// Only the transport changes. Exercise the production encoding, receipts,
	// retries, health, lease, positions and sender against a local TLS sink.
	s.clientFor = func(*r.ConnectionSpec, netguard.DialFunc) *http.Client { return sink.Client() }
	return s
}

func TestDrainRewriteAndInFlightTakeover(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		var mu sync.Mutex
		var got []string
		var db *store.DB
		var second store.DrainLease
		sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			dec := json.NewDecoder(req.Body)
			for {
				var line struct {
					Body       string
					Attributes map[string]string
				}
				err := dec.Decode(&line)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Error(err)
					return
				}
				var e v.AuditEvent
				if err := protojson.Unmarshal([]byte(line.Body), &e); err != nil {
					t.Error(err)
					return
				}
				got = append(got, line.Attributes["log.record.uid"]+":"+e.GetDetail())
			}
			if second.Epoch == 0 {
				err := db.Update(ctx, func(tx *store.Tx) error {
					p, saved, err := tx.DrainPosition(ctx, "drn_a", drain.SourceAudit, 1)
					if err != nil {
						return err
					}
					if !saved || p.Seq != 0 {
						return fmt.Errorf("first position not durable: %v", p)
					}
					second, err = tx.ClaimDrainSender(ctx, "second", time.Now().Add(time.Minute))
					return err
				})
				if err != nil {
					t.Error(err)
				}
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer sink.Close()
		s, row, l, loc := controlFixture(t, b, sink, drain.SourceAudit)
		mu.Lock()
		db = s.db
		mu.Unlock()
		if err := db.Update(ctx, func(tx *store.Tx) error {
			e := store.Event{ID: "evt_a", Action: "auth.sign_in", At: time.Now(), Detail: "before"}
			if err := tx.RecordEvent(ctx, e); err != nil {
				return err
			}
			e.Detail = "after"
			return tx.UpdateEvent(ctx, e)
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.sendPage(ctx, l, row, drain.SourceAudit, &schedule{}); !errors.Is(err, store.ErrDrainLease) {
			t.Fatal(err)
		}
		restarted, err := store.OpenExisting(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		next := testSender(restarted, sink)
		mu.Lock()
		lease := second
		mu.Unlock()
		for range 2 {
			if err := next.sendPage(ctx, lease, row, drain.SourceAudit, &schedule{}); err != nil {
				t.Fatal(err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(got) != 4 || !slices.Equal(got[:2], got[2:]) {
			t.Fatal(got)
		}
		before, ok := strings.CutSuffix(got[0], ":before")
		after, also := strings.CutSuffix(got[1], ":after")
		if !ok || !also || before == after || before == "" || after == "" {
			t.Fatal(got)
		}
		if next.memory.Used() != 0 || s.memory.Used() != 0 {
			t.Fatal("idle sender retained its batch")
		}
	})
}

func TestDrainPruningGapAndRecovery(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
		defer sink.Close()
		s, row, l, _ := controlFixture(t, b, sink, drain.SourceActivity, drain.SourceAudit)
		if err := s.db.Update(ctx, func(tx *store.Tx) error {
			for i, action := range []string{"auth.sign_in", "auth.refused", "auth.sign_in"} {
				if err := tx.RecordEvent(ctx, store.Event{ID: fmt.Sprintf("evt_%d", i), At: time.Now(), Action: action}); err != nil {
					return err
				}
			}
			return tx.PruneDrainExports(ctx, l, time.Now().Add(29*24*time.Hour))
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.sendPage(ctx, l, row, drain.SourceAudit, &schedule{}); err != nil {
			t.Fatal(err)
		}
		if err := s.db.Update(ctx, func(tx *store.Tx) error { return tx.PruneDrainExports(ctx, l, time.Now().Add(30*24*time.Hour)) }); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := s.sendPage(ctx, l, row, drain.SourceActivity, &schedule{}); err != nil {
				t.Fatal(err)
			}
			st := s.info(t.Context(), row).GetServers()
			if len(st) != 2 || st[0].GetCode() != "pruned" || st[0].GetSources()[0].GetGaps() != 2 || st[1].GetSources()[0].GetSent() != 3 {
				t.Fatal(st)
			}
		}
		failures, err := s.Failures(ctx)
		if err != nil || len(failures) != 0 {
			t.Fatal(failures, err)
		}
		if err := s.db.View(ctx, func(tx *store.Tx) error {
			events, err := tx.EventsOfAction(ctx, "drain.losing")
			if len(events) != 1 {
				t.Errorf("loss event: %v", events)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDrainActivityOnlyHasNoServer(t *testing.T) {
	sink := httptest.NewTLSServer(http.NotFoundHandler())
	defer sink.Close()
	s, row, _, _ := controlFixture(t, store.SQLite, sink, drain.SourceActivity)
	if len(servers(row.Spec)) != 0 || drain.Known(row.Spec.GetSources()) {
		t.Fatal("agent received Activity")
	}
	if keys, err := s.KeyServers(t.Context(), "receiver", 1); err != nil || len(keys) != 0 {
		t.Fatal(keys, err)
	}
}

func TestDrainBoundedPageAndKeyStop(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		var requests atomic.Int32
		sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) <= 2 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer sink.Close()
		s, row, lease, _ := controlFixture(t, b, sink, drain.SourceAudit, drain.SourceActivity)
		if err := s.db.Update(ctx, func(tx *store.Tx) error {
			for i := range store.DrainPageSize + 5 {
				e := store.Event{ID: fmt.Sprintf("evt_%d", i), At: time.Now(), Action: "auth.sign_in"}
				if i == 0 {
					e.Detail = strings.Repeat("x", drain.MaxPayload+1)
				}
				if err := tx.RecordEvent(ctx, e); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		send := func(source string) {
			t.Helper()
			if err := s.sendPage(ctx, lease, row, source, &schedule{}); err != nil {
				t.Fatal(err)
			}
			if s.memory.Used() != 0 {
				t.Fatal("retained a reservation between turns")
			}
		}
		for attempt := int32(1); attempt <= 2; attempt++ {
			send(drain.SourceAudit)
			send(drain.SourceActivity)
			send(drain.SourceAudit)
			if requests.Load() != attempt || s.info(t.Context(), row).GetServers()[0].GetCode() != "key" {
				t.Fatal("refused key did not stop both sources")
			}
			if err := s.db.Update(ctx, func(tx *store.Tx) error { return tx.DrainChecked(ctx, row.ID, row.Revision) }); err != nil {
				t.Fatal(err)
			}
		}
		send(drain.SourceAudit)
		st := s.info(t.Context(), row).GetServers()[0]
		counts := st.GetSources()[0]
		if counts.GetSent() != store.DrainPageSize || counts.GetCut() != 1 || st.GetBehindBytes() == 0 {
			t.Fatal("expected one bounded page, one oversized record skipped and a backlog", st)
		}
		send(drain.SourceAudit)
		st = s.info(t.Context(), row).GetServers()[0]
		// The initial failure and eventual recovery each produce an audit record.
		if st.GetSources()[0].GetSent() != store.DrainPageSize+6 || st.GetBehindBytes() != 0 {
			t.Fatal("did not catch up", st)
		}
	})
}

func TestDrainRetentionWhilePruningCatchesUp(t *testing.T) {
	ctx := t.Context()
	sink := httptest.NewTLSServer(http.NotFoundHandler())
	defer sink.Close()
	s, row, _, _ := controlFixture(t, store.SQLite, sink, drain.SourceAudit)
	var p store.DrainPosition
	if err := s.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.RecordEvent(ctx, store.Event{ID: "evt_old", At: time.Now(), Action: "auth.sign_in"}); err != nil {
			return err
		}
		var err error
		p, _, err = tx.DrainPosition(ctx, row.ID, drain.SourceAudit, row.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	batch := drain.NewBatch(&s.memory, false)
	defer batch.Close()
	batch.ResetFor(row.Connection, false)
	d := delivery{db: s.db, row: row, start: time.Now().Add(store.DrainRetention), pos: &p, previous: proto.CloneOf(p.Status), batch: batch}
	if err := d.fill(ctx); err != nil {
		t.Fatal(err)
	}
	if batch.Len() != 0 || p.Seq != 1 || p.Status.GetSources()[0].GetGaps() != 1 {
		t.Fatalf("read past retention: %d %v", batch.Len(), p)
	}
}

func TestDrainUIDAcrossRestore(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		now := time.Now()
		uids := make(chan string, 4)
		sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			dec := json.NewDecoder(req.Body)
			for dec.More() {
				var line struct{ Attributes map[string]string }
				if err := dec.Decode(&line); err != nil {
					t.Error(err)
					return
				}
				uids <- line.Attributes["log.record.uid"]
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer sink.Close()
		s, row, lease, _ := controlFixture(t, b, sink, drain.SourceAudit)
		db := s.db
		// Snapshot, seal a bundle, and extract it into a fresh directory.
		phrase := controlbackup.GeneratePhrase()
		rec := controlbackup.NewRecovery(phrase, now)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutSetting(ctx, "install.id", []byte(id.New("ins"))); err != nil {
				return err
			}
			if err := tx.RecordEvent(ctx, store.Event{ID: "evt_pending", At: now, Action: "drain.failing", Subject: row.ID, OwnerOnly: true}); err != nil {
				return err
			}
			return tx.InitControlBackup(ctx, id.New("gen"), rec.ID, []byte("sealed"))
		}); err != nil {
			t.Fatal(err)
		}
		snapPath := filepath.Join(t.TempDir(), "snap.db")
		snap, err := db.SnapshotControl(ctx, snapPath)
		if err != nil {
			t.Fatal(err)
		}
		snapBytes, err := os.ReadFile(snapPath)
		if err != nil {
			t.Fatal(err)
		}
		installKey := bytes.Repeat([]byte{0x42}, 32)
		var bundle bytes.Buffer
		header := controlbackup.Header{
			Install:      snap.Install,
			Bundle:       id.New("cbk"),
			Generation:   snap.Backup.Generation,
			GenerationID: snap.Backup.GenerationID,
			Schema:       snap.Schema,
			Version:      "v1.0.0",
			Taken:        now,
		}
		if err := controlbackup.SealBundle(&bundle, bytes.NewReader(snapBytes), int64(len(snapBytes)), installKey, header, rec); err != nil {
			t.Fatal(err)
		}

		restoredDir := filepath.Join(t.TempDir(), "restored")
		if _, err := controlbackup.Extract(ctx, bytes.NewReader(bundle.Bytes()), phrase, restoredDir); err != nil {
			t.Fatal(err)
		}
		restoredDB, err := store.Open(ctx, filepath.Join(restoredDir, "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = restoredDB.Close() })

		if err := restoredDB.View(ctx, func(tx *store.Tx) error {
			shown, err := tx.AuditEvents(ctx, store.AuditFilter{}, store.TimelineCursor{}, 10)
			if len(shown) != 0 {
				t.Error("private drain event became public after restore")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for i, sender := range []*Service{s, testSender(restoredDB, sink)} {
			if err := sender.db.Update(ctx, func(tx *store.Tx) error {
				return tx.RecordEvent(ctx, store.Event{ID: fmt.Sprintf("evt_%d", i), At: now, Action: "auth.sign_in"})
			}); err != nil {
				t.Fatal(err)
			}
			if err := sender.sendPage(ctx, lease, row, drain.SourceAudit, &schedule{}); err != nil {
				t.Fatal(err)
			}
		}
		close(uids)
		original, a, replay, bID := <-uids, <-uids, <-uids, <-uids
		if original == "" || original != replay || a == "" || bID == "" || a == bID {
			t.Fatalf("uids before and after restore: [%q %q], [%q %q]", original, a, replay, bID)
		}
	})
}

func TestDrainIdleLease(t *testing.T) {
	ctx := t.Context()
	sink := httptest.NewTLSServer(http.NotFoundHandler())
	defer sink.Close()
	s, _, lease, loc := controlFixture(t, store.SQLite, sink, drain.SourceActivity)
	raw, err := sql.Open("sqlite", loc)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	expiry := func() int64 {
		var expires int64
		if err := raw.QueryRowContext(ctx, "SELECT expires FROM drain_sender").Scan(&expires); err != nil {
			t.Fatal(err)
		}
		return expires
	}
	worker := senderLease{holder: lease.Holder}
	turns := map[string]*schedule{}
	round := func() {
		if _, err := s.round(ctx, &worker, turns); err != nil {
			t.Fatal(err)
		}
	}
	round()
	first := expiry()
	time.Sleep(5 * time.Millisecond)
	round()
	if second := expiry(); second != first {
		t.Fatalf("renewed on idle round: %d then %d", first, second)
	}
	worker.renewed = time.Now().Add(-15 * time.Second)
	round()
	if expiry() <= first {
		t.Fatal("lease was not renewed after 15 seconds")
	}
}

func TestDrainLossEpisode(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		sink := httptest.NewTLSServer(http.NotFoundHandler())
		defer sink.Close()
		s, row, l, _ := controlFixture(t, b, sink, drain.SourceActivity)
		for _, step := range []struct {
			lost   uint64
			behind int64
			want   int
		}{{2, 100, 1}, {4, 50, 1}, {4, 0, 1}, {5, 0, 2}} {
			var p store.DrainPosition
			if err := s.db.View(ctx, func(tx *store.Tx) error {
				var err error
				p, _, err = tx.DrainPosition(ctx, row.ID, drain.SourceActivity, row.Revision)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			d := delivery{db: s.db, row: row, lease: l, pos: &p, previous: proto.CloneOf(p.Status), before: p.DrainCursor}
			p.Status.Sources[0].Gaps = step.lost
			p.Status.BehindBytes = step.behind
			p.Status.LastAccepted = time.Now().Unix()
			if err := d.save(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.db.View(ctx, func(tx *store.Tx) error {
				events, err := tx.EventsOfAction(ctx, "drain.losing")
				if len(events) != step.want {
					t.Errorf("lost %d: %d events, want %d", step.lost, len(events), step.want)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestDrainAuditHealthIsPrivate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		sink := httptest.NewTLSServer(http.NotFoundHandler())
		defer sink.Close()
		s, row, l, _ := controlFixture(t, b, sink, drain.SourceActivity, drain.SourceAudit)
		var p store.DrainPosition
		if err := s.db.View(ctx, func(tx *store.Tx) error {
			var err error
			p, _, err = tx.DrainPosition(ctx, row.ID, drain.SourceAudit, row.Revision)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		d := delivery{db: s.db, row: row, lease: l, pos: &p, previous: proto.CloneOf(p.Status)}
		for _, code := range []string{"unreachable", "sending", "pruned"} {
			p.Status.Code = code
			if code == "pruned" {
				p.Status.Sources[0].Gaps++
			}
			if err := d.save(ctx); err != nil {
				t.Fatal(err)
			}
			if code == "unreachable" {
				failures, err := s.Failures(ctx)
				if err != nil || len(failures) != 1 || failures["drn_a/"] != "" {
					t.Errorf("unrestricted failure: %v %v", failures, err)
				}
			}
		}
		h := events.New(s.engine, s.db, slog.Default(), 0)
		for role, want := range map[string]int{store.RoleOwner: 3, store.RoleAdmin: 0} {
			caller := place.WithCaller(ctx, place.Caller{UserID: "usr_a", Grants: []store.Grant{{ProjectID: store.Install, Role: role}}})
			list, err := h.ListEvents(caller, connect.NewRequest(&v.ListEventsRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			log, err := audit.New(s.db, s.engine, slog.Default()).ListAuditEvents(caller, connect.NewRequest(&v.ListAuditEventsRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			if n := len(log.Msg.GetEvents()); n != want {
				t.Errorf("%s saw %d private audit entries, want %d", role, n, want)
			}
			if n := len(list.Msg.GetEvents()); n != want {
				t.Errorf("%s saw %d drain events, want %d", role, n, want)
			}
		}
		if err := s.db.View(ctx, func(tx *store.Tx) error {
			_, err := tx.ReadDrainPage(ctx, store.DrainPosition{Source: drain.SourceActivity}, func(e store.DrainExport) bool { t.Error("Activity exported private event", e.Subject); return true })
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDrainLatestProgressPerTurn(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		var mu sync.Mutex
		var bodies []string
		sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			dec := json.NewDecoder(req.Body)
			for dec.More() {
				var line struct{ Body string }
				if err := dec.Decode(&line); err != nil {
					t.Error(err)
					return
				}
				bodies = append(bodies, line.Body)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer sink.Close()
		s, row, lease, _ := controlFixture(t, b, sink, drain.SourceActivity)
		c := store.Change{ID: "chg_live", Actor: "user:usr_a", Summary: "apply", State: store.ChangePlanned, Plan: []byte("{}"), CreatedAt: time.Now()}
		if err := s.db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, c); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, c.ID, c.Actor, "panel", []byte("{}"), time.Now()); err != nil {
				return err
			}
			for _, message := range []string{"earlier", "latest"} {
				if err := tx.SetChangeProgress(ctx, c.ID, []byte(fmt.Sprintf(`{"steps":[{"state":2,"message":%q}]}`, message))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		worker := senderLease{holder: lease.Holder}
		turn := func() {
			if _, err := s.round(ctx, &worker, map[string]*schedule{}); err != nil {
				t.Fatal(err)
			}
		}
		turn()
		turn()
		if err := s.db.Revise(ctx, func(tx *store.RevisionTx) error { return tx.SetChangeProgress(ctx, c.ID, []byte("broken")) }); err != nil {
			t.Fatal(err)
		}
		turn()
		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 4 || !strings.Contains(bodies[2], "latest") || !strings.Contains(bodies[3], "couldn't be rendered") {
			t.Fatalf("unexpected progress: %v", bodies)
		}
		counts := s.controlStatus(ctx, row)[0].GetSources()[0]
		if counts.GetCut() != 1 || counts.GetSent() != 4 {
			t.Fatal(counts)
		}
	})
}
