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
	l.supersede(ctx, server, seen)
	return true
}

func (l *Leader) supersede(ctx context.Context, server string, seen *agentv1.Generation) {
	l.mu.Lock()
	already := l.superseded != nil
	if !already {
		l.superseded = seen
	}
	l.mu.Unlock()
	if already {
		return
	}
	why := fmt.Sprintf("a newer control plane leads, under generation %d", seen.GetNumber())
	l.db.Fence(why)
	if err := writeSuperseded(l.controlDir, seen, l.now()); err != nil {
		l.logger.ErrorContext(ctx, "can't keep that a newer control plane leads", slog.String("error", err.Error()))
	}
	_ = l.db.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: l.now(), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionSuperseded, Subject: server,
			Detail: fmt.Sprintf("A server showed that a newer control plane leads it, under generation %d, so this one stopped leading", seen.GetNumber()),
		})
	})
	l.logger.ErrorContext(ctx, "a server showed that a newer control plane leads, after a move or a restore, so this one stopped leading and takes no writes. "+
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
	return fmt.Errorf("a server showed on %s that a newer control plane leads, under generation %d, after a move or a restore, so this one doesn't lead again. "+
		"Stop Dockwell here for good with sudo systemctl disable --now dockwell. If that newer control plane is gone and this one should lead, remove %s and start it again",
		s.At.Format(time.DateTime), s.Generation, filepath.Join(controlDir, SupersededFile))
}
