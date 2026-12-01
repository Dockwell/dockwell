// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// GenerationFile holds, in the agent's folder, the highest generation of a
// control plane the agent has seen, which it follows no control plane below
// (ADR 0126).
const GenerationFile = "control-generation.json"

// MovedFolder holds, in the agent's folder of an old control server, what a
// move left there: the sealed copy of its control plane, and until the move
// is confirmed, the key that opens it (ADR 0126).
const MovedFolder = "control-moved"

// generations keeps the highest generation the agent has seen.
type generations struct {
	path string
	mu   sync.Mutex
	seen *agentv1.Generation
}

type keptGeneration struct {
	Number int64  `json:"number"`
	ID     string `json:"id"`
	MAC    []byte `json:"mac"`
}

// loadGenerations reads what dir keeps. An agent with no folder keeps nothing,
// and follows any control plane its certificate trusts.
func loadGenerations(dir string) (*generations, error) {
	g := &generations{}
	if dir == "" {
		return g, nil
	}
	g.path = filepath.Join(dir, GenerationFile)
	raw, err := os.ReadFile(g.path)
	if errors.Is(err, fs.ErrNotExist) {
		return g, nil
	}
	if err != nil {
		return nil, err
	}
	var k keptGeneration
	if err := json.Unmarshal(raw, &k); err != nil {
		return nil, fmt.Errorf("can't read %s: %w. It names the newest control plane this server follows; remove it only if no control plane was moved or restored", g.path, err)
	}
	if k.Number > 0 {
		g.seen = &agentv1.Generation{Number: k.Number, Id: k.ID, Mac: k.MAC}
	}
	return g, nil
}

// Seen is the highest generation seen, or nil.
func (g *generations) Seen() *agentv1.Generation {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.seen
}

// errLowerGeneration is a control plane below the generation the agent follows.
type errLowerGeneration struct{ offered, seen *agentv1.Generation }

func (e errLowerGeneration) Error() string {
	if e.offered.GetNumber() == 0 {
		return fmt.Sprintf("the control plane here says no generation, and this server follows generation %d, so it isn't followed. "+
			"Update Dockwell on that control server, or point this server at the one that leads with sudo dockwell agent repoint <url>", e.seen.GetNumber())
	}
	return fmt.Sprintf("the control plane here leads under generation %d (%s), and this server follows generation %d (%s), which a move or a restore made since, so it isn't followed. "+
		"Stop that control server for good, or point this server at the one that leads with sudo dockwell agent repoint <url>",
		e.offered.GetNumber(), e.offered.GetId(), e.seen.GetNumber(), e.seen.GetId())
}

// Accept follows a control plane that leads under offered when it is no lower
// than what the agent has seen, and keeps offered when it is higher.
func (g *generations) Accept(offered *agentv1.Generation) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := g.seen
	switch {
	case seen == nil:
		if offered.GetNumber() == 0 {
			return nil
		}
	case offered.GetNumber() < seen.GetNumber(),
		offered.GetNumber() == seen.GetNumber() && offered.GetId() != seen.GetId():
		return errLowerGeneration{offered: offered, seen: seen}
	case offered.GetNumber() == seen.GetNumber():
		return nil
	}
	return g.keepLocked(offered)
}

// Raise keeps gen when it is higher than what the agent has seen, as a move
// says where the control plane went.
func (g *generations) Raise(gen *agentv1.Generation) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if gen.GetNumber() <= g.seen.GetNumber() {
		return nil
	}
	return g.keepLocked(gen)
}

func (g *generations) keepLocked(gen *agentv1.Generation) error {
	if g.path != "" {
		raw, err := json.Marshal(keptGeneration{Number: gen.GetNumber(), ID: gen.GetId(), MAC: gen.GetMac()})
		if err != nil {
			return err
		}
		if err := writeFileAtomic(g.path, raw, 0o600); err != nil {
			return fmt.Errorf("can't keep the control plane's generation in %s: %w. Check that the agent's data folder is writable", g.path, err)
		}
	}
	g.seen = &agentv1.Generation{Number: gen.GetNumber(), Id: gen.GetId(), Mac: gen.GetMac()}
	return nil
}

// KeepGeneration writes gen as the highest generation the agent in dir has seen,
// as a move does on the old control server before its agent starts (ADR 0126).
func KeepGeneration(dir string, gen *agentv1.Generation) error {
	g, err := loadGenerations(dir)
	if err != nil {
		return err
	}
	return g.Raise(gen)
}

// errMoved ends a session whose control plane moved, so the next one connects
// to where it went.
var errMoved = errors.New("the control plane moved")

// endControlWayBack drops the key that undoes a move on the old control server,
// and reports whether there was one.
func endControlWayBack(dir, moveID string) (bool, error) {
	if dir == "" || moveID == "" || strings.ContainsAny(moveID, `/\.`) {
		return false, errors.New("say which move's way back to end")
	}
	err := os.Remove(filepath.Join(dir, MovedFolder, moveID+".key"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("can't drop the key that undoes the move: %w", err)
	}
	return true, nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// followMove keeps where a move took the control plane: the generation first,
// so no control plane below it is followed from now on, then the address.
func followMove(cfg Config, moved *agentv1.ControlMoved) error {
	if err := validControlURL(moved.GetControlUrl()); err != nil {
		return err
	}
	if err := cfg.generations.Raise(moved.GetGeneration()); err != nil {
		return err
	}
	cfg.Identity.SetControlURL(moved.GetControlUrl())
	if cfg.Dir == "" {
		return nil
	}
	return cfg.Identity.Save(cfg.Dir)
}

func validControlURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("the control plane named %q as where it went, which isn't an https URL", raw)
	}
	return nil
}
