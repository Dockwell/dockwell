// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/updates"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
)

// Active names the single receipt that excludes local reconciliation. The
// per-change record survives release so a lost reply cannot repeat an install.
type engineWorker struct {
	mu   sync.Mutex
	life context.Context
	dir  string
}

type engineReceipt struct {
	Plan     *v1.HostDockerUpgrade
	Progress *v1.DockerUpgradeProgress
	Started  time.Time
	Ended    time.Time
}

func engineKey(change string) string { return fmt.Sprintf("engine-%x", sha256.Sum256([]byte(change))) }

func (w *engineWorker) folder(change string) string { return filepath.Join(w.dir, engineKey(change)) }

func (w *engineWorker) read(change string) (*engineReceipt, error) {
	return w.readFolder(engineKey(change))
}

func (w *engineWorker) readFolder(folder string) (*engineReceipt, error) {
	root, err := os.OpenRoot(w.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	b, err := root.ReadFile(filepath.Join(folder, "receipt"))
	if err != nil {
		return nil, err
	}
	r := new(engineReceipt)
	if json.Unmarshal(b, r) != nil || r.Plan.GetChangeId() == "" || engineKey(r.Plan.ChangeId) != folder || r.Plan.GetTransaction() == nil || r.Progress == nil {
		return nil, errors.New("docker upgrade receipt is unreadable. Check the agent data folder")
	}
	return r, nil
}

func (w *engineWorker) save(r *engineReceipt) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeDockerCleanupFile(filepath.Join(w.folder(r.Plan.ChangeId), "receipt"), b)
}
func (w *engineWorker) active() string { return filepath.Join(w.dir, "active") }

func (w *engineWorker) interrupted() (string, error) {
	entries, err := os.ReadDir(w.dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var change string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "engine-") {
			continue
		}
		r, err := w.readFolder(entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !r.Progress.Held {
			continue
		}
		if change != "" {
			return "", errors.New("several Docker upgrade receipts hold this server. Check the agent data folder")
		}
		change = r.Plan.ChangeId
	}
	return change, nil
}

func (cfg *Config) resumeEngine(ctx context.Context) error {
	if cfg.Dir == "" || cfg.Updates == nil || cfg.Docker == nil {
		return nil
	}
	w := &engineWorker{life: ctx, dir: filepath.Join(cfg.Dir, "engine-upgrades")}
	cfg.engineWorker = w
	b, err := os.ReadFile(w.active())
	if errors.Is(err, os.ErrNotExist) {
		// A crash after saving "installing" but before the marker must not
		// strand the receipt. Recover the marker before admitting any applies.
		change, findErr := w.interrupted()
		if findErr != nil || change == "" {
			return findErr
		}
		b = []byte(change)
		err = writeDockerCleanupFile(w.active(), b)
	}
	if err != nil {
		return err
	}
	cfg.unfinished.engine = true
	r, err := w.read(string(b))
	if err != nil {
		return err
	}
	if !r.Progress.Held {
		if err := os.Remove(w.active()); err != nil {
			return err
		}
		cfg.unfinished.releaseEngine()
		return syncCleanupDir(w.dir)
	}
	if r.Progress.Active || r.Progress.Phase == "recovering" {
		go cfg.followEngine(r)
	}
	return nil
}

func (cfg *Config) inventoryForUpgrade(ctx context.Context) ([]*v1.DockerUpgradeContainer, error) {
	refs := map[[2]string]resource.Ref{}
	if cfg.Desired != nil {
		for _, ref := range cfg.Desired.Refs() {
			if ref.Kind == "service" || ref.Kind == "container" {
				refs[[2]string{docker.Project(ref.Scope), ref.Name}] = ref
			}
		}
	}
	var out []*v1.DockerUpgradeContainer
	err := cfg.Docker.EachContainer(ctx, nil, func(s *docker.ContainerSummary) error {
		if !docker.IsFullID(s.ID) {
			return errors.New("the Docker engine returned an incomplete container ID. Refresh the inventory")
		}
		c, err := cfg.Docker.InspectContainer(ctx, s.ID)
		if err != nil {
			return err
		}
		if c.ID != s.ID {
			return fmt.Errorf("the Docker engine returned a different container for %s. Check its identity", s.ID)
		}
		l := c.Config.Labels
		project, service := l[docker.LabelProject], l[docker.LabelService]
		ref, managed := refs[[2]string{project, service}]
		managed = managed && s.ManagedServiceInstance()
		policy := cmp.Or(c.HostConfig.RestartPolicy.Name, "no")
		row := &v1.DockerUpgradeContainer{Id: c.ID, Name: strings.TrimPrefix(c.Name, "/"), Project: project, Effective: policy, Configured: policy, Managed: managed || l[docker.LabelIngress] != "", State: "stopped", StartedAt: c.State.StartedAt.UTC().Format(time.RFC3339Nano)}
		if managed {
			row.Service = service
			if ref.Kind == "service" {
				row.Environment = ref.Scope
			}
		}
		if cfg.RunControl != nil {
			configured, protected, err := cfg.RunControl.UpgradePolicy(c)
			if err != nil {
				return err
			}
			row.Configured = cmp.Or(configured, policy)
			row.ProtectedPrimary = protected
			if protected {
				row.Service = service
				row.Managed = true
			}
		}
		if c.State.Running {
			row.State = "running"
			row.Restarts = policy == "always" || policy == "unless-stopped"
		}
		if c.State.Paused {
			row.State = "paused"
		}
		if c.State.Restarting {
			row.State = "restarting"
		} else if changingEngineState(c.State.Status) {
			row.State = c.State.Status
		}
		out = append(out, row)
		return nil
	})
	slices.SortFunc(out, func(a, b *v1.DockerUpgradeContainer) int { return strings.Compare(a.Id, b.Id) })
	return out, err
}

func changingEngineState(state string) bool {
	return state == "restarting" || state == "removing" || state == "dead"
}

func (cfg *Config) planEngine(ctx context.Context, ask *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
	if cfg.engineWorker == nil {
		return nil, errors.New("upgrade this agent before upgrading Docker")
	}
	if ask.Control || cfg.ControlStore != "" {
		if err := cfg.checkControlStore(ctx); err != nil {
			return nil, err
		}
	}
	info, version, err := cfg.Docker.UpgradeInfo(ctx)
	if err != nil {
		return nil, err
	}
	u, err := cfg.Updates.PlanDockerUpgrade(ctx, version, ask.Version, ask.Major, info)
	if err != nil {
		return nil, err
	}
	// Download only at apply, before the final container inventory and
	// before writing a receipt that says the installer could have run.
	if ask.Operation == "start" && cfg.Updates.UsesDockerDNF() {
		if !sameEngineTransaction(u.Transaction, ask.Reviewed.GetTransaction()) {
			return nil, errors.New("the Docker RPMs changed. Nothing was installed. Plan again")
		}
		if err := cfg.Updates.StageDockerRPMs(ctx, u.Transaction.Packages); err != nil {
			return nil, err
		}
	}
	u.Control = ask.Control
	u.ChangeId = ask.Change
	u.Containers, err = cfg.inventoryForUpgrade(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range u.Containers {
		if changingEngineState(c.State) {
			return nil, fmt.Errorf("%s is changing state. Wait for it to settle and plan again", c.Name)
		}
	}
	if err := cfg.upgradeVolumes(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

func (cfg *Config) upgradeVolumes(ctx context.Context, u *v1.HostDockerUpgrade) error {
	volumes, err := cfg.Docker.VolumeInventory(ctx)
	if err != nil {
		return err
	}
	for _, volume := range volumes {
		u.Volumes = append(u.Volumes, volume.Name)
		if volume.Driver != "local" {
			return fmt.Errorf("volume %s uses %s and might not mount after the restart. Verify and migrate it before upgrading Docker", volume.Name, volume.Driver)
		}
	}
	slices.Sort(u.Volumes)
	return nil
}

// Compare the sorted package pins and container identities. Repository listings
// and timestamps are observations. Live-restore compares against the fresh
// StartedAt from immediately before dispatch, never the time in the preview.
func sameEnginePlan(a, b *v1.HostDockerUpgrade) bool {
	return a.Install.GetKind() == b.Install.GetKind() && a.Install.GetRepository() == b.Install.GetRepository() && slices.Equal(a.PermittedPackages, b.PermittedPackages) && a.From == b.From && a.To == b.To && a.Driver == b.Driver && a.Snapshotter == b.Snapshotter &&
		sameEngineTransaction(a.Transaction, b.Transaction) && slices.Equal(a.Volumes, b.Volumes) &&
		slices.EqualFunc(a.Containers, b.Containers, func(x, y *v1.DockerUpgradeContainer) bool {
			return x.Id == y.Id && x.State == y.State && x.Effective == y.Effective && x.Configured == y.Configured && x.ProtectedPrimary == y.ProtectedPrimary
		})
}

func sameEngineTransaction(a, b *v1.PackageInstall) bool {
	return a.GetKeepsRunning() == b.GetKeepsRunning() &&
		slices.EqualFunc(a.GetPackages(), b.GetPackages(), func(x, y *v1.PackageUpdate) bool {
			return x.Name == y.Name && x.Origin == y.Origin && x.Architecture == y.Architecture && x.Installed == y.Installed && x.Available == y.Available
		})
}

func (cfg *Config) startEngine(ctx context.Context, u *v1.HostDockerUpgrade) (retErr error) {
	w := cfg.engineWorker
	w.mu.Lock()
	defer w.mu.Unlock()
	if r, err := w.read(u.ChangeId); err == nil {
		if !sameEnginePlan(r.Plan, u) {
			return errors.New("the Docker receipt differs from this step. Review the change")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := w.folder(u.ChangeId)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	saved := false
	defer func() {
		if !saved && retErr != nil {
			// A refused step needs no manual release. Persist the verdict before
			// replying so a disconnected caller can distinguish it from a lost write.
			r := &engineReceipt{Plan: u, Progress: &v1.DockerUpgradeProgress{Phase: "refused", Problem: retErr.Error(), Fatal: true}}
			retErr = errors.Join(retErr, w.save(r))
		}
	}()
	if err := cfg.unfinished.reserveEngine(); err != nil {
		return err
	}
	defer func() {
		if !saved {
			cfg.unfinished.releaseEngine()
		}
	}()
	exact := u.To
	if u.Install.GetKind() == "docker.io" || u.Install.GetKind() == "moby-engine" {
		exact = ""
	}
	now, err := cfg.planEngine(ctx, &agentv1.UpgradeDocker{Operation: "start", Reviewed: u, Change: u.ChangeId, Version: exact, Control: u.Control})
	if err != nil {
		return err
	}
	if !sameEnginePlan(u, now) {
		return errors.New("The Docker packages, storage or containers changed. Nothing was installed. Plan again") //nolint:staticcheck // User-facing sentence case.
	}

	r := &engineReceipt{Plan: now, Started: time.Now(), Progress: &v1.DockerUpgradeProgress{Phase: "installing", Held: true, Active: true}}
	if err := w.save(r); err != nil {
		return err
	}
	if err := syncCleanupDir(w.dir); err != nil {
		return err
	}
	if err := writeDockerCleanupFile(w.active(), []byte(u.ChangeId)); err != nil {
		return err
	}
	saved = true
	err = cfg.Updates.StartDockerUnit(ctx, engineKey(u.ChangeId), dir, u.Transaction.Packages)
	if err != nil {
		r.Progress.Problem = err.Error()
	}
	go cfg.followEngine(r)
	return nil
}

func recoveryCommand(u *v1.HostDockerUpgrade) string {
	args := []string{"apt-get", "install", "--allow-downgrades"}
	for _, p := range u.Transaction.Packages {
		if p.Installed != "" {
			args = append(args, p.Name+"="+p.Installed)
		}
	}
	return strings.Join(args, " ")
}

// followEngine belongs to the agent lifetime, never a call or stream. A missing
// exit file requires independent confirmation of every pin from the package database.
func (cfg *Config) followEngine(r *engineReceipt) {
	w := cfg.engineWorker
	ctx := w.life
	p, u := r.Progress, r.Plan
	fail := func(err error) {
		if ctx.Err() != nil {
			return
		}
		p.Phase = "failed"
		p.Fatal = true
		p.Problem = err.Error()
		if cfg.Updates.UsesDockerDNF() {
			p.Recovery = cfg.Updates.DockerRecovery(ctx, engineKey(u.ChangeId))
		} else {
			p.Recovery = recoveryCommand(u)
		}
		if err := w.save(r); err != nil {
			cfg.Logger.Error("cannot save Docker's upgrade failure", "error", err)
		}
	}
	for p.Active {
		active, err := (updates.Systemd{Reader: cfg.Updates}).Active(ctx, engineKey(u.ChangeId))
		if err != nil || active {
			if !sleep(ctx, time.Second) {
				return
			}
			continue
		}
		result, err := os.ReadFile(filepath.Join(w.folder(u.ChangeId), "exit"))
		p.Active = false
		switch {
		case errors.Is(err, os.ErrNotExist):
			if checkErr := cfg.Updates.CheckDockerPins(ctx, u.Transaction.GetPackages()); checkErr != nil {
				fail(fmt.Errorf("the Docker install ended without a receipt. Check the packages and the engine before releasing the hold. %w", checkErr))
				return
			}
			p.Problem = ""
		case err != nil:
			fail(err)
			return
		case strings.TrimSpace(string(result)) != "0":
			p.Problem = "The install failed. Check the package log before releasing the hold"
		case cfg.Updates.UsesDockerDNF():
			// A successful dnf exit can also mean nothing needed updating.
			// Verify all reviewed RPMs, including the CLI and plugins.
			if checkErr := cfg.Updates.CheckDockerPins(ctx, u.Transaction.GetPackages()); checkErr != nil {
				p.Problem = checkErr.Error()
			}
		}
		r.Ended = time.Now()
		p.Phase = "recovering"
		if err := w.save(r); err != nil {
			fail(err)
			return
		}
	}
	for {
		if p.EngineReady == 0 {
			probe, cancel := context.WithDeadline(ctx, r.Ended.Add(2*time.Minute))
			err := cfg.checkEngine(probe, u, false)
			cancel()
			if err != nil {
				if time.Since(r.Ended) >= 2*time.Minute {
					fail(fmt.Errorf("%w. %s", err, cfg.Updates.EngineLog(ctx)))
					return
				}
				if !sleep(ctx, time.Second) {
					return
				}
				continue
			}
			p.EngineReady = time.Now().Unix()
			p.RestartSeconds = uint32(min(86400, max(1, time.Since(r.Started)/time.Second)))
			if err := w.save(r); err != nil {
				fail(err)
				return
			}
		}
		notes, err := cfg.restoreEngine(ctx, u, true)
		p.Notes = notes
		if err == nil {
			if p.Problem != "" {
				fail(errors.New(p.Problem))
				return
			}
			p.Phase = "ready"
			if err := w.save(r); err != nil {
				fail(err)
			}
			return
		}
		if !errors.Is(err, errEngineWaiting) || time.Since(time.Unix(p.EngineReady, 0)) >= 5*time.Minute {
			var waiting *engineWait
			if errors.As(err, &waiting) && waiting.was.Environment != "" {
				p.FailedService = &v1.ResourceRef{Kind: "service", Scope: waiting.was.Environment, Name: waiting.was.Service}
			}
			// A service that cannot start may need a deploy. Report its failure
			// separately if Docker and every recorded identity still check out.
			if p.Problem != "" || cfg.checkEngine(ctx, u, false) != nil || cfg.checkEngineIDs(ctx, u) != nil {
				fail(err)
				return
			}
			p.Phase, p.Problem, p.Fatal = "ready", err.Error(), true
			if saveErr := w.save(r); saveErr != nil {
				fail(saveErr)
			}
			return
		}
		if !sleep(ctx, time.Second) {
			return
		}
	}
}

func (cfg *Config) checkEngine(ctx context.Context, u *v1.HostDockerUpgrade, release bool) error {
	if err := cfg.Docker.EngineResponds(ctx); err != nil {
		return fmt.Errorf("the Docker engine does not answer: %w", err)
	}
	info, version, err := cfg.Docker.UpgradeInfo(ctx)
	if err != nil {
		return err
	}
	matches := func(want string) bool {
		return want != "" && (version == want || strings.HasPrefix(version, want+"-") || strings.HasPrefix(version, want+"+"))
	}
	if !matches(u.To) && (!release || !matches(u.From)) {
		return fmt.Errorf("the Docker engine runs %s instead of %s. Check the installation", version, u.To)
	}
	if info.Driver != u.Driver || info.Snapshotter() != u.Snapshotter {
		return fmt.Errorf("the Docker storage changed from %s/%s to %s/%s. Restore the original store before releasing the hold", u.Driver, u.Snapshotter, info.Driver, info.Snapshotter())
	}
	return nil
}

var errEngineWaiting = errors.New("waiting for Docker recovery")

type engineWait struct {
	was   *v1.DockerUpgradeContainer
	state string
}

func (w *engineWait) Unwrap() error { return errEngineWaiting }

func (w *engineWait) Error() string {
	advice := "Check the container logs"
	if w.was.ProtectedPrimary {
		advice = "Check its supervisor and database lease"
	}
	return fmt.Sprintf("%s is %s and should be %s. %s", w.was.Name, w.state, w.was.State, advice)
}

func (cfg *Config) restoreEngine(ctx context.Context, u *v1.HostDockerUpgrade, act bool) ([]string, error) {
	rows, err := cfg.inventoryForUpgrade(ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string]*v1.DockerUpgradeContainer{}
	for _, row := range rows {
		ids[row.Id] = row
	}
	for _, row := range rows {
		if row.Managed && !slices.ContainsFunc(u.Containers, func(c *v1.DockerUpgradeContainer) bool { return c.Id == row.Id }) {
			return nil, fmt.Errorf("%s has an unexpected replacement %s. Check its identity before releasing the hold", row.Name, row.Id)
		}
	}
	var notes []string
	for _, was := range u.Containers {
		row := ids[was.Id]
		if row == nil {
			return notes, fmt.Errorf("%s (%s) disappeared. Check the container before releasing the hold", was.Name, was.Id)
		}
		// Restore every stable managed container on the first pass. Docker
		// owns external restarts, and only the verification pass needs to wait.
		if changingEngineState(row.State) {
			if was.Managed && !act {
				return notes, &engineWait{was, row.State}
			}
			continue
		}
		if u.Transaction.KeepsRunning && was.State != "stopped" && row.StartedAt != was.StartedAt {
			return notes, fmt.Errorf("%s restarted despite live-restore. Check Docker's logs", was.Name)
		}
		if was.State == row.State {
			continue
		}
		if !was.Managed {
			notes = append(notes, fmt.Sprintf("%s is %s. Docker manages this container", was.Name, row.State))
			continue
		}
		if act && (was.ProtectedPrimary || row.ProtectedPrimary) {
			// Continue restoring unrelated services while the database supervisor checks the lease.
			continue
		}
		if !act {
			return notes, &engineWait{was, row.State}
		}
		if row.State == "paused" {
			if err := cfg.Docker.UnpauseContainer(ctx, was.Id); err != nil {
				return notes, err
			}
		}
		if was.State == "stopped" {
			if err := cfg.Docker.StopContainer(ctx, was.Id, 30*time.Second); err != nil {
				return notes, err
			}
			notes = append(notes, was.Name+" was stopped again")
		} else {
			if row.State == "stopped" {
				if err := cfg.Docker.StartContainer(ctx, was.Id); err != nil {
					return notes, err
				}
			}
			if was.State == "paused" {
				if err := cfg.Docker.PauseContainer(ctx, was.Id); err != nil {
					return notes, err
				}
			}
		}
	}
	if act {
		final, err := cfg.restoreEngine(ctx, u, false)
		return slices.Compact(append(notes, final...)), err
	}
	return notes, nil
}

// closeUndispatched closes the window between the control plane recording a
// dispatch and the agent receiving it. With no local receipt, no marker and
// no unit, record a durable refusal under the same lock as startEngine. A late
// start can then only read that refusal. Never reconstruct a damaged receipt.
func (cfg *Config) closeUndispatched(ctx context.Context, ask *agentv1.UpgradeDocker) error {
	w := cfg.engineWorker
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.read(ask.Change); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if ask.Change == "" || ask.Reviewed.GetChangeId() != ask.Change || ask.Reviewed.GetTransaction() == nil {
		return errors.New("the Docker engine has no receipt for this change. Check the server")
	}
	if _, err := os.Stat(w.active()); !errors.Is(err, os.ErrNotExist) {
		return errors.New("the Docker engine has an outstanding upgrade. Check the agent's receipts")
	}
	units := updates.Systemd{Reader: cfg.Updates}
	if active, err := units.Active(ctx, engineKey(ask.Change)); !units.Has() || err != nil || active {
		return errors.New("the Docker upgrade unit may still be active. Check systemd before releasing the hold")
	}
	if err := os.MkdirAll(w.dir, 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(w.folder(ask.Change), 0o700); err != nil {
		return err
	}
	if err := w.save(&engineReceipt{Plan: ask.Reviewed, Progress: &v1.DockerUpgradeProgress{Phase: "refused", Fatal: true, Problem: "The upgrade never reached this agent"}}); err != nil {
		return err
	}
	return syncCleanupDir(w.dir)
}

// Check identity independently of application state. A crash-looping service
// must be deployable once the engine and its original containers are present.
func (cfg *Config) checkEngineIDs(ctx context.Context, u *v1.HostDockerUpgrade) error {
	seen := make(map[string]bool, len(u.Containers))
	for _, row := range u.Containers {
		seen[row.Id] = false
	}
	if err := cfg.Docker.EachContainer(ctx, nil, func(row *docker.ContainerSummary) error {
		if _, ok := seen[row.ID]; ok {
			seen[row.ID] = true
		} else if row.ManagedServiceInstance() && slices.ContainsFunc(u.Containers, func(was *v1.DockerUpgradeContainer) bool {
			return was.Managed && was.Project == row.Labels[docker.LabelProject] && was.Service == row.Labels[docker.LabelService]
		}) {
			return fmt.Errorf("unexpected replacement %s. Check its identity before releasing the hold", row.ID)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, row := range u.Containers {
		if !seen[row.Id] {
			return fmt.Errorf("%s (%s) disappeared or was replaced. Check the container before releasing the hold", row.Name, row.Id)
		}
	}
	return nil
}

func (cfg *Config) verifyEngine(ctx context.Context, ask *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
	change := ask.Change
	manual := ask.Operation == "verify" || ask.Reviewed != nil
	w := cfg.engineWorker
	w.mu.Lock()
	defer w.mu.Unlock()
	r, err := w.read(change)
	if err != nil {
		return nil, err
	}
	if r.Progress.Active || r.Progress.Phase == "recovering" {
		return nil, errors.New("the Docker transaction is still active. Wait for recovery before checking again")
	}
	if err := cfg.checkEngine(ctx, r.Plan, manual); err != nil {
		return nil, err
	}
	if err := cfg.checkEngineIDs(ctx, r.Plan); err != nil {
		return nil, err
	}
	if ask.Operation == "release" && r.Progress.Held {
		b, err := os.ReadFile(w.active())
		if err != nil || string(b) != change {
			return nil, errors.New("another Docker receipt holds this server. Check its change")
		}
		r.Progress.Held = false
		r.Progress.Phase = "released"
		if ask.HealthProblem != "" {
			r.Progress.Fatal = true
			r.Progress.Problem = ask.HealthProblem
		}
		if err := w.save(r); err != nil {
			return nil, err
		}
		if err := os.Remove(w.active()); err != nil {
			return nil, err
		}
		if err := syncCleanupDir(w.dir); err != nil {
			return nil, err
		}
		cfg.unfinished.releaseEngine()
	}
	r.Plan.Progress = r.Progress
	return r.Plan, nil
}

func (c *calls) engineCall(ctx context.Context, d *agentv1.DesiredResource, apply bool) *agentv1.CallResult {
	ask := d.GetUpgradeDocker()
	ref := resourcepb.FromRef(d.GetResource())
	cfg := &c.cfg
	if cfg.engineWorker == nil || ref.Kind != "server.host" || ref.Scope != c.server {
		return callFailed(errors.New("this agent cannot upgrade Docker on that host. Check the server and upgrade the agent"))
	}
	var u *v1.HostDockerUpgrade
	var err error
	switch {
	case !apply && ask.Operation == "plan":
		u, err = cfg.planEngine(ctx, ask)
	case !apply && ask.Operation == "status":
		var r *engineReceipt
		cfg.engineWorker.mu.Lock()
		r, err = cfg.engineWorker.read(ask.Change)
		cfg.engineWorker.mu.Unlock()
		if err == nil {
			u = r.Plan
			u.Progress = r.Progress
		}
	case apply && ask.Operation == "seal":
		err = cfg.closeUndispatched(ctx, ask)
	case !apply && ask.Operation == "verify":
		u, err = cfg.verifyEngine(ctx, ask)
	case apply && ask.Operation == "release":
		_, err = cfg.verifyEngine(ctx, ask)
	case apply && ask.Operation == "start" && ask.Change != "" && ask.Reviewed.GetChangeId() == ask.Change:
		err = cfg.startEngine(ctx, ask.Reviewed)
	default:
		err = errors.New("unknown Docker upgrade step. Plan again")
	}
	if err != nil {
		return callFailed(err)
	}
	if apply {
		return &agentv1.CallResult{Result: &agentv1.CallResult_Apply{Apply: &agentv1.ApplyResult{}}}
	}
	return &agentv1.CallResult{Result: &agentv1.CallResult_Plan{Plan: &agentv1.PlanResult{Steps: []*v1.PlanStep{{DockerUpgrade: u}}}}}
}
