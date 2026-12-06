// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	agentfiles "github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/backup/s3"
	"github.com/dockwell/dockwell/internal/backup/s3/s3test"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/backups"
	logapi "github.com/dockwell/dockwell/internal/control/logs"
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

	download := func(client connect.HTTPClient, proof string) *http.Response {
		t.Helper()
		return submitBackupDownload(t, client, b.origin, backup.GetId(), url.Values{"proof": {proof}})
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
		for i := range events {
			e := &events[i]
			if e.Action != backups.ActionDownloadStarted {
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
	eventually(t, "the completed download on Activity", func() bool {
		return backupDownloadEvent(t, f, backup.GetId(), backups.ActionDownloaded).Size == backup.GetSizeBytes()
	})
	refused(b, proof, http.StatusForbidden, "needs_step_up")

	t.Run("a-proof-for-the-sealed-copy-doesnt-fetch-the-open-one", func(t *testing.T) {
		proof := stepUpFor(t, b, dockwellv1.StepUpAction_STEP_UP_ACTION_DOWNLOAD_BACKUP, backups.DownloadProofTarget(backup.GetId(), true))
		res := submitBackupDownload(t, b, b.origin, backup.GetId(), url.Values{
			"proof": {proof}, "sealed": {"false"}, "download_id": {"0b1e9c7d52a34f6e8a0c4d2b6f1e3a57"},
		})
		defer res.Body.Close()
		if res.StatusCode != http.StatusForbidden || res.Header.Get(authapi.ReasonKey) != "needs_step_up" {
			t.Fatalf("a sealed-copy proof fetched the open copy: %s (%s)", res.Status, res.Header.Get(authapi.ReasonKey))
		}
	})
	file := filepath.Join(server.backups.Root, backup.GetEnvironmentId(), backup.GetVolume(), backup.GetId()+".tar.gz")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	refused(b, stepUpFor(t, b, action, backup.GetId()), http.StatusNotFound, "backup_unavailable")
}

func submitBackupDownload(t *testing.T, client connect.HTTPClient, origin, id string, form url.Values) *http.Response {
	t.Helper()
	path := origin + "/v1/backups/" + id + "/download"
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

func backupDownloadEvent(t *testing.T, f *fullServer, id, action string) backups.Told {
	t.Helper()
	var found backups.Told
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		events, err := tx.ListEvents(t.Context(), 100)
		if err != nil {
			return err
		}
		for i := range events {
			event := &events[i]
			if event.Action == action {
				if detail, ok := backups.ReadTold(event.Detail); ok && detail.ID == id {
					found = detail
					break
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func TestBackupDownloadVerifiesTheStreamAndKeepsTheSelectedCopy(t *testing.T) {
	t.Parallel()
	f := startFullConfig(t, store.SQLite, nil, slog.New(slog.DiscardHandler), nil, logapi.Options{}, func(cfg *Config) {
		cfg.LocalBackupDownloads = true
	})
	b := signedIn(t, f)
	engine := f.addDockerServer(t)
	server := f.lastDocker
	server.stop()
	waitConnected(t, f, server.id.ServerID, false)
	server.disk = agentfiles.New(t.TempDir(), nil, nil)
	bucket := s3test.New(t)
	server.backups.HTTP = bucket.Client()
	server.connect(t, f)
	c, bc := changeClient(b, b.origin), backupClient(b, b.origin)
	volume, dir := webWithData(t, engine, c)
	payload := make([]byte, 256<<10)
	rand.Read(payload)
	writeData(t, dir, "orders.db", string(payload))
	apply(t, c, propose(t, c, "Add backup storage", destinationEdit(bucket, "fixture-storage-secret")))
	made, err := bc.CreateBackup(t.Context(), connect.NewRequest(&dockwellv1.CreateBackupRequest{
		VolumeId: volume, Stop: true, Destination: "r2",
	}))
	if err != nil {
		t.Fatal(err)
	}
	backup := waitCopy(t, bc, made.Msg.GetBackup().GetId())
	if !backup.GetDownloadableOnServer() || !backup.GetDownloadableOffSite() {
		t.Fatalf("want both downloadable copies, got %v", backup)
	}

	open := func(t *testing.T, sealed, attempt string) *http.Response {
		t.Helper()
		proof := stepUpFor(t, b, dockwellv1.StepUpAction_STEP_UP_ACTION_DOWNLOAD_BACKUP, backups.DownloadProofTarget(backup.GetId(), sealed == "true"))
		return submitBackupDownload(t, b, b.origin, backup.GetId(), url.Values{
			"proof": {proof}, "sealed": {sealed}, "download_id": {attempt},
		})
	}
	t.Run("a-proof-for-the-sealed-copy-doesnt-fetch-the-open-one", func(t *testing.T) {
		proof := stepUpFor(t, b, dockwellv1.StepUpAction_STEP_UP_ACTION_DOWNLOAD_BACKUP, backups.DownloadProofTarget(backup.GetId(), true))
		res := submitBackupDownload(t, b, b.origin, backup.GetId(), url.Values{
			"proof": {proof}, "sealed": {"false"}, "download_id": {"0b1e9c7d52a34f6e8a0c4d2b6f1e3a57"},
		})
		defer res.Body.Close()
		if res.StatusCode != http.StatusForbidden || res.Header.Get(authapi.ReasonKey) != "needs_step_up" {
			t.Fatalf("a sealed-copy proof fetched the open copy: %s (%s)", res.Status, res.Header.Get(authapi.ReasonKey))
		}
	})
	file := filepath.Join(server.backups.Root, backup.GetEnvironmentId(), backup.GetVolume(), backup.GetId()+".tar.gz")
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("same-size-corruption-aborts", func(t *testing.T) {
		damaged := bytes.Clone(original)
		damaged[len(damaged)/2] ^= 1
		if err := os.WriteFile(file, damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		const attempt = "be25068131db485ba86457655baa6f4a"
		res := open(t, "false", attempt)
		defer res.Body.Close()
		received, err := io.Copy(io.Discard, res.Body)
		if res.StatusCode != http.StatusOK || received <= 0 || received >= int64(len(damaged)) || err == nil {
			t.Fatalf("corrupt download returned %s, %d of %d bytes, %v", res.Status, received, len(damaged), err)
		}
		status, err := bc.GetBackupDownload(t.Context(), connect.NewRequest(&dockwellv1.GetBackupDownloadRequest{
			Id: backup.GetId(), DownloadId: attempt,
		}))
		if err != nil || !status.Msg.GetDone() || status.Msg.GetReason() != "backup_fingerprint_mismatch" ||
			!strings.Contains(status.Msg.GetError(), "fingerprint") {
			t.Fatalf("corrupt download receipt = %v, %v", status, err)
		}
		if event := backupDownloadEvent(t, f, backup.GetId(), backups.ActionDownloadStopped); event.Size != received ||
			event.Reason != "backup_fingerprint_mismatch" {
			t.Fatalf("the stopped event doesn't describe the failure: %+v", event)
		}
		if event := backupDownloadEvent(t, f, backup.GetId(), backups.ActionDownloaded); event.ID != "" {
			t.Fatalf("a corrupt download was recorded as successful: %+v", event)
		}
	})
	if err := os.WriteFile(file, original, 0o600); err != nil {
		t.Fatal(err)
	}

	var object string
	var ciphertext []byte
	for path, raw := range bucket.Objects() {
		if strings.HasSuffix(path, ".tar.gz.sealed") {
			object, ciphertext = path, raw
			break
		}
	}
	if len(ciphertext) == 0 {
		t.Fatal("the S3 fixture has no sealed archive")
	}
	requireSealed := func(t *testing.T) {
		t.Helper()
		res := open(t, "true", "")
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Content-Disposition"), ".tar.gz.sealed") ||
			err != nil || !bytes.Equal(raw, ciphertext) {
			t.Fatalf("sealed download = %s, %s, %d of %d bytes, %v", res.Status, res.Header.Get("Content-Disposition"), len(raw), len(ciphertext), err)
		}
		eventually(t, "the sealed download on Activity", func() bool {
			event := backupDownloadEvent(t, f, backup.GetId(), backups.ActionDownloaded)
			return event.Size == int64(len(ciphertext)) && event.Destination == "r2"
		})
	}
	requireRefusal := func(t *testing.T, sealed string, code int, text string) {
		t.Helper()
		res := open(t, sealed, "")
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != code || res.Header.Get(authapi.ReasonKey) != "backup_copy_changed" ||
			res.Header.Get("Content-Disposition") != "" || !strings.Contains(string(raw), text) {
			t.Fatalf("stale copy returned %s, %v, %s, %v", res.Status, res.Header, raw, err)
		}
	}
	t.Run("sealed-with-a-connected-server-copy", requireSealed)
	t.Run("sealed-is-gone", func(t *testing.T) {
		remote := &s3.Bucket{
			Endpoint: bucket.URL(), Name: "acme-backups", AccessKey: "AKIAEXAMPLE",
			SecretKey: "fixture-storage-secret", Client: bucket.Client(),
		}
		if err := remote.Delete(t.Context(), strings.TrimPrefix(object, "/acme-backups/")); err != nil {
			t.Fatal(err)
		}
		requireRefusal(t, "true", http.StatusNotFound, "Download the server copy instead")
		bucket.Set(object, ciphertext)
	})
	t.Run("local-is-gone", func(t *testing.T) {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		requireRefusal(t, "false", http.StatusNotFound, "Download the sealed copy instead")
		requireSealed(t)
	})
	t.Run("server-disconnected", func(t *testing.T) {
		server.stop()
		waitConnected(t, f, server.id.ServerID, false)
		requireRefusal(t, "false", http.StatusServiceUnavailable, "the server is disconnected")
		requireSealed(t)
	})
}
