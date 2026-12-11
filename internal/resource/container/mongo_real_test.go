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
// Dockwell recovers on its own, reports the retry, and leaves MongoDB running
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
	// bind with EADDRINUSE (exit code 48). When PID 1 exits, the container's
	// PID namespace tears down the background listener, and on the next start
	// /data/db/WiredTiger already exists so docker-entrypoint.sh skips initdb.
	const holdPort = `rm -f /tmp/port-held
HOME=/tmp mongosh --quiet --norc --nodb --eval '
  const fs = require("fs");
  const net = require("net");
  const s = net.createServer();
  s.listen(27017, "127.0.0.2", () => {
    fs.writeFileSync("/tmp/port-held", "ok");
  });
  setTimeout(() => process.exit(0), 60000);
' </dev/null >/dev/null 2>&1 &
for _dw_i in $(seq 1 100); do
  if [ -f /tmp/port-held ]; then
    break
  fi
  sleep 0.2
done
`
	if err := os.WriteFile(filepath.Join(initDir, "hold-port.sh"), []byte(holdPort), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		restart resourcev1.RestartPolicy
	}{
		{"restart-no", resourcev1.RestartPolicy_RESTART_POLICY_NO},
		{"restart-unless-stopped", resourcev1.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED},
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
					Test:        []string{"CMD-SHELL", `HOME=/tmp exec mongosh --quiet --norc --eval "quit(db.adminCommand('ping').ok ? 0 : 1)"`},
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
			var mu sync.Mutex
			var retries []resource.FirstStartRetry
			ctx := resource.WithOutcome(t.Context(), func(o resource.Outcome) {
				if o.FirstStartRetry != nil {
					mu.Lock()
					retries = append(retries, *o.FirstStartRetry)
					mu.Unlock()
				}
			})
			if err := l.Apply(ctx, plan[0], spec); err != nil {
				t.Fatalf("Apply failed instead of recovering from exit code 48: %v", err)
			}
			mu.Lock()
			got := append([]resource.FirstStartRetry(nil), retries...)
			mu.Unlock()
			if len(got) == 0 || got[0].ExitCode != 48 {
				t.Fatalf("reported first-start retries = %+v, want at least one retry for exit code 48", got)
			}
			c, err := client.ServiceContainer(t.Context(), project, "db")
			if err != nil {
				t.Fatal(err)
			}
			if !c.State.Running || c.State.Health == nil || c.State.Health.Status != "healthy" {
				t.Fatalf("container after recovery: running=%t health=%+v", c.State.Running, c.State.Health)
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
