// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/service"
)

// On a real MongoDB container whose first start hits exit code 48 (Address
// already in use) right after its init script finishes (docker-library/mongo#730),
// Dockwell recovers on its own and leaves the same MongoDB container running
// and answering with root authentication enabled, for both restart: no and
// restart: unless-stopped (#1161).
func TestMongoDBFirstStartExit48RecoversOnRealDocker(t *testing.T) {
	client := dockertest.Real(t)
	const image = "mongo:8.0"
	if err := client.PullImage(t.Context(), image, nil); err != nil {
		t.Fatal(err)
	}
	// Create a world-traversable directory directly under the OS temp dir so
	// the image's non-root mongodb user can source the init script.
	initDir, err := os.MkdirTemp("", "dockwell-mongo-48-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(initDir) })
	if err := os.Chmod(initDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initDir, err = filepath.EvalSymlinks(initDir)
	if err != nil {
		t.Fatal(err)
	}
	// During first-start init only, bind 127.0.0.2:27017 in the background.
	// That does not conflict with the temporary mongod on 127.0.0.1:27017, so
	// root-user creation and WiredTiger shutdown finish cleanly, and then the
	// real mongod (--bind_ip_all on 0.0.0.0:27017) deterministically fails to
	// bind with EADDRINUSE (exit code 48). If the listener fails or misses its
	// handshake, exit 1 immediately so a broken fixture fails the test loudly.
	const holdPort = `rm -f /tmp/port-held /tmp/hold-port.log
HOME=/tmp mongosh --quiet --norc --nodb --eval '
  const fs = require("fs");
  const net = require("net");
  const s = net.createServer();
  s.on("error", (err) => {
    console.error("hold-port listen error:", err);
    process.exit(1);
  });
  s.listen(27017, "127.0.0.2", () => {
    fs.writeFileSync("/tmp/port-held", "ok");
  });
  setTimeout(() => process.exit(0), 60000);
' </dev/null >/tmp/hold-port.log 2>&1 &
_dw_pid=$!
for _dw_i in $(seq 1 100); do
  if [ -f /tmp/port-held ]; then
    break
  fi
  if ! kill -0 "$_dw_pid" 2>/dev/null; then
    cat /tmp/hold-port.log >&2
    echo "hold-port listener exited before signaling readiness" >&2
    exit 1
  fi
  sleep 0.2
done
if [ ! -f /tmp/port-held ]; then
  cat /tmp/hold-port.log >&2
  echo "hold-port listener did not signal readiness" >&2
  exit 1
fi
`
	if err := os.WriteFile(filepath.Join(initDir, "hold-port.sh"), []byte(holdPort), 0o644); err != nil {
		t.Fatal(err)
	}

	// Probe the final mongod via the container's non-loopback bridge IP with
	// root authentication. The temporary init server binds only 127.0.0.1:27017
	// without auth, so this healthcheck can never pass until the final server
	// is up and serving on the bridge network.
	const bridgeReadyCheck = `HOME=/tmp exec mongosh --quiet --norc --nodb --eval '
const os = require("os");
const ip = Object.values(os.networkInterfaces()).flat().find((a) => a && a.family === "IPv4" && !a.internal)?.address;
if (!ip) quit(1);
const conn = new Mongo("mongodb://root:the-administrators@" + ip + ":27017/admin");
quit(conn.getDB("admin").adminCommand({ ping: 1 }).ok ? 0 : 1);
'`

	for _, tc := range []struct {
		name           string
		restart        resourcev1.RestartPolicy
		observeOutcome bool
	}{
		{"restart-no", resourcev1.RestartPolicy_RESTART_POLICY_NO, true},
		// Policy restarts are tested without attaching an outcome callback so
		// verification relies on Docker's own events, logs, and container state.
		{"restart-unless-stopped", resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := dockertest.Scope(t)
			project := docker.Project(scope)
			dockertest.Cleanup(t, client, project)
			rt := &container.Docker{Client: client, Soak: -1}
			l := resource.Local{Drivers: resource.NewRegistry(&service.Driver{Containers: container.Driver{Runtime: rt}})}
			ref := resource.Ref{Kind: service.Kind, Scope: scope, Name: "db"}
			spec := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image:   image,
				Restart: tc.restart,
				Env: map[string]string{
					"MONGO_INITDB_ROOT_USERNAME": "root",
					"MONGO_INITDB_ROOT_PASSWORD": "the-administrators",
				},
				Mounts: []*resourcev1.Mount{
					{Source: &resourcev1.Mount_HostPath{HostPath: initDir}, Target: "/docker-entrypoint-initdb.d", ReadOnly: true},
				},
				Healthcheck: &resourcev1.Healthcheck{
					Test:        []string{"CMD-SHELL", bridgeReadyCheck},
					Interval:    "1s",
					Timeout:     "5s",
					Retries:     30,
					StartPeriod: "30s",
				},
			}}}
			plan, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, Spec: spec}})
			if err != nil {
				t.Fatal(err)
			}

			beforeApply := time.Now().Add(-time.Second)
			var mu sync.Mutex
			var retries []resource.FirstStartRetry
			ctx := t.Context()
			if tc.observeOutcome {
				ctx = resource.WithOutcome(ctx, func(o resource.Outcome) {
					if o.FirstStartRetry != nil {
						mu.Lock()
						retries = append(retries, *o.FirstStartRetry)
						mu.Unlock()
					}
				})
			}
			if err := l.Apply(ctx, plan[0], spec); err != nil {
				t.Fatalf("Apply failed instead of recovering from exit code 48: %v", err)
			}
			if tc.observeOutcome {
				mu.Lock()
				got := append([]resource.FirstStartRetry(nil), retries...)
				mu.Unlock()
				if len(got) == 0 || got[0].ExitCode != 48 {
					t.Fatalf("reported first-start retries = %+v, want at least one retry for exit code 48", got)
				}
			}

			c, err := client.ServiceContainer(t.Context(), project, "db")
			if err != nil {
				t.Fatal(err)
			}
			if !c.State.Running || c.State.Health == nil || c.State.Health.Status != "healthy" {
				t.Fatalf("container after recovery: running=%t health=%+v", c.State.Running, c.State.Health)
			}
			if tc.restart == resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED && c.RestartCount < 1 {
				t.Fatalf("restart-policy container RestartCount = %d, want >= 1", c.RestartCount)
			}

			// Assert from Docker's own events and bounded log that the first
			// invocation exited with code 48 from the init-complete bind race,
			// and that the exact same container returned on a second start.
			events, err := client.ContainerEvents(t.Context(), c.ID, beforeApply, time.Now().Add(2*time.Second))
			if err != nil {
				t.Fatalf("ContainerEvents: %v", err)
			}
			var firstStart, firstDie, secondStart docker.ContainerEvent
			for _, ev := range events {
				switch {
				case ev.Action == "start" && firstStart.At.IsZero():
					firstStart = ev
				case ev.Action == "die" && !firstStart.At.IsZero() && firstDie.At.IsZero():
					firstDie = ev
				case ev.Action == "start" && !firstDie.At.IsZero() && secondStart.At.IsZero():
					secondStart = ev
				}
			}
			if firstStart.At.IsZero() || firstDie.At.IsZero() {
				t.Fatalf("expected initial start+die events for container %s, got %+v", c.ID, events)
			}
			if !firstDie.HasExitCode || firstDie.ExitCode != 48 {
				t.Fatalf("first die event = %+v, want exit code 48", firstDie)
			}
			if secondStart.At.IsZero() {
				t.Fatalf("expected same container %s to start again after first die, events=%+v", c.ID, events)
			}
			logReader, err := client.ContainerLogs(t.Context(), c.ID, c.Config.Tty, docker.LogOptions{Since: firstStart.At, Until: firstDie.At})
			if err != nil {
				t.Fatalf("ContainerLogs for first run: %v", err)
			}
			matched := container.MongoInitBindFailure(logReader)
			_ = logReader.Close()
			if !matched {
				t.Fatalf("first run bounded log [%s..%s] did not match MongoDB init-complete + port 27017 bind failure", firstStart.At, firstDie.At)
			}

			var out, errs bytes.Buffer
			run, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			code, err := client.Exec(run, c.ID, []string{
				"mongosh", "--quiet", "--norc",
				"-u", "root", "-p", "the-administrators", "--authenticationDatabase", "admin",
				"--eval", `print(db.adminCommand({ ping: 1 }).ok)`,
			}, docker.Streams{Stdout: &out, Stderr: &errs})
			if err != nil {
				t.Fatal(err)
			}
			if said := strings.TrimSpace(errs.String() + out.String()); code != 0 || !strings.HasSuffix(said, "1") {
				t.Errorf("root ping after recovery failed (code %d): %s", code, said)
			}
		})
	}
}
