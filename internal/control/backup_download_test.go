// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	agentfiles "github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/backups"
	"github.com/dockwell/dockwell/internal/store"
)

func TestBackupDownloadNeedsAOneUsePasskeyAndRecordsTheCopy(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	engine := f.addDockerServer(t)
	server := f.lastDocker
	server.stop()
	waitConnected(t, f, server.id.ServerID, false)
	server.disk = agentfiles.New(t.TempDir(), nil, nil)
	server.connect(t, f)
	c, bc := changeClient(b, b.origin), backupClient(b, b.origin)
	volume, dir := webWithData(t, engine, c)
	writeData(t, dir, "orders.db", "the orders")
	made, err := bc.CreateBackup(t.Context(), connect.NewRequest(&dockwellv1.CreateBackupRequest{VolumeId: volume, Stop: true}))
	if err != nil {
		t.Fatal(err)
	}
	backup := waitBackup(t, bc, made.Msg.GetBackup().GetId())
	if !backup.GetDownloadableOnServer() || backup.GetDownloadableOffSite() {
		t.Fatalf("the backup doesn't offer its server copy: %v", backup)
	}

	path := b.origin + "/v1/backups/" + backup.GetId() + "/download"
	download := func(client connect.HTTPClient, proof string) *http.Response {
		t.Helper()
		form := url.Values{"proof": {proof}}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	refused := func(client connect.HTTPClient, proof string, code int, reason string) {
		t.Helper()
		resp := download(client, proof)
		defer resp.Body.Close()
		if resp.StatusCode != code || reason != "" && resp.Header.Get(authapi.ReasonKey) != reason {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("download returned %s (%s): %s", resp.Status, resp.Header.Get(authapi.ReasonKey), raw)
		}
		if resp.Header.Get("Content-Disposition") != "" {
			t.Fatal("a refused backup was sent as an attachment")
		}
	}
	action := dockwellv1.StepUpAction_STEP_UP_ACTION_DOWNLOAD_BACKUP
	refused(b, "", http.StatusForbidden, "needs_step_up")
	wrong := stepUpFor(t, b, action, "bkp_some_other_backup")
	refused(b, wrong, http.StatusForbidden, "needs_step_up")
	token := bearer{token: createToken(t, b, dockwellv1.TokenScope_TOKEN_SCOPE_READ_WRITE), rt: b.client.Transport}
	refused(token, "", http.StatusForbidden, "")

	proof := stepUpFor(t, b, action, backup.GetId())
	res := download(b, proof)
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength != backup.GetSizeBytes() ||
		!strings.Contains(res.Header.Get("Content-Disposition"), "_files.tar.gz") {
		got, _ := io.ReadAll(res.Body)
		t.Fatalf("local download = %s, %v, %s", res.Status, res.Header, got)
	}
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		events, err := tx.ListEvents(t.Context(), 100)
		if err != nil {
			return err
		}
		for _, e := range events {
			if e.Action != backups.ActionDownloaded {
				continue
			}
			var detail backups.Told
			if err := json.Unmarshal([]byte(e.Detail), &detail); err != nil {
				return err
			}
			if detail.ID != backup.GetId() || !strings.HasPrefix(e.Actor, "user:") {
				t.Errorf("the download event doesn't name its actor and backup: %v", e)
			}
			return nil
		}
		t.Error("the download didn't go on Activity before sending the copy")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var sawData bool
	for {
		entry, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(entry.Name) == "orders.db" {
			got, err := io.ReadAll(tr)
			if err != nil || string(got) != "the orders" {
				t.Fatalf("the downloaded backup held %q, %v", got, err)
			}
			sawData = true
		}
	}
	if !sawData {
		t.Fatal("the downloaded archive doesn't contain the volume's data")
	}
	refused(b, proof, http.StatusForbidden, "needs_step_up")

	file := filepath.Join(server.backups.Root, backup.GetEnvironmentId(), backup.GetVolume(), backup.GetId()+".tar.gz")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	refused(b, stepUpFor(t, b, action, backup.GetId()), http.StatusNotFound, "backup_unavailable")
}
