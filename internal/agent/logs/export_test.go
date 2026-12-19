// SPDX-License-Identifier: AGPL-3.0-only

package logs_test

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource/container"
)

func TestDrainPositions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages")
	var reader logs.ExportReader
	if !reader.Open(&drain.Memory{}) {
		t.Fatal("reader did not fit")
	}
	defer reader.Close()
	var pos logs.Position
	var got []string
	var gaps int
	entry := func(second int64, text string) string {
		b, _ := json.Marshal(map[string]string{"stream": "stdout", "time": time.Unix(second, 0).UTC().Format(time.RFC3339Nano), "log": text})
		return string(b) + "\n"
	}
	write := func(contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(want ...string) {
		t.Helper()
		got = nil
		err := reader.ReadFiles(t.Context(), path, pos, func(v logs.ExportLine) bool {
			if v.Gap {
				gaps++
			}
			pos = v.Position
			got = append(got, string(v.Text))
			return true
		})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("read %v %v want %v", got, err, want)
		}
	}
	text := entry(1, "one\n") + entry(1, "two\n") + entry(2, "a")
	write(text)
	read("one", "two")
	if pos.Seq != 1 {
		t.Fatal(pos)
	}
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	write(entry(3, "b\n"))
	read("ab")
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path + ".1.gz")
	if err != nil {
		t.Fatal(err)
	}
	z := gzip.NewWriter(f)
	_, _ = io.WriteString(z, text+entry(3, "b\n"))
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	write(entry(4, "next\n"))
	read("next")
	read()
	write(entry(8, "after truncation\n"))
	read("after truncation")
	read()
	if gaps != 1 {
		t.Fatal("expected one gap", gaps)
	}
	resume := logs.Resume(pos, func(line logs.ExportLine) bool { got = append(got, string(line.Text)); return true })
	resume(time.Unix(8, 0), docker.Stdout, []byte("after truncation"), false)
	resume(time.Unix(9, 0), docker.Stdout, []byte("kept"), false)
	if !slices.Equal(got, []string{"kept"}) {
		t.Fatal(got)
	}
}

func TestDrainFragmentsOnRealDocker(t *testing.T) {
	client := dockertest.Real(t)
	project := docker.Project(dockertest.Scope(t))
	dockertest.Cleanup(t, client, project)
	rt := &container.Docker{Client: client}
	ctr := runReal(t, client, rt, project, "logs", `head -c 16380 /dev/zero | tr '\0' x; echo supersecretvalue`, 1)
	waitForLong(t, "the long line", func() bool {
		c, err := client.InspectContainer(t.Context(), ctr.ID)
		return err == nil && !c.State.Running
	})
	rd, err := client.ContainerLogs(t.Context(), ctr.ID, false, docker.LogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	rd.ForMasking()
	line, err := rd.Next()
	if err != nil {
		t.Fatal(err)
	}
	m, err := drain.NewMasker([]string{"supersecretvalue"})
	if err != nil {
		t.Fatal(err)
	}
	masked, _ := m.Line(line.Text, line.Cut != 0)
	if len(masked) != 16<<10 || strings.Contains(masked, "supe") || !strings.HasSuffix(masked, "[mas") {
		t.Fatalf("mask failed on %d bytes", len(line.Text))
	}
}

func TestDrainInterleavedFragments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "json.log")
	data := `{"stream":"stdout","time":"2026-01-01T00:00:00Z","log":"secret-"}
{"stream":"stderr","time":"2026-01-01T00:00:01Z","log":"other\n"}
{"stream":"stdout","time":"2026-01-01T00:00:02Z","log":"value\n"}
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	var pos logs.Position
	var r logs.ExportReader
	if !r.Open(&drain.Memory{}) {
		t.Fatal("reader did not fit")
	}
	defer r.Close()
	err := r.ReadFiles(t.Context(), path, pos, func(line logs.ExportLine) bool {
		pos = line.Position
		return false
	})
	if err != nil || pos.Stream != "stderr" {
		t.Fatal(pos, err)
	}
	var got []string
	var restart logs.ExportReader
	if !restart.Open(&drain.Memory{}) {
		t.Fatal("reader did not fit")
	}
	defer restart.Close()
	err = restart.ReadFiles(t.Context(), path, pos, func(line logs.ExportLine) bool {
		got = append(got, string(line.Text))
		return true
	})
	if err != nil || !slices.Equal(got, []string{"secret-value"}) {
		t.Fatal(got, err)
	}
}

func TestDrainReusedInode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "container-json.log")
	write := func(stamp, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(`{"log":"`+text+`\n","stream":"stdout","time":"2026-01-01T00:00:`+stamp+`Z"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("01", "first")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var reader logs.ExportReader
	if !reader.Open(&drain.Memory{}) {
		t.Fatal("reader did not fit")
	}
	defer reader.Close()
	var pos logs.Position
	var lines []string
	gaps := 0
	read := func() {
		t.Helper()
		if err := reader.ReadFiles(t.Context(), path, pos, func(line logs.ExportLine) bool {
			if line.Gap {
				gaps++
			}
			pos = line.Position
			lines = append(lines, string(line.Text))
			return true
		}); err != nil {
			t.Fatal(err)
		}
	}
	read()
	// Reuse the very same inode, path, size and offset. Only the logical
	// identity distinguishes the old record from the replacement.
	write("02", "other")
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() {
		t.Fatal("fixture did not reuse the old physical hint", err)
	}
	read()
	read()
	if gaps != 1 || !slices.Equal(lines, []string{"first", "other"}) {
		t.Fatal(lines, gaps)
	}
}

// A missing timestamp at the start of a stream must not impersonate the
// dated checkpoint we are looking for when the physical hint is gone.
func TestDrainResumeAfterUndatedLine(t *testing.T) {
	pos := logs.Position{Identity: drain.Identity{Time: time.Unix(10, 0).UnixNano()}}
	var got []string
	read := func() {
		emit := logs.Resume(pos, func(line logs.ExportLine) bool {
			pos = line.Position
			if line.Cut {
				got = append(got, "cut")
			} else {
				got = append(got, string(line.Text))
			}
			return true
		})
		emit(time.Time{}, docker.Stdout, []byte("no time"), false)
		emit(time.Unix(12, 0), docker.Stdout, []byte("dated"), false)
	}
	read()
	read()
	if !slices.Equal(got, []string{"cut", "dated"}) {
		t.Fatal(got)
	}
}
