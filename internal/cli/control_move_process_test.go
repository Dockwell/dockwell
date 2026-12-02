// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestOpenStateRecoversCommittedUndoWithOrWithoutMarker(t *testing.T) {
	t.Parallel()
	for _, marked := range []bool{false, true} {
		t.Run(fmt.Sprintf("marked=%t", marked), func(t *testing.T) {
			ctx := t.Context()
			logger := slog.New(slog.DiscardHandler)
			dir := datadir.Dir{Root: t.TempDir()}
			if err := datadir.Ensure(dir.Control()); err != nil {
				t.Fatal(err)
			}
			db, _, _, err := openState(ctx, logger, dir, dir.StateDB())
			if err != nil {
				t.Fatal(err)
			}
			move := seedReceivedMove(t, db)
			err = db.Update(ctx, func(tx *store.Tx) error {
				ok, err := tx.CommitControlUndo(ctx, store.ControlUndo{Move: move, Proof: []byte("proof"), MAC: []byte("mac")})
				if err == nil && !ok {
					t.Error("undo decision did not commit")
				}
				return err
			})
			_ = db.Close()
			if err != nil {
				t.Fatal(err)
			}
			if marked {
				if err := os.WriteFile(filepath.Join(dir.Control(), controlmove.SupersededFile), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			db, auth, key, err := openState(ctx, logger, dir, dir.StateDB())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if db.Fenced() == nil || auth == nil || key == nil {
				t.Fatal("startup did not open the fenced store for recovery")
			}
		})
	}
}

func TestConfirmRefusesBothSchemaVersionMismatches(t *testing.T) {
	t.Parallel()
	dir := datadir.Dir{Root: t.TempDir()}
	if err := datadir.Ensure(dir.Control()); err != nil {
		t.Fatal(err)
	}
	db, _, _, err := openState(t.Context(), slog.New(slog.DiscardHandler), dir, dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	move := seedReceivedMove(t, db)
	defer db.Close()
	current := store.SchemaVersion()
	env := map[string]string{"DOCKWELL_DATA_DIR": dir.Root}
	storetest.Exec(t, dir.StateDB(), fmt.Sprintf("DELETE FROM schema_migrations WHERE version = %d", current))
	if r := run(t, env, "control", "move", "confirm"); r.code == exitOK || !strings.Contains(r.err, "older dockwell") {
		t.Fatalf("new CLI against a pre-migration store = %d, %q", r.code, r.err)
	}
	// The same exact-version check an older binary runs against migration 0070.
	storetest.Exec(t, dir.StateDB(), fmt.Sprintf("INSERT INTO schema_migrations (version, applied_at) VALUES (%d, 0), (%d, 0)", current, current+1))
	if r := run(t, env, "control", "move", "confirm"); r.code == exitOK || !strings.Contains(r.err, "newer dockwell") {
		t.Fatalf("older CLI against a migrated store = %d, %q", r.code, r.err)
	}
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		m, err := tx.ControlMove(t.Context(), move)
		if err == nil && m.State != store.ControlMoveMoved {
			t.Errorf("a mismatched CLI changed the move to %s", m.State)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

const lockChildArgs = "DOCKWELL_TEST_CONTROL_LOCK_ARGS"

func TestControlMoveLockChild(t *testing.T) {
	raw := os.Getenv(lockChildArgs)
	if raw == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if os.Getenv("DOCKWELL_TEST_CONTROL_LOCK_HOLD") == "1" {
		ctx = context.WithValue(ctx, controlLockBarrier{}, func() {
			fmt.Fprintln(os.Stdout, "locked")
			var release [1]byte
			if _, err := io.ReadFull(os.Stdin, release[:]); err != nil {
				t.Fatal(err)
			}
		})
	}
	os.Exit(Execute(ctx, args, IO{Out: os.Stdout, Err: os.Stderr}))
}

type lockChild struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Reader
	done bool
}

func startLockChild(t *testing.T, root string, hold bool, args ...string) *lockChild {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestControlMoveLockChild$")
	flag := "0"
	if hold {
		flag = "1"
	}
	cmd.Env = append(os.Environ(), lockChildArgs+"="+string(raw), "DOCKWELL_TEST_CONTROL_LOCK_HOLD="+flag,
		"DOCKWELL_TEST=1", "DOCKWELL_DATA_DIR="+root, "DOCKWELL_DATABASE=", "DOCKER_HOST=unix://"+filepath.Join(root, "absent.docker.sock"))
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child := &lockChild{cmd: cmd, in: input, out: bufio.NewReader(output)}
	t.Cleanup(func() {
		if !child.done {
			_ = child.cmd.Process.Kill()
			_ = child.cmd.Wait()
		}
	})
	return child
}

func (c *lockChild) waitFor(t *testing.T, text string) {
	t.Helper()
	for {
		line, err := c.out.ReadString('\n')
		if strings.Contains(line, text) {
			return
		}
		if err != nil {
			t.Fatalf("subprocess ended waiting for %q: %v (last output %q)", text, err, line)
		}
	}
}

func (c *lockChild) release(t *testing.T) {
	t.Helper()
	if _, err := io.WriteString(c.in, "x"); err != nil {
		t.Fatal(err)
	}
}

func (c *lockChild) result(t *testing.T, want string, success bool) {
	t.Helper()
	out, readErr := io.ReadAll(c.out)
	err := c.cmd.Wait()
	c.done = true
	if readErr != nil || (err == nil) != success || !strings.Contains(string(out), want) {
		t.Fatalf("subprocess result = %v, %v, %q; want %q, success %t", err, readErr, out, want, success)
	}
}

func TestControlMoveLockAcrossProcessesAndCrash(t *testing.T) {
	t.Parallel()
	daemon := []string{"run", "--listen", "127.0.0.1:0", "--agent-listen", "127.0.0.1:0", "--log-format", "json"}
	confirm := []string{"control", "move", "confirm"}
	for _, daemonFirst := range []bool{false, true} {
		name := "confirm holds first"
		if daemonFirst {
			name = "daemon holds first and crashes"
		}
		t.Run(name, func(t *testing.T) {
			dir := datadir.Dir{Root: t.TempDir()}
			if err := datadir.Ensure(dir.Control()); err != nil {
				t.Fatal(err)
			}
			db, _, _, err := openState(t.Context(), slog.New(slog.DiscardHandler), dir, dir.StateDB())
			if err != nil {
				t.Fatal(err)
			}
			seedReceivedMove(t, db)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if daemonFirst {
				hold := startLockChild(t, dir.Root, true, daemon...)
				hold.waitFor(t, "locked")
				before, err := os.Stat(filepath.Join(dir.Root, ".control.lock"))
				if err != nil {
					t.Fatal(err)
				}
				startLockChild(t, dir.Root, false, confirm...).result(t, "socket didn't answer", false)
				if err := hold.cmd.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				hold.result(t, "", false)
				startLockChild(t, dir.Root, false, confirm...).result(t, "Confirmed the move", true)
				after, err := os.Stat(filepath.Join(dir.Root, ".control.lock"))
				if err != nil || !os.SameFile(before, after) {
					t.Fatalf("the lock inode was replaced after the crash: %v", err)
				}
			} else {
				hold := startLockChild(t, dir.Root, true, confirm...)
				hold.waitFor(t, "locked")
				startLockChild(t, dir.Root, false, daemon...).result(t, "Dockwell is already using", false)
				hold.release(t)
				hold.result(t, "Confirmed the move", true)
				restarted := startLockChild(t, dir.Root, false, daemon...)
				restarted.waitFor(t, `"listener":"local commands"`)
				startLockChild(t, dir.Root, false, confirm...).result(t, "No move that brought the control plane here waits", false)
			}
		})
	}
}
