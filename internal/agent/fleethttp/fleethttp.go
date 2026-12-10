// SPDX-License-Identifier: AGPL-3.0-only

// Package fleethttp serves a planned transfer to a mesh peer: a built image
// on the build port and a volume archive on the volume port. Each connection
// carries one bodyless GET or HEAD request. It needs no more than that, so the
// agent build links no net/http.Server and none of its HTTP/2 server, and a
// single server, which never transfers, keeps none of their pages (#996).
package fleethttp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// headerLimit bounds what a request may send before its handler runs.
	headerLimit = 8 << 10
	// readTimeout bounds how long a peer may take to send its request.
	readTimeout = 5 * time.Second
	// Bound how long and how much the server drains after a reply.
	closeDrainTimeout = 100 * time.Millisecond
	closeDrainLimit   = 8 << 10
)

// Options are what a transfer sets on its listener. Each transfer keeps its
// own port, its own peer check and its own ticket check in its handler.
type Options struct {
	// Admit, when set, refuses a connection from any other address before it
	// takes a slot.
	Admit func(netip.Addr) bool
	// Connections caps the connections served at once. More are closed.
	Connections int
	// WriteTimeout bounds writing a response, its body included.
	WriteTimeout time.Duration
}

// Server is a transfer's listener and the connections it serves. It exists
// only for the duration of a planned transfer.
type Server struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Close stops listening, closes every connection and waits for each handler
// to return.
func (s *Server) Close() {
	s.cancel()
	<-s.done
}

// Listen serves handler on host:port over TCP and IPv4 until ctx is done or
// Close is called.
func Listen(ctx context.Context, host string, port int, opts Options, handler http.Handler) (*Server, netip.AddrPort, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp4", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, netip.AddrPort{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Server{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		defer cancel()
		defer l.Close()
		stop := context.AfterFunc(ctx, func() { _ = l.Close() })
		defer stop()
		gate := make(chan struct{}, max(1, opts.Connections))
		var active sync.WaitGroup
		defer active.Wait()
		for {
			conn, err := l.Accept()
			if err != nil {
				cancel()
				return
			}
			if opts.Admit != nil && !opts.Admit(conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()) {
				_ = conn.Close()
				continue
			}
			select {
			case gate <- struct{}{}:
				active.Go(func() {
					defer func() { <-gate }()
					serve(ctx, conn.(*net.TCPConn), opts.WriteTimeout, handler)
				})
			default:
				_ = conn.Close()
			}
		}
	}()
	return s, l.Addr().(*net.TCPAddr).AddrPort(), nil
}

func serve(ctx context.Context, conn *net.TCPConn, writeTimeout time.Duration, handler http.Handler) {
	defer conn.Close()
	// A handler's panic ends its connection, not the agent, as net/http's does.
	defer func() {
		if v := recover(); v != nil {
			slog.Warn("A transfer request failed", "remote", conn.RemoteAddr().String(), "panic", v, "stack", string(debug.Stack()))
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	r, err := http.ReadRequest(bufio.NewReader(io.LimitReader(conn, headerLimit)))
	if err != nil {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead || r.ContentLength != 0 ||
		r.ProtoMajor != 1 || r.URL.IsAbs() || r.URL.Host != "" {
		return
	}
	if writeTimeout > 0 {
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	}
	r.RemoteAddr = conn.RemoteAddr().String()
	w := &response{conn: conn, headers: make(http.Header), head: r.Method == http.MethodHead}
	handler.ServeHTTP(w, r.WithContext(ctx))
	if !w.sent {
		w.WriteHeader(http.StatusOK)
	}
	// Closing with unread bytes in the socket can reset the connection. Send
	// EOF first so the peer can finish reading the reply and close its side.
	if conn.CloseWrite() == nil && conn.SetReadDeadline(time.Now().Add(closeDrainTimeout)) == nil {
		_, _ = io.CopyN(io.Discard, conn, closeDrainLimit)
	}
}

type response struct {
	conn    io.Writer
	headers http.Header
	head    bool
	sent    bool
	err     error
}

func (w *response) Header() http.Header { return w.headers }

func (w *response) WriteHeader(status int) {
	if w.sent {
		return
	}
	w.sent = true
	w.headers.Set("Connection", "close")
	var head strings.Builder
	fmt.Fprintf(&head, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	_ = w.headers.Write(&head)
	head.WriteString("\r\n")
	_, w.err = io.WriteString(w.conn, head.String())
}

func (w *response) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.err != nil {
		return 0, w.err
	}
	if w.head {
		return len(p), nil
	}
	return w.conn.Write(p)
}

// ServeRange serves all of data, or the one byte range the request asks for.
// A peer can retry or resume without reading the rest into memory.
func ServeRange(w http.ResponseWriter, r *http.Request, data *io.SectionReader) {
	size := data.Size()
	start, length := int64(0), size
	status := http.StatusOK
	w.Header().Set("Accept-Ranges", "bytes")
	if raw := r.Header.Get("Range"); raw != "" {
		var ok bool
		start, length, ok = Range(raw, size)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size))
	}
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = io.CopyBuffer(w, io.NewSectionReader(data, start, length), make([]byte, 32<<10))
	}
}

// Range reads one byte range of a Range header against a body of size bytes.
func Range(raw string, size int64) (start, length int64, ok bool) {
	raw, ok = strings.CutPrefix(raw, "bytes=")
	if !ok || size == 0 {
		return 0, 0, false
	}
	first, last, ok := strings.Cut(raw, "-")
	if !ok {
		return 0, 0, false
	}
	if first == "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		n = min(n, size)
		return size - n, n, true
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if last != "" {
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n < start {
			return 0, 0, false
		}
		end = min(n, end)
	}
	return start, end - start + 1, true
}
