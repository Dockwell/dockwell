// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/store"
)

const (
	localConfirmPath = "/confirm"
	localActorHeader = "Dockwell-Actor"
	localStoreHeader = "Dockwell-Store"
)

// LockLocal holds the data directory across processes. The control plane
// holds it while running. A CLI confirm can open the store directly only
// while it holds the same lock. A nil file means someone else holds it.
func LockLocal(root string) (*os.File, error) {
	path := filepath.Join(root, ".control.lock")
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), path)
	info, err := lock.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0) {
		err = errors.New("the control lock must be a private regular file. Check its type and permissions")
	}
	if err == nil {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return lock, nil
		}
	}
	_ = lock.Close()
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil, nil
	}
	return nil, err
}

func localSocket(dir *os.File) string {
	return privateSocket(dir, "control/local/move.sock")
}

// UndoReviewSocket is where the moved panel reaches a local recovery command.
func UndoReviewSocket(dir *os.File) string {
	return privateSocket(dir, "undo-review/review.sock")
}

func privateSocket(dir *os.File, name string) string {
	path := filepath.Join(dir.Name(), name)
	if runtime.GOOS == "linux" && len(path) >= len(unix.RawSockaddrUnix{}.Path) {
		// Unix socket addresses have a shorter limit than filesystem paths.
		path = fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name)
	}
	return path
}

// ListenUndoReview starts the owner-only socket for a recovery review. The
// caller holds the data directory lock while the review is open.
func ListenUndoReview(ctx context.Context, dir *os.File) (net.Listener, error) {
	return listenLocalSocket(ctx, UndoReviewSocket(dir))
}

// ListenLocal opens the owner-only command socket. The caller holds the
// directory lock until the listener shuts down, including during startup.
func ListenLocal(ctx context.Context, lock *os.File) (net.Listener, error) {
	dir, err := os.Open(filepath.Dir(lock.Name()))
	if err != nil {
		return nil, err
	}
	ln, err := listenLocalSocket(ctx, localSocket(dir))
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return &localListener{Listener: ln, dir: dir}, nil
}

type localListener struct {
	net.Listener
	dir *os.File
}

func (l *localListener) Close() error {
	return errors.Join(l.Listener.Close(), l.dir.Close())
}

func listenLocalSocket(ctx context.Context, path string) (net.Listener, error) {
	parent := filepath.Dir(path)
	if err := os.Mkdir(parent, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	private, err := os.Lstat(parent)
	if err != nil {
		return nil, err
	}
	if !private.IsDir() || private.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a directory only you can access. Check its permissions and start Dockwell again", parent)
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&os.ModeSocket != 0:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	case err == nil:
		return nil, fmt.Errorf("%s is in the way of the local command socket. Move it aside and start Dockwell again", path)
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// LocalStoreSelection identifies the store for local confirmation. For
// PostgreSQL it includes connection defaults resolved in this process and
// ignores the password. The socket receives only the digest.
func LocalStoreSelection(location string) (string, error) {
	if !store.IsPostgres(location) {
		path, err := filepath.Abs(location)
		if err != nil {
			return "", fmt.Errorf("can't resolve the SQLite database path: %w", err)
		}
		sum := sha256.Sum256([]byte(path))
		return "sqlite:" + hex.EncodeToString(sum[:]), nil
	}
	cfg, err := pgx.ParseConfig(location)
	if err != nil {
		return "", errors.New("the PostgreSQL URL is invalid. Fix --database or DOCKWELL_DATABASE and run the command again")
	}
	u, err := url.Parse(location)
	if err != nil {
		return "", errors.New("the PostgreSQL URL is invalid. Fix --database or DOCKWELL_DATABASE and run the command again")
	}
	u.Scheme = "postgres"
	if u.User != nil {
		u.User = url.User(u.User.Username())
	}
	query := u.Query()
	query.Del("password")
	u.RawQuery = query.Encode()
	type endpoint struct {
		Host string
		Port uint16
	}
	hosts := []endpoint{{Host: cfg.Host, Port: cfg.Port}}
	for _, fallback := range cfg.Fallbacks {
		hosts = append(hosts, endpoint{Host: fallback.Host, Port: fallback.Port})
	}
	raw, err := json.Marshal(struct {
		URL, Database, User string
		Hosts               []endpoint
		Settings            map[string]string
	}{u.String(), cfg.Database, cfg.User, hosts, cfg.RuntimeParams})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "postgres:" + hex.EncodeToString(sum[:]), nil
}

// LocalHandler handles commands that reach the private socket. Its filesystem
// permissions authorize the CLI, as the private store would when stopped.
func LocalHandler(db *store.DB, selection string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+localConfirmPath, func(w http.ResponseWriter, r *http.Request) {
		if requested := r.Header.Get(localStoreHeader); requested != "" && requested != selection {
			http.Error(w, "The database you selected differs from the running control plane's store. Use the same database as Dockwell or omit the override.", http.StatusConflict)
			return
		}
		if err := ConfirmLocal(r.Context(), db, r.Header.Get(localActorHeader)); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// ConfirmOverLocal asks the running control plane to confirm, so the write
// observes its fence just like a confirmation from the panel does.
func ConfirmOverLocal(ctx context.Context, root, actor, selection string) error {
	dir, err := os.Open(root) //nolint:gosec // the operator's data directory
	if err != nil {
		return err
	}
	defer dir.Close()
	socket := localSocket(dir)
	var dialer net.Dialer
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", socket)
	}}
	defer tr.CloseIdleConnections()
	client := http.Client{Transport: tr, Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dockwell"+localConfirmPath, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set(localActorHeader, actor)
	req.Header.Set(localStoreHeader, selection)
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("The local command socket didn't answer (%w), so it's unclear if the move was confirmed. Check the move's status once Dockwell is ready", err) //nolint:staticcheck // User-facing sentence case.
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	if err != nil {
		return fmt.Errorf("Can't read the result (%w), so it's unclear if the move was confirmed. Check the move's status before you try again", err) //nolint:staticcheck // User-facing sentence case.
	}
	return errors.New(strings.TrimSpace(string(body)))
}

// ConfirmLocal records a confirmation from the control server's CLI. Only
// call it with the running control plane's store, or while holding the lock
// that keeps the control plane from starting.
func ConfirmLocal(ctx context.Context, db *store.DB, actor string) error {
	err := db.Update(ctx, func(tx *store.Tx) error {
		m, err := tx.LatestControlMove(ctx)
		if errors.Is(err, store.ErrNotFound) || err == nil && (!m.Here() || m.State != store.ControlMoveMoved) {
			return errors.New("No move that brought the control plane here waits to be confirmed. You can check with sudo dockwell control move status") //nolint:staticcheck // User-facing sentence case.
		}
		if err != nil {
			return err
		}
		return recordConfirmation(ctx, tx, m, actor, store.SurfaceCLI, time.Now())
	})
	if errors.Is(err, store.ErrFenced) {
		return fmt.Errorf("This control plane has paused or stopped taking changes (%w), so you can't confirm the move here now. Check sudo dockwell control move status", err) //nolint:staticcheck // User-facing sentence case.
	}
	if err != nil {
		return err
	}
	return db.Checkpoint(ctx)
}
