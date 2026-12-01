// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// SupersededFile marks, in the control plane's folder, a control plane that an
// agent showed a newer one leads, so it doesn't lead again when it starts.
const SupersededFile = "superseded.json"

// AwaitingFile marks, in the control plane's folder, a control plane a move
// brought here whose old control server's answer was lost: it leads only once
// an agent shows the move's generation, which the old control server hands out
// only after the move committed (ADR 0126).
const AwaitingFile = "awaiting.json"

// Leader welcomes agents with the generation the control plane leads under,
// and stops it leading once an agent shows, with a MAC only the install's key
// makes, that a newer one leads (ADR 0126). It implements agentapi.Generations.
type Leader struct {
	db         *store.DB
	key        *seal.Key
	install    string
	controlDir string
	logger     *slog.Logger
	now        func() time.Time

	mu         sync.Mutex
	current    *agentv1.Generation
	superseded *agentv1.Generation
	// moved is where agents go once this control plane moved or was taken back,
	// and stay is the server whose agent isn't sent there: this one's own.
	moved *agentv1.ControlMoved
	stay  string
	// awaiting is the move's generation a control plane waits for an agent to
	// show before it leads, or nil.
	awaiting *agentv1.Generation
}

var _ agentapi.Generations = (*Leader)(nil)

// NewLeader is the generation keeper of a running control plane.
func NewLeader(db *store.DB, key *seal.Key, install, controlDir string, logger *slog.Logger) *Leader {
	return &Leader{db: db, key: key, install: install, controlDir: controlDir, logger: logger, now: time.Now}
}

// Current is the generation the store leads under, nil until it has one.
func (l *Leader) Current() *agentv1.Generation {
	l.mu.Lock()
	cur := l.current
	l.mu.Unlock()
	if cur != nil {
		return cur
	}
	var s store.ControlBackup
	if err := l.db.View(context.Background(), func(tx *store.Tx) error {
		var err error
		s, err = tx.ControlBackup(context.Background())
		return err
	}); err != nil || s.GenerationID == "" {
		return nil
	}
	cur = Signed(l.key, l.install, s.Generation, s.GenerationID)
	l.mu.Lock()
	l.current = cur
	l.mu.Unlock()
	return cur
}

// Superseded is the newer generation an agent showed, or nil.
func (l *Leader) Superseded() *agentv1.Generation {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.superseded
}

// Seen hears what an agent says it has seen. A generation without a valid MAC
// is no one's word and changes nothing: a server that's taken over can't stop
// the control plane leading by claiming one.
func (l *Leader) Seen(ctx context.Context, server string, seen *agentv1.Generation) bool {
	if seen == nil {
		return false
	}
	if !Valid(l.key, l.install, seen) {
		l.logger.WarnContext(ctx, "an agent reported a control plane generation this install didn't make, so it's ignored", slog.String("server", server),
			slog.Int64("generation", seen.GetNumber()))
		return false
	}
	cur := l.Current()
	if cur == nil || !Above(seen, cur) {
		return false
	}
	l.supersede(ctx, server, seen, nil, "")
	return true
}

var errAway = errors.New("a newer control plane leads this server, so this one no longer does")

// Admit says how to answer an agent's hello (agentapi.Generations).
func (l *Leader) Admit(ctx context.Context, server string, seen *agentv1.Generation, follows bool) (*agentv1.ControlMoved, error) {
	if l.Seen(ctx, server, seen) {
		return nil, errAway
	}
	l.mu.Lock()
	awaiting, moved, stay, superseded := l.awaiting, l.moved, l.stay, l.superseded
	l.mu.Unlock()
	if awaiting != nil {
		if seen == nil || seen.GetNumber() != awaiting.GetNumber() || seen.GetId() != awaiting.GetId() || !Valid(l.key, l.install, seen) {
			return nil, errors.New("this control server waits for a server to show that the old control server finished the move, and this one doesn't. " +
				"It leads once the old control server's own agent reaches it")
		}
		l.proven(ctx, server)
	}
	if moved != nil && server != stay {
		if !follows {
			return nil, fmt.Errorf("the control plane moved to %s, and this agent can't follow on its own. Run %s on this server", moved.GetControlUrl(), RepointCommand(moved.GetControlUrl()))
		}
		return moved, nil
	}
	if superseded != nil {
		return nil, errAway
	}
	return nil, nil
}

// Moved sends every agent that connects from now on, but stay's, to where the
// control plane went, as the old control server does once a move committed.
func (l *Leader) Moved(moved *agentv1.ControlMoved, stay string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.moved, l.stay = moved, stay
}

// TakenBack stops this control plane leading for good, as the old control
// server took the control plane back with gen, and sends every agent but
// stay's back there, to url.
func (l *Leader) TakenBack(ctx context.Context, server string, gen *agentv1.Generation, url, stay string) {
	l.supersede(ctx, server, gen, &agentv1.ControlMoved{ControlUrl: url, Generation: gen}, stay)
}

func (l *Leader) supersede(ctx context.Context, server string, seen *agentv1.Generation, moved *agentv1.ControlMoved, stay string) {
	l.mu.Lock()
	already := l.superseded != nil
	l.superseded = seen
	if moved != nil {
		l.moved, l.stay = moved, stay
	}
	l.mu.Unlock()
	if err := writeSuperseded(l.controlDir, seen, l.now()); err != nil {
		l.logger.ErrorContext(ctx, "can't keep that a newer control plane leads", slog.String("error", err.Error()))
	}
	if already {
		return
	}
	why := fmt.Sprintf("a newer control plane leads, under generation %d", seen.GetNumber())
	l.db.Fence(why)
	detail := fmt.Sprintf("A server showed that a newer control plane leads it, under generation %d, so this one stopped leading", seen.GetNumber())
	if moved != nil {
		detail = fmt.Sprintf("The old control server took the control plane back, under generation %d, so this one stopped leading", seen.GetNumber())
	}
	_ = l.db.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: l.now(), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionSuperseded, Subject: server, Detail: detail,
		})
	})
	l.logger.ErrorContext(ctx, "a newer control plane leads, after a move, an undo or a restore, so this one stopped leading and takes no writes. "+
		"Stop Dockwell on this machine for good, or run it as a server of the one that leads",
		slog.String("server", server), slog.Int64("generation", seen.GetNumber()), slog.String("generation_id", seen.GetId()))
}

type superseded struct {
	Generation int64     `json:"generation"`
	ID         string    `json:"generation_id"`
	At         time.Time `json:"at"`
}

func writeSuperseded(dir string, gen *agentv1.Generation, at time.Time) error {
	raw, err := json.Marshal(superseded{Generation: gen.GetNumber(), ID: gen.GetId(), At: at.UTC()})
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(dir, SupersededFile), raw)
}

// CheckSuperseded refuses to lead a control plane an agent showed a newer one
// leads, with what to do instead.
func CheckSuperseded(controlDir string) error {
	raw, err := os.ReadFile(filepath.Join(controlDir, SupersededFile)) //nolint:gosec // the control plane's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var s superseded
	_ = json.Unmarshal(raw, &s)
	return fmt.Errorf("a server showed on %s that a newer control plane leads, under generation %d, after a move, an undo or a restore, so this one doesn't lead again. "+
		"Stop Dockwell here for good with sudo systemctl disable --now dockwell. If that newer control plane is gone and this one should lead, remove %s and start it again",
		s.At.Format(time.DateTime), s.Generation, filepath.Join(controlDir, SupersededFile))
}

type awaitingProof struct {
	Move       string `json:"move"`
	Generation int64  `json:"generation"`
	ID         string `json:"generation_id"`
}

func writeAwaiting(controlDir string, a awaitingProof) error {
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(controlDir, AwaitingFile), raw)
}

// Await has a control plane a move brought here, whose old control server's
// answer was lost, take no writes and welcome no agent until one shows the
// move's generation with the install's MAC. Only the old control server hands
// that out, and only once the move committed, so its own agent arriving with it
// is the proof that it no longer leads (ADR 0126). It reports whether it waits.
func (l *Leader) Await(ctx context.Context) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(l.controlDir, AwaitingFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var a awaitingProof
	if err := json.Unmarshal(raw, &a); err != nil || a.Generation <= 0 || a.ID == "" {
		if err == nil {
			err = errors.New("it names no generation")
		}
		return false, fmt.Errorf("can't read %s, which says this control server waits for the old control server: %w. Remove it only once sudo dockwell role on the old control server prints agent and this machine's address",
			filepath.Join(l.controlDir, AwaitingFile), err)
	}
	l.mu.Lock()
	l.awaiting = &agentv1.Generation{Number: a.Generation, Id: a.ID}
	l.mu.Unlock()
	l.db.Fence("this control server waits for the old control server to show that the move finished")
	l.logger.WarnContext(ctx, "this control server takes no writes and leads no server until a server shows that the old control server finished the move. "+
		"It leads once the old control server's own agent reaches it", slog.String("move", a.Move), slog.Int64("generation", a.Generation))
	return true, nil
}

// proven lifts the wait once a server showed the move's generation.
func (l *Leader) proven(ctx context.Context, server string) {
	l.mu.Lock()
	if l.awaiting == nil {
		l.mu.Unlock()
		return
	}
	l.awaiting = nil
	l.mu.Unlock()
	if err := os.Remove(filepath.Join(l.controlDir, AwaitingFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		l.logger.ErrorContext(ctx, "can't remove the mark that this control server waits for the old control server", slog.String("error", err.Error()))
	}
	l.db.Lift()
	_ = l.db.Update(ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: l.now(), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionReceived, Subject: server,
			Detail: "A server showed that the old control server finished the move, so this control server leads",
		})
	})
	l.logger.InfoContext(ctx, "a server showed that the old control server finished the move, so this control server leads", slog.String("server", server))
}
