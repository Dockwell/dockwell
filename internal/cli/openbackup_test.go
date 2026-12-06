// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockwell/dockwell/internal/backup/seal"
)

func TestOpenBackupWithPassphraseFileAndOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	output := filepath.Join(dir, "orders_2026-12-06_pg-dump.sql.gz")
	input := output + ".sealed"
	passphraseFile := filepath.Join(dir, "passphrase.txt")
	const passphrase = "a fixture backup passphrase"

	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	if _, err := gz.Write([]byte("SELECT 1;\n")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(passphrase, "fixture", 1)
	if err != nil {
		t.Fatal(err)
	}
	var sealed bytes.Buffer
	if err := sealer.Write(&sealed, bytes.NewReader(archive.Bytes()), int64(archive.Len())); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, sealed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(passphraseFile, []byte(passphrase+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := run(t, nil, "open-backup", input, "--passphrase-file", passphraseFile, "--output", output)
	if result.code != exitOK || result.out != "" {
		t.Fatalf("open-backup exited %d, stdout %q, stderr %q", result.code, result.out, result.err)
	}
	opened, err := os.ReadFile(output)
	if err != nil || !bytes.Equal(opened, archive.Bytes()) {
		t.Fatalf("output has %d bytes, want %d: %v", len(opened), archive.Len(), err)
	}
}
