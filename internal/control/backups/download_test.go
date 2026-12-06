// SPDX-License-Identifier: AGPL-3.0-only

package backups

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/backup/s3/s3test"
	"github.com/dockwell/dockwell/internal/backup/seal"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

func TestStoredBackupDownloadsTheOriginalSealedBytes(t *testing.T) {
	const passphrase = "passphrase used before the destination was changed"
	plain := strings.Repeat("the original database dump\n", 8000)
	sealer, err := seal.New(passphrase, "env/data/bkp", 1000)
	if err != nil {
		t.Fatal(err)
	}
	var sealed bytes.Buffer
	if err := sealer.Write(&sealed, strings.NewReader(plain), int64(len(plain))); err != nil {
		t.Fatal(err)
	}
	remote := s3test.New(t)
	remote.Set("/bucket/path/copy", sealed.Bytes())
	body, closeStore, err := openStoredBackup(t.Context(), "path/copy", map[string]string{
		"endpoint": remote.URL(), "bucket": "bucket", "region": "us-east-1", "passphrase": "new passphrase",
	}, remote.Client(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	defer body.Close()
	var result bytes.Buffer
	var started bool
	if err := streamStoredBackup(t.Context(), body, int64(sealed.Len()), func() error {
		started = true
		return nil
	}, func(part []byte) error {
		if !started || len(part) > files.FrameBytes {
			t.Fatalf("invalid frame: started=%v, size=%d", started, len(part))
		}
		_, err := result.Write(part)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(result.Bytes(), sealed.Bytes()) {
		t.Fatal("the download altered the ciphertext stored at the destination")
	}
	var opened bytes.Buffer
	if _, err := seal.Open(&opened, bytes.NewReader(result.Bytes()), passphrase, ""); err != nil || opened.String() != plain {
		t.Fatalf("the downloaded copy doesn't open with the original passphrase: %v", err)
	}

	t.Run("unsealed object", func(t *testing.T) {
		body := strings.NewReader("an object that isn't a sealed backup")
		if err := streamStoredBackup(t.Context(), body, int64(body.Len()), func() error {
			t.Fatal("marked an unsealed copy ready for download")
			return nil
		}, func([]byte) error { return nil }); connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("expected the unsealed object to be refused: %v", err)
		}
	})
	t.Run("short object", func(t *testing.T) {
		r := io.LimitReader(bytes.NewReader(sealed.Bytes()), int64(sealed.Len()-1))
		var sent int
		if err := streamStoredBackup(t.Context(), r, int64(sealed.Len()), func() error { return nil }, func(p []byte) error {
			sent += len(p)
			return nil
		}); connect.CodeOf(err) != connect.CodeDataLoss || sent == 0 || sent >= sealed.Len() {
			t.Fatalf("the short copy wasn't cut off partway: sent %d bytes, returned %v", sent, err)
		}
	})
}

func TestDownloadNamesFollowTheSharedBackupName(t *testing.T) {
	start := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	b := store.Backup{Volume: "data", Method: resource.BackupDump, Database: "PostgreSQL", StartedAt: start}
	if got := downloadName(b, "shop-data", false); got != "shop-data_data_2026-12-06_pg-dump.sql.gz" {
		t.Errorf("open download name = %s", got)
	}
	if got := downloadName(b, "shop-data", true); got != "shop-data_data_2026-12-06_pg-dump.sql.gz.sealed" {
		t.Errorf("sealed download name = %s", got)
	}
	b.Database = "MongoDB"
	if got := downloadName(b, "memos / production", false); got != "memos-production_data_2026-12-06_mongodb-dump.archive.gz" {
		t.Errorf("MongoDB archive name = %s", got)
	}
}
