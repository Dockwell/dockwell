// SPDX-License-Identifier: AGPL-3.0-only

package dockertest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/dockwell/dockwell/internal/catalog/snapshot"
	"github.com/dockwell/dockwell/internal/docker"
)

// CatalogRedis reads the pinned image and rendered command from the bundled recipe.
func CatalogRedis(t testing.TB, password string) (string, []string) {
	t.Helper()
	raw, err := fs.ReadFile(snapshot.Entries(), "redis.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var entry struct{ Compose string }
	if err := yaml.Unmarshal(raw, &entry); err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Image   string
			Command []string
		}
	}
	if err := yaml.Unmarshal([]byte(entry.Compose), &compose); err != nil {
		t.Fatal(err)
	}
	service := compose.Services["redis"]
	if service.Image == "" || len(service.Command) == 0 {
		t.Fatal("the catalog Redis entry has no pinned image or command")
	}
	for i, arg := range service.Command {
		service.Command[i] = strings.ReplaceAll(arg, "${REDIS_PASSWORD}", password)
	}
	return service.Image, service.Command
}

// ReportCacheReplica prints replication status, data file permissions and the
// standby log before the real Docker fixture removes its containers and volumes.
func ReportCacheReplica(t testing.TB, primary, standby *docker.Client, primaryID, standbyID, password string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
	defer cancel()
	report := func(c *docker.Client, id, label string, cmd []string, input string) bool {
		t.Helper()
		var out bytes.Buffer
		code, err := c.Exec(ctx, id, cmd, docker.Streams{Stdin: strings.NewReader(input), Stdout: &out, Stderr: &out})
		t.Logf("%s (exit %d, %v):\n%s", label, code, err, strings.ReplaceAll(out.String(), password, "[redacted]"))
		return err == nil && code == 0
	}
	const info = `IFS= read -r REDISCLI_AUTH
export REDISCLI_AUTH
cli=redis-cli
command -v valkey-cli >/dev/null 2>&1 && cli=valkey-cli
exec "$cli" --raw INFO replication`
	cmd := []string{"sh", "-ceu", info}
	report(primary, primaryID, "primary INFO replication", cmd, password+"\n")
	report(standby, standbyID, "standby INFO replication", cmd, password+"\n")
	const permissions = `for file in /data /data/.dockwell-replica /data/.dockwell-replica/* /data/appendonlydir /data/appendonlydir/*; do
  if [ -e "$file" ]; then ls -ldn "$file"; fi
done`
	modeCmd := []string{"sh", "-ceu", permissions}
	if !report(standby, standbyID, "standby data permissions", modeCmd, "") {
		// An exited standby cannot exec. Inspect the same volume in a
		// networkless container with the data mounted read-only.
		if c, err := standby.InspectContainer(ctx, standbyID); err == nil {
			for _, mount := range c.Mounts {
				if mount.Type != "volume" || mount.Name == "" || mount.Destination != "/data" {
					continue
				}
				probe, err := standby.CreateContainer(ctx, "", &docker.CreateRequest{
					Config: docker.Config{Image: c.Config.Image, Entrypoint: []string{"sleep"}, Cmd: []string{"15"}},
					HostConfig: docker.HostConfig{NetworkMode: "none", Mounts: []docker.Mount{{
						Type: "volume", Source: mount.Name, Target: "/data", ReadOnly: true,
					}}},
				})
				if err != nil {
					t.Logf("open the stopped standby volume: %v", err)
					break
				}
				if err := standby.StartContainer(ctx, probe); err != nil {
					t.Logf("start the stopped standby volume inspection: %v", err)
				} else {
					report(standby, probe, "standby volume permissions", modeCmd, "")
				}
				cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
				_ = standby.RemoveContainer(cleanup, probe, true)
				stop()
				break
			}
		}
	}
	logs, err := standby.ContainerLogs(ctx, standbyID, false, docker.LogOptions{Tail: 60, MaxBytes: 64 << 10})
	if err != nil {
		t.Logf("standby logs: %v", err)
		return
	}
	defer logs.Close()
	for {
		line, err := logs.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Logf("standby logs ended: %v", err)
			}
			return
		}
		t.Logf("standby: %s", strings.ReplaceAll(string(line.Text), password, "[redacted]"))
	}
}
