// SPDX-License-Identifier: AGPL-3.0-only

package docker_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

// sent says when all of a reader has been read, so by a process's stdin: by then
// its last write is on the connection.
type sent struct {
	r    io.Reader
	done chan struct{}
}

func (s *sent) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err == io.EOF {
		select {
		case <-s.done:
		default:
			close(s.done)
		}
	}
	return n, err
}

// A process can end without reading all it was given, as psql does at a
// restore's first error. The engine then closes the connection with some of it
// still unread there, and the kernel says that to the next read here as a reset,
// in place of the end, once all the engine sent has been read. How the process
// went is its exit code's to say, not a broken stream's.
func TestAProcessThatLeavesItsStdinUnreadSaysOnlyHowItExited(t *testing.T) {
	stdin := &sent{r: strings.NewReader("CREATE TABLE orders ();\n"), done: make(chan struct{})}
	said := "psql:<stdin>:1: ERROR:  relation \"orders\" already exists\n"
	e := dockertest.New(t)
	e.AddLocalImage("postgres:17", dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Exec: func(x dockertest.Exec) int {
		<-stdin.done // all of it is on the connection, and none of it read
		_, _ = io.WriteString(x.Stderr, said)
		return 3
	}})
	client := e.Client()
	id, err := client.CreateContainer(t.Context(), "c-postgres", &docker.CreateRequest{Config: docker.Config{Image: "postgres:17"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	code, err := client.Exec(t.Context(), id, []string{"psql"}, docker.Streams{Stdin: stdin, Stderr: &stderr})
	if err != nil {
		t.Fatalf("a process that left its stdin unread says %v, want only its exit code", err)
	}
	if code != 3 || stderr.String() != said {
		t.Errorf("got exit code %d and %q, want 3 and %q", code, stderr.String(), said)
	}
}

func writeMuxFrame(stream *bytes.Buffer, kind byte, text string) {
	var head [8]byte
	head[0] = kind
	binary.BigEndian.PutUint32(head[4:], uint32(len(text)))
	stream.Write(head[:])
	stream.WriteString(text)
}

func TestDemuxKeepsStreamsAndEngineErrorsSeparate(t *testing.T) {
	const systemStream = 3
	var stream, stdout, stderr bytes.Buffer
	writeMuxFrame(&stream, 1, "out ")
	writeMuxFrame(&stream, systemStream, " engine ")
	writeMuxFrame(&stream, 2, "err")
	writeMuxFrame(&stream, 1, "put")
	writeMuxFrame(&stream, systemStream, "failed\n")
	err := docker.Demux(&stream, struct{ io.Writer }{&stdout}, &stderr)
	if err == nil || err.Error() != "engine failed" {
		t.Fatalf("Demux error = %v, want engine failed", err)
	}
	if stdout.String() != "out put" || stderr.String() != "err" {
		t.Errorf("stdout = %q, stderr = %q", stdout.String(), stderr.String())
	}
}

func TestDemuxReportsAShortFrame(t *testing.T) {
	var stream, out bytes.Buffer
	writeMuxFrame(&stream, 1, "incomplete")
	stream.Truncate(stream.Len() - 1)
	err := docker.Demux(&stream, struct{ io.Writer }{&out}, nil)
	if !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "partway through a frame") {
		t.Fatalf("Demux error = %v, want a partial frame with EOF", err)
	}
	if out.String() != "incomplet" {
		t.Errorf("bytes copied before EOF = %q", out.String())
	}
}

func TestDemuxReusesFrameScratch(t *testing.T) {
	var stream bytes.Buffer
	payload := strings.Repeat("x", 1024)
	for range 128 {
		writeMuxFrame(&stream, 1, payload)
	}
	// Hide io.Discard's ReaderFrom to use the same copy path as backup writers.
	out := struct{ io.Writer }{io.Discard}
	allocs := testing.AllocsPerRun(10, func() {
		if err := docker.Demux(bytes.NewReader(stream.Bytes()), out, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Logf("Demux allocations per stream: %.0f", allocs)
	if allocs > 8 {
		t.Errorf("Demux allocated %.0f times for one stream, want at most 8", allocs)
	}
}
