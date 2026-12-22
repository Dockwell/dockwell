// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// populate0095 writes receipts as 0095 had them, with its columns alone: two
// server rows sharing Hetzner ID 7, a server row with no ID yet, and an entry
// that shares ID 7 with the servers.
func populate0095(t *testing.T, location string) {
	t.Helper()
	for _, r := range []struct {
		id, kind, name string
		provider       int64
	}{
		{"csv_a", "cloud.server", "edge-1", 7},
		{"csv_b", "cloud.server", "edge-1-again", 7},
		{"csv_c", "cloud.server", "edge-2", 0},
		{"fen_a", "fleet.entry", "app.example.com", 7},
	} {
		storetest.Exec(t, location, fmt.Sprintf(`INSERT INTO cloud_assets (resource_id, change_id, marker, kind, name, location, provider_id, state)
			VALUES ('%s', 'chg_1', 'dw-%s', '%s', '%s', 'fsn1', %d, 'ready')`, r.id, r.id, r.kind, r.name, r.provider))
	}
}

// check0096 reads the receipts after 0096: every Hetzner server with an ID
// keeps it for display, one of two sharing it holds the claim, and the claim
// can't be held twice at one provider.
func check0096(t *testing.T, db *store.DB) {
	t.Helper()
	ctx := t.Context()
	want := map[string][2]string{"csv_a": {"7", "7"}, "csv_b": {"7", ""}, "csv_c": {"", ""}, "fen_a": {"", ""}}
	if err := db.View(ctx, func(tx *store.Tx) error {
		for resourceID, keys := range want {
			a, err := tx.CloudAsset(ctx, resourceID)
			if err != nil {
				return err
			}
			if a.Provider != "hetzner" || a.ProviderKey != keys[0] || a.ProviderClaim != keys[1] || !a.AttemptedAt.IsZero() {
				t.Errorf("%s after 0096 = provider %q, key %q, claim %q, attempted %v", resourceID, a.Provider, a.ProviderKey, a.ProviderClaim, a.AttemptedAt)
			}
			if a.ProviderID != 7 && resourceID != "csv_c" {
				t.Errorf("%s lost its Hetzner ID: %d", resourceID, a.ProviderID)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	other := store.CloudAsset{
		ResourceID: "csv_do", ChangeID: "chg_2", Marker: "dw-do", Kind: "cloud.server", Name: "web-4", Location: "fra1",
		Provider: "digitalocean", ProviderKey: "7", ProviderClaim: "7", State: "ready",
	}
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudAsset(ctx, other) }); err != nil {
		t.Fatalf("another provider's server 7: %v", err)
	}
	twin := store.CloudAsset{
		ResourceID: "csv_d", ChangeID: "chg_3", Marker: "dw-d", Kind: "cloud.server", Name: "edge-3", Location: "fsn1",
		ProviderID: 7, ProviderKey: "7", ProviderClaim: "7", State: "ready",
	}
	err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudAsset(ctx, twin) })
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("a second claim to Hetzner server 7 = %v", err)
	}
}

// A store at 0095 with receipts upgrades to 0096 on both databases. On Postgres
// this is also how an install recovered from a pg_dump taken before 0096 starts.
func TestUpgradeFrom95KeepsCloudIDsAndClaimsEachOnce(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		location := storetest.New(t, backend)
		old, err := store.OpenAt(ctx, location, 95)
		if err != nil {
			t.Fatal(err)
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		populate0095(t, location)
		db, err := store.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		check0096(t, db)
	})
}

// A control-plane bundle taken before 0096, from either database, restores
// into SQLite (ADR 0073), and the restored store starts at 0096 with its
// receipts.
func TestABundleFromBefore96RestoresItsCloudReceipts(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		location := storetest.New(t, backend)
		old, err := store.OpenAt(ctx, location, 95)
		if err != nil {
			t.Fatal(err)
		}
		populate0095(t, location)
		if err := old.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutSetting(ctx, "install.id", []byte(id.New("ins"))); err != nil {
				return err
			}
			return tx.InitControlBackup(ctx, id.New("gen"), id.New("rec"), []byte("sealed"))
		}); err != nil {
			t.Fatal(err)
		}
		snapshot := filepath.Join(t.TempDir(), "state.db")
		if _, err := old.SnapshotControl(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		restored, err := store.Open(ctx, snapshot)
		if err != nil {
			t.Fatalf("opening the restored bundle: %v", err)
		}
		defer restored.Close()
		check0096(t, restored)
	})
}

func TestUpgradeFrom96EntryClaims(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		location := storetest.New(t, b)
		old, err := store.OpenAt(ctx, location, 96)
		if err != nil {
			t.Fatal(err)
		}
		populate0095(t, location)
		if err := old.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutCloudAsset(ctx, store.CloudAsset{Kind: "fleet.entry", ResourceID: "fen_b", ProviderID: 8}); err != nil {
				return err
			}
			if err := tx.PutSetting(ctx, "install.id", []byte(id.New("ins"))); err != nil {
				return err
			}
			return tx.InitControlBackup(ctx, id.New("gen"), id.New("rec"), []byte("sealed"))
		}); err != nil {
			t.Fatal(err)
		}
		snapshot := filepath.Join(t.TempDir(), "state.db")
		if _, err := old.SnapshotControl(ctx, snapshot); err != nil {
			t.Fatal(err)
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		locations := map[string]string{"upgraded": location, "bundle": snapshot}
		if b == store.Postgres {
			dest := storetest.New(t, b)
			t.Run("restore pg_dump", func(t *testing.T) {
				restoreEntryDump(t, location, dest)
				locations["pg_dump"] = dest
			})
		}
		for name, loc := range locations {
			t.Run(name, func(t *testing.T) {
				db, err := store.Open(ctx, loc)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				a := store.CloudAsset{Kind: "fleet.entry", Provider: "digitalocean", ProviderKey: "203.0.113.10", ProviderClaim: "203.0.113.10", Account: "team-1", ResourceID: "fen_ip", State: "ready"}
				if err := db.Update(ctx, func(tx *store.Tx) error {
					entries, err := tx.CloudAssets(ctx, a.Kind)
					if err != nil {
						return err
					}
					if len(entries) != 2 || entries[0].ProviderClaim != "" || entries[1].ProviderClaim != "" {
						t.Fatalf("existing entries: %+v", entries)
					}
					return tx.PutCloudAsset(ctx, a)
				}); err != nil {
					t.Fatal(err)
				}
				a.ResourceID = "fen_twin"
				if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudAsset(ctx, a) }); !errors.Is(err, store.ErrConflict) {
					t.Fatalf("second claim: %v", err)
				}
				a.Account = "team-2"
				if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudAsset(ctx, a) }); err != nil {
					t.Fatalf("independent account: %v", err)
				}
			})
		}
	})
}

// Use two throwaway schemas on the test server. Restore the old dump before
// opening either schema with the current migration set.
func restoreEntryDump(t *testing.T, source, dest string) {
	t.Helper()
	for _, name := range []string{"pg_dump", "psql"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s unavailable", name)
		}
	}
	parse := func(loc string) (string, string) {
		u, err := url.Parse(loc)
		if err != nil {
			t.Fatal("invalid test database URL")
		}
		q := u.Query()
		schema := q.Get("search_path")
		if !strings.HasPrefix(schema, "dwtest_") {
			t.Fatal("expected an isolated test schema")
		}
		q.Del("search_path")
		u.RawQuery = q.Encode()
		return u.String(), schema
	}
	db, from := parse(source)
	_, to := parse(dest)
	if from == to {
		t.Fatal("expected two test schemas")
	}
	dump, err := exec.CommandContext(t.Context(), "pg_dump", "--no-owner", "--no-acl", "--schema", from, "--dbname", db).Output()
	if err != nil {
		// As in restoreTemplateTestPostgres, an older pg_dump cannot
		// dump a newer server. Keep the upgrade and bundle tests running.
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && bytes.Contains(exit.Stderr, []byte("server version mismatch")) {
			// In CI a skip hides that nothing proves the restore (#1310).
			if os.Getenv("CI") == "true" {
				t.Fatalf("pg_dump is older than the PostgreSQL test server, so CI would skip the restore: %s. Put the service's own client on PATH with scripts/ci-pg-client.sh.", bytes.TrimSpace(exit.Stderr))
			}
			t.Skipf("pg_dump is older than the PostgreSQL test server: %s", bytes.TrimSpace(exit.Stderr))
		}
		t.Fatalf("dumping the 0096 schema: %v", err)
	}
	// storetest already created the destination schema and owns its cleanup.
	dump = bytes.ReplaceAll(dump, []byte("CREATE SCHEMA "+from+";"), nil)
	load := exec.CommandContext(t.Context(), "psql", "-X", "--set=ON_ERROR_STOP=1", "--dbname", db)
	load.Stdin = bytes.NewReader(bytes.ReplaceAll(dump, []byte(from), []byte(to)))
	if err := load.Run(); err != nil {
		t.Fatalf("restoring the 0096 schema: %v", err)
	}
}
