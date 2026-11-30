// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/registry"
)

// fleetHTTP handles one bodyless HTTP request per connection. Docker only
// needs GET and HEAD for this read-only registry. The listener, its workers
// and its buffers exist only for the duration of a planned transfer.
type fleetHTTP struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *fleetHTTP) Close() {
	s.cancel()
	<-s.done
}

func listenFleetImage(ctx context.Context, host string, port int, admit func(netip.Addr) bool, handler http.Handler) (*fleetHTTP, netip.AddrPort, error) {
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp4", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, netip.AddrPort{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &fleetHTTP{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		defer cancel()
		defer l.Close()
		stop := context.AfterFunc(ctx, func() { _ = l.Close() })
		defer stop()
		gate := make(chan struct{}, maxFleetImageConnections)
		var active sync.WaitGroup
		defer active.Wait()
		for {
			conn, err := l.Accept()
			if err != nil {
				cancel()
				return
			}
			if admit != nil && !admit(conn.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()) {
				_ = conn.Close()
				continue
			}
			select {
			case gate <- struct{}{}:
				active.Go(func() {
					defer func() { <-gate }()
					serveFleetHTTP(ctx, conn, handler)
				})
			default:
				_ = conn.Close()
			}
		}
	}()
	return s, l.Addr().(*net.TCPAddr).AddrPort(), nil
}

func serveFleetHTTP(ctx context.Context, conn net.Conn, handler http.Handler) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	r, err := http.ReadRequest(bufio.NewReader(io.LimitReader(conn, 8<<10)))
	if err != nil {
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead || r.ContentLength != 0 ||
		r.ProtoMajor != 1 || r.URL.IsAbs() || r.URL.Host != "" {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(registry.PushTimeout))
	r.RemoteAddr = conn.RemoteAddr().String()
	w := &fleetResponse{conn: conn, headers: make(http.Header), head: r.Method == http.MethodHead}
	handler.ServeHTTP(w, r.WithContext(ctx))
	if !w.sent {
		w.WriteHeader(http.StatusOK)
	}
}

type fleetResponse struct {
	conn    io.Writer
	headers http.Header
	head    bool
	sent    bool
	err     error
}

func (w *fleetResponse) Header() http.Header { return w.headers }

func (w *fleetResponse) WriteHeader(status int) {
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

func (w *fleetResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.err != nil {
		return 0, w.err
	}
	if w.head {
		return len(p), nil
	}
	return w.conn.Write(p)
}

// serveFleetBlob serves a complete blob or one byte range. Docker can retry
// or resume a layer without reading the rest of the archive into memory.
func serveFleetBlob(w http.ResponseWriter, r *http.Request, data *io.SectionReader) {
	size := data.Size()
	start, length := int64(0), size
	status := http.StatusOK
	w.Header().Set("Accept-Ranges", "bytes")
	if raw := r.Header.Get("Range"); raw != "" {
		var ok bool
		start, length, ok = fleetRange(raw, size)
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

func fleetRange(raw string, size int64) (start, length int64, ok bool) {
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
