// SPDX-License-Identifier: AGPL-3.0-only

package backups

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"mime"
	"net/http"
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
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// Downloads use the same destination rules as connection tests: no loopback or
// redirects. A valid object can take much longer to stream than a probe.
var (
	privateDownloadHTTP = newStorageDownloadHTTP(true)
	publicDownloadHTTP  = newStorageDownloadHTTP(false)
)

func newStorageDownloadHTTP(private bool) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:            netguard.Dialer(netguard.Options{Private: private}),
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

// DownloadBackup records access and streams a completed backup to an administrator.
func (h *Handler) DownloadBackup(ctx context.Context, req *connect.Request[dockwellv1.DownloadBackupRequest], stream *connect.ServerStream[dockwellv1.DownloadBackupResponse]) error {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || p.Token != nil || h.Auth == nil {
		return connect.NewError(connect.CodePermissionDenied, errors.New("sign in as an admin to download a backup"))
	}
	ctx, cancel := context.WithTimeout(ctx, agentapi.TransferTimeout)
	defer cancel()
	b, err := h.backup(ctx, req.Msg.GetId())
	if err != nil {
		return h.fail(ctx, err)
	}
	if b.State != store.BackupDone {
		return authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("this backup hasn't finished. Download a completed backup"), "backup_unavailable")
	}
	if b.SizeBytes < 0 {
		return connect.NewError(connect.CodeDataLoss, errors.New("the backup has an invalid recorded size. Choose another backup"))
	}
	client, _ := authapi.ClientFrom(ctx)
	if req.Msg.GetProof() == "" {
		return authapi.StepUpRefused(auth.ErrNeedsStepUp)
	}
	giveBack, err := h.Auth.HoldStepUp(ctx, client, p, req.Msg.GetProof(), auth.StepUpDownloadBackup, b.ID)
	if err != nil {
		return authapi.StepUpRefused(err)
	}
	started := false
	defer func() {
		if !started {
			giveBack()
		}
	}()
	var owner string
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err == nil {
			owner = tree.Owner(b.EnvironmentID)
		}
		return err
	}); err != nil {
		return h.fail(ctx, err)
	}
	start := func(size int64, destination string) error {
		told := Told{ID: b.ID, Volume: b.Volume, Method: b.Method, Size: size, Destination: destination}
		if err := h.say(ctx, &b, ActionDownloaded, told, p.Actor(), client.Surface(p), func(*store.Tx) error { return nil }); err != nil {
			return h.fail(ctx, err)
		}
		started = true
		headers := stream.ResponseHeader()
		headers.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
			"filename": downloadName(b, owner, destination != ""),
		}))
		headers.Set("Cache-Control", "no-store")
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set(filesapi.SizeHeader, strconv.FormatInt(size, 10))
		return nil
	}
	send := func(data []byte) error {
		return stream.Send(&dockwellv1.DownloadBackupResponse{Body: &httpbody.HttpBody{
			ContentType: "application/octet-stream", Data: data,
		}})
	}

	if s, ok := h.agents.Session(b.ServerID); ok && s.DownloadsBackups() && !b.OffServer {
		ask := &agentv1.DownloadBackupFile{Id: b.ID, Volume: resourcepb.Ref(backupRef(b)), Sha256: b.SHA256}
		expected := uint64(b.SizeBytes)
		var sent uint64
		out, err := s.DownloadBackup(ctx, ask, func(part *agentv1.SendFileRequest) error {
			if !started {
				if part.GetName() == "" || part.GetSizeBytes() != expected {
					return connect.NewError(connect.CodeDataLoss, errors.New("the local copy doesn't match the backup record"))
				}
				return start(b.SizeBytes, "")
			}
			sent += uint64(len(part.GetData()))
			if sent > expected {
				return connect.NewError(connect.CodeDataLoss, errors.New("the local copy exceeds its recorded size"))
			}
			return send(part.GetData())
		})
		if err != nil && (started || b.CopyKey == "" || !errors.Is(err, resource.ErrLost) && !errors.Is(err, resource.ErrNotConnected)) {
			return h.fail(ctx, err)
		}
		if err == nil && out.GetRefusal() == nil {
			if !started || sent != expected {
				return connect.NewError(connect.CodeDataLoss, errors.New("the local copy ended before its recorded size"))
			}
			if sent == 0 {
				return send(nil)
			}
			return nil
		}
		if started {
			return connect.NewError(connect.CodeDataLoss, errors.New("the local copy stopped partway through the download"))
		}
		if out.GetRefusal().GetKind() == agentv1.FileRefusal_KIND_BUSY {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("the server is transferring other files. Try again when one finishes"))
		}
		if err == nil && out.GetRefusal().GetKind() != agentv1.FileRefusal_KIND_NOT_FOUND {
			return connect.NewError(connect.CodeUnavailable, errors.New("the server couldn't open its backup. Check the server and try again"))
		}
	}
	if b.CopyKey == "" || b.CopyBytes <= 0 {
		return authapi.ReasonError(connect.CodeNotFound, errors.New("no copy is available to download. Reconnect its server or choose another backup"), "backup_unavailable")
	}
	select {
	case h.downloads <- struct{}{}:
		defer func() { <-h.downloads }()
	default:
		return connect.NewError(connect.CodeResourceExhausted, errors.New("the control server is downloading other backups. Try again when one finishes"))
	}
	values, err := h.destination(ctx, b.Destination)
	if err != nil {
		return h.fail(ctx, err)
	}
	defer clear(values)
	httpClient := privateDownloadHTTP
	if values["public_only"] == "true" {
		httpClient = publicDownloadHTTP
	}
	body, closeStore, err := openStoredBackup(ctx, b.CopyKey, values, httpClient)
	if err != nil {
		if s3.IsNotFound(err) {
			return authapi.ReasonError(connect.CodeNotFound, errors.New("the destination no longer holds this backup. Choose another backup"), "backup_unavailable")
		}
		return connect.NewError(connect.CodeUnavailable, errors.New("the destination couldn't send this backup. Check the connection in Backup settings, then try again"))
	}
	defer body.Close()
	defer closeStore()
	return streamStoredBackup(ctx, body, b.CopyBytes, func() error {
		return start(b.CopyBytes, b.Destination)
	}, send)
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

func openStoredBackup(ctx context.Context, key string, values map[string]string, httpClient s3.Doer) (io.ReadCloser, func(), error) {
	d := backup.DestinationFrom(values)
	if d == nil {
		return nil, nil, errors.New("the backup destination is missing")
	}
	if d.SFTP != nil {
		client, _, err := sftpstore.Open(ctx, *d.SFTP, netguard.Dialer(netguard.Options{Private: true}))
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
