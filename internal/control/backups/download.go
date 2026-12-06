// SPDX-License-Identifier: AGPL-3.0-only

package backups

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/genproto/googleapis/api/httpbody"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/backup/s3"
	"github.com/dockwell/dockwell/internal/backup/seal"
	"github.com/dockwell/dockwell/internal/backup/sftpstore"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	filesapi "github.com/dockwell/dockwell/internal/control/files"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// Downloads use the same destination rules as connection tests: no loopback or
// redirects. A valid object can take much longer to stream than a probe.
var (
	privateDownloadHTTP = newStorageDownloadHTTP(netguard.Options{Private: true})
	publicDownloadHTTP  = newStorageDownloadHTTP(netguard.Options{})
	localDownloadHTTP   = newStorageDownloadHTTP(netguard.Options{Private: true, Loopback: true})
)

func newStorageDownloadHTTP(network netguard.Options) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:            netguard.Dialer(network),
			TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:    netguard.DialTimeout,
			ResponseHeaderTimeout:  30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			IdleConnTimeout:        90 * time.Second,
			DisableCompression:     true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// DownloadBackup records access and streams the selected copy to an administrator.
func (h *Handler) DownloadBackup(ctx context.Context, req *connect.Request[dockwellv1.DownloadBackupRequest], stream *connect.ServerStream[dockwellv1.DownloadBackupResponse]) (result error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || p.Token != nil || h.Auth == nil {
		return connect.NewError(connect.CodePermissionDenied, errors.New("sign in as an admin to download a backup"))
	}
	ctx, cancel := context.WithTimeout(ctx, agentapi.TransferTimeout)
	defer cancel()
	m := req.Msg
	if m.GetDownloadId() != "" && !validDownloadID(m.GetDownloadId()) {
		return authapi.Invalid(errors.New("the download ID must contain 32 hexadecimal characters"))
	}
	b, err := h.backup(ctx, m.GetId())
	if err != nil {
		return h.fail(ctx, err)
	}
	if b.State != store.BackupDone {
		return authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("this backup hasn't finished. Download a completed backup"), "backup_unavailable")
	}
	client, _ := authapi.ClientFrom(ctx)
	if m.GetProof() == "" {
		return authapi.StepUpRefused(auth.ErrNeedsStepUp)
	}
	// The proof names the copy too, so one confirmed for the sealed copy can't fetch the open one.
	giveBack, err := h.Auth.HoldStepUp(ctx, client, p, m.GetProof(), auth.StepUpDownloadBackup, DownloadProofTarget(b.ID, m.GetSealed()))
	if err != nil {
		return authapi.StepUpRefused(err)
	}
	var owner string
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err == nil {
			owner = tree.Owner(b.EnvironmentID)
		}
		return err
	}); err != nil {
		giveBack()
		return h.fail(ctx, err)
	}

	told := Told{ID: b.ID, Volume: b.Volume, Method: b.Method, Size: b.SizeBytes}
	if m.GetSealed() {
		told.Destination, told.Size = b.Destination, b.CopyBytes
	}
	eventID := downloadEventID(p.Session.ID, b.ID, m.GetDownloadId())
	// Said straight to sayWithID, not through a closure, so the audit list's scan sees each action.
	if err := h.sayWithID(ctx, &b, eventID+"_start", ActionDownloadStarted, told, p.Actor(), client.Surface(p), nil); err != nil {
		giveBack()
		return h.fail(ctx, err)
	}

	var sent int64
	defer func() {
		action := ActionDownloaded
		told.Size = sent
		if result != nil {
			action = ActionDownloadStopped
			told.Error = "the backup download stopped before it finished. Try downloading it again"
			var refused *connect.Error
			if errors.As(result, &refused) && refused.Code() != connect.CodeCanceled {
				told.Error, told.Reason = refused.Message(), refused.Meta().Get(authapi.ReasonKey)
			}
		}
		finish, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if err := h.sayWithID(finish, &b, eventID, action, told, p.Actor(), client.Surface(p), nil); err != nil {
			h.logger.ErrorContext(finish, "can't record how a backup download ended", slog.String("backup", b.ID), slog.Any("error", err))
		}
	}()

	start := func() error {
		headers := stream.ResponseHeader()
		headers.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
			"filename": downloadName(b, owner, m.GetSealed()),
		}))
		headers.Set("Cache-Control", "no-store")
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set(filesapi.SizeHeader, strconv.FormatInt(told.Size, 10))
		return nil
	}
	send := func(data []byte) error {
		if err := stream.Send(&dockwellv1.DownloadBackupResponse{Body: &httpbody.HttpBody{
			ContentType: "application/octet-stream", Data: data,
		}}); err != nil {
			return err
		}
		sent += int64(len(data))
		return nil
	}

	if m.GetSealed() {
		return h.downloadSealed(ctx, &b, start, send)
	}
	return h.downloadLocal(ctx, &b, start, send)
}

func validDownloadID(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 32 && err == nil
}

func downloadEventID(session, backupID, attempt string) string {
	if attempt == "" {
		return id.New(id.Event)
	}
	key := sha256.Sum256([]byte(session + "/" + backupID + "/" + attempt))
	return "evt_" + hex.EncodeToString(key[:16])
}

// GetBackupDownload reads the terminal audit record for this session's transfer.
// A response with Done unset means the native browser attachment hasn't ended.
func (h *Handler) GetBackupDownload(ctx context.Context, req *connect.Request[dockwellv1.GetBackupDownloadRequest]) (*connect.Response[dockwellv1.GetBackupDownloadResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || p.Token != nil || p.Session.ID == "" {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("sign in as an admin to check a backup download"))
	}
	m := req.Msg
	if !validDownloadID(m.GetDownloadId()) {
		return nil, authapi.Invalid(errors.New("the download ID must contain 32 hexadecimal characters"))
	}
	result := &dockwellv1.GetBackupDownloadResponse{}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		event, err := tx.GetEvent(ctx, downloadEventID(p.Session.ID, m.GetId(), m.GetDownloadId()))
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if event.Actor != p.Actor() || (event.Action != ActionDownloaded && event.Action != ActionDownloadStopped) {
			return nil
		}
		if told, ok := ReadTold(event.Detail); ok && told.ID == m.GetId() {
			result.Done, result.Error, result.Reason = true, told.Error, told.Reason
		}
		return nil
	})
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	return connect.NewResponse(result), nil
}

func (h *Handler) downloadLocal(ctx context.Context, b *store.Backup, start func() error, send func([]byte) error) error {
	missing := func() error {
		if b.CopyKey != "" && b.CopyBytes > 0 {
			return authapi.ReasonError(connect.CodeNotFound, errors.New("this backup's server copy is gone. Download the sealed copy instead"), "backup_copy_changed")
		}
		return authapi.ReasonError(connect.CodeNotFound, errors.New("this backup has no copy left to download. Choose another backup"), "backup_unavailable")
	}
	offline := func() error {
		if b.CopyKey != "" && b.CopyBytes > 0 {
			return authapi.ReasonError(connect.CodeUnavailable, errors.New("the server is disconnected. Download the sealed copy or try again when the server reconnects"), "backup_copy_changed")
		}
		return authapi.ReasonError(connect.CodeUnavailable, errors.New("the server is disconnected. Try again when it reconnects"), "backup_unavailable")
	}
	if b.OffServer {
		return missing()
	}
	s, ok := h.agents.Session(b.ServerID)
	if !ok {
		return offline()
	}
	if !s.DownloadsBackups() {
		return authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("this server's agent can't download backups. Update it and try again"), "agent_outdated")
	}
	if b.SizeBytes < 0 {
		return connect.NewError(connect.CodeDataLoss, errors.New("the backup has an invalid recorded size. Choose another backup"))
	}
	ask := &agentv1.DownloadBackupFile{Id: b.ID, Volume: resourcepb.Ref(backupRef(*b)), Sha256: b.SHA256}
	hash := sha256.New()
	expected := uint64(b.SizeBytes)
	var received uint64
	var final []byte
	haveHeader := false
	out, err := s.DownloadBackup(ctx, ask, func(part *agentv1.SendFileRequest) error {
		if !haveHeader {
			if part.GetName() == "" || part.GetSizeBytes() != expected {
				return connect.NewError(connect.CodeDataLoss, errors.New("the server copy's size doesn't match the backup record. Take a new backup"))
			}
			haveHeader = true
			return start()
		}
		data := part.GetData()
		received += uint64(len(data))
		if received > expected {
			return connect.NewError(connect.CodeDataLoss, errors.New("the server copy exceeds its recorded size. Take a new backup"))
		}
		_, _ = hash.Write(data)
		if received == expected {
			// The browser must never see the advertised byte count for a
			// corrupt copy, even if it closes the instant the last byte arrives.
			final = slices.Clone(data)
			return nil
		}
		return send(data)
	})
	if err != nil {
		if !haveHeader && (errors.Is(err, resource.ErrLost) || errors.Is(err, resource.ErrNotConnected)) {
			return offline()
		}
		return h.fail(ctx, err)
	}
	if refusal := out.GetRefusal(); refusal != nil {
		switch refusal.GetKind() {
		case agentv1.FileRefusal_KIND_NOT_FOUND:
			return missing()
		case agentv1.FileRefusal_KIND_BUSY:
			return connect.NewError(connect.CodeResourceExhausted, errors.New("the server is transferring other files. Try again when one finishes"))
		default:
			return connect.NewError(connect.CodeUnavailable, errors.New("the server couldn't open its backup. Check the server and try again"))
		}
	}
	if !haveHeader || received != expected {
		return connect.NewError(connect.CodeDataLoss, errors.New("the server copy ended before its recorded size. Take a new backup"))
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), b.SHA256) {
		message := "the server copy doesn't match its fingerprint. Take a new backup"
		if b.CopyKey != "" && b.CopyBytes > 0 {
			message = "the server copy doesn't match its fingerprint. Download the sealed copy or take a new backup"
		}
		return authapi.ReasonError(connect.CodeDataLoss, errors.New(message), "backup_fingerprint_mismatch")
	}
	return send(final)
}

func (h *Handler) downloadSealed(ctx context.Context, b *store.Backup, start func() error, send func([]byte) error) error {
	gone := func() error {
		if session, ok := h.agents.Session(b.ServerID); ok && session.DownloadsBackups() && !b.OffServer {
			return authapi.ReasonError(connect.CodeNotFound, errors.New("the destination no longer holds this backup. Download the server copy instead"), "backup_copy_changed")
		}
		return authapi.ReasonError(connect.CodeNotFound, errors.New("the destination no longer holds this backup. Choose another backup"), "backup_unavailable")
	}
	if b.CopyKey == "" || b.CopyBytes <= 0 {
		return gone()
	}
	select {
	case h.downloads <- struct{}{}:
		defer func() { <-h.downloads }()
	default:
		return connect.NewError(connect.CodeResourceExhausted, errors.New("the control server is downloading other backups. Try again when one finishes"))
	}
	values, err := h.destination(ctx, b.Destination)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			return gone()
		}
		return h.fail(ctx, err)
	}
	defer clear(values)
	httpClient := privateDownloadHTTP
	if values["public_only"] == "true" {
		httpClient = publicDownloadHTTP
	}
	if h.LocalDownloads {
		httpClient = localDownloadHTTP
	}
	body, closeStore, err := openStoredBackup(ctx, b.CopyKey, values, httpClient, h.LocalDownloads)
	if err != nil {
		if s3.IsNotFound(err) || errors.Is(err, os.ErrNotExist) {
			return gone()
		}
		return connect.NewError(connect.CodeUnavailable, errors.New("the destination couldn't send this backup. Check the connection in Backup settings, then try again"))
	}
	defer closeStore()
	defer body.Close()
	return streamStoredBackup(ctx, body, b.CopyBytes, start, send)
}

func streamStoredBackup(ctx context.Context, body io.Reader, size int64, start func() error, send func([]byte) error) error {
	buf := make([]byte, files.FrameBytes)
	for left := size; left > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(body, buf[:min(left, int64(len(buf)))])
		if err != nil {
			return connect.NewError(connect.CodeDataLoss, errors.New("the sealed copy ended before its recorded size. Check the destination and try again"))
		}
		if left == size {
			if !seal.IsArchive(buf[:n]) {
				return connect.NewError(connect.CodeDataLoss, errors.New("the stored copy isn't a sealed backup. Check the destination or choose another backup"))
			}
			if err := start(); err != nil {
				return err
			}
		}
		if err := send(buf[:n]); err != nil {
			return err
		}
		left -= int64(n)
	}
	return nil
}

func openStoredBackup(ctx context.Context, key string, values map[string]string, httpClient s3.Doer, loopback bool) (io.ReadCloser, func(), error) {
	d := backup.DestinationFrom(values)
	if d == nil {
		return nil, nil, errors.New("the backup destination is missing")
	}
	if d.SFTP != nil {
		client, _, err := sftpstore.Open(ctx, *d.SFTP, netguard.Dialer(netguard.Options{Private: true, Loopback: loopback}))
		if err != nil {
			return nil, nil, err
		}
		body, err := client.Get(ctx, key)
		if err != nil {
			client.Close()
			return nil, nil, err
		}
		return body, client.Close, nil
	}
	bucket := &s3.Bucket{
		Endpoint: d.Endpoint, Region: d.Region, Name: d.Bucket, AccessKey: d.AccessKey,
		SecretKey: d.SecretKey, VirtualHost: d.VirtualHost, Client: httpClient,
	}
	body, err := bucket.Get(ctx, key)
	return body, func() {}, err
}

func downloadName(b store.Backup, owner string, sealed bool) string {
	format := backup.ArchiveFormat(b.Method, b.Database)
	method := "files"
	switch b.Method {
	case resource.BackupCopyRunning:
		method = "live-files"
	case resource.BackupDump:
		database := strings.ToLower(b.Database)
		if database == "postgresql" {
			database = "pg"
		}
		method = cmp.Or(filePart(database), "db") + "-dump"
	}
	owner = filePart(cmp.Or(b.OneDatabase, owner))
	volume := cmp.Or(filePart(b.Volume), "backup")
	parts := []string{volume, b.StartedAt.UTC().Format("2006-01-02"), method}
	if owner != "" && owner != volume {
		parts = append([]string{owner}, parts...)
	}
	name := strings.Join(parts, "_") + "." + format
	if sealed {
		name += ".sealed"
	}
	return name
}

func filePart(s string) string {
	parts := strings.FieldsFunc(s, func(r rune) bool {
		safe := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-'
		return !safe
	})
	out := strings.Join(parts, "-")
	return strings.Trim(out[:min(63, len(out))], "-._")
}

// DownloadProofTarget is what a download's passkey proof is for: the backup, and
// which copy, as the panel asks for it.
func DownloadProofTarget(backupID string, sealed bool) string {
	if sealed {
		return backupID + "#sealed"
	}
	return backupID
}
