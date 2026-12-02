// SPDX-License-Identifier: AGPL-3.0-only

package fleethttp

import (
	"bufio"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRange(t *testing.T) {
	for _, c := range []struct {
		raw           string
		size          int64
		start, length int64
		ok            bool
	}{
		{"bytes=0-9", 100, 0, 10, true},
		{"bytes=90-", 100, 90, 10, true},
		{"bytes=90-200", 100, 90, 10, true},
		{"bytes=-10", 100, 90, 10, true},
		{"bytes=-200", 100, 0, 100, true},
		{"bytes=100-", 100, 0, 0, false},
		{"bytes=5-4", 100, 0, 0, false},
		{"bytes=-0", 100, 0, 0, false},
		{"bytes=0-1,4-5", 100, 0, 0, false},
		{"items=0-1", 100, 0, 0, false},
		{"bytes=0-0", 0, 0, 0, false},
	} {
		start, length, ok := Range(c.raw, c.size)
		if ok != c.ok || ok && (start != c.start || length != c.length) {
			t.Errorf("Range(%q, %d) = %d, %d, %v; want %d, %d, %v", c.raw, c.size, start, length, ok, c.start, c.length, c.ok)
		}
	}
}

func TestListenServesOneBodylessRequestPerConnection(t *testing.T) {
	body := strings.Repeat("0123456789", 10)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ServeRange(w, r, io.NewSectionReader(strings.NewReader(body), 0, int64(len(body))))
	})
	allowed := netip.MustParseAddr("127.0.0.1")
	s, addr, err := Listen(t.Context(), "127.0.0.1", 0, Options{
		Admit:        func(a netip.Addr) bool { return a == allowed },
		Connections:  2,
		WriteTimeout: time.Minute,
	}, handler)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ask := func(from, request string) (*http.Response, error) {
		d := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(netip.MustParseAddr(from), 0))}
		conn, err := d.DialContext(t.Context(), "tcp4", addr.String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
		return http.ReadResponse(bufio.NewReader(conn), nil)
	}

	res, err := ask("127.0.0.1", "GET /blob HTTP/1.1\r\nHost: x\r\nRange: bytes=10-19\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusPartialContent || string(got) != body[10:20] ||
		res.Header.Get("Content-Range") != "bytes 10-19/100" || !res.Close {
		t.Fatalf("range: HTTP %d, %q, %q, close %v", res.StatusCode, got, res.Header.Get("Content-Range"), res.Close)
	}

	res, err = ask("127.0.0.1", "HEAD /blob HTTP/1.1\r\nHost: x\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength != int64(len(body)) {
		t.Fatalf("head: HTTP %d, length %d", res.StatusCode, res.ContentLength)
	}

	res, err = ask("127.0.0.1", "GET /blob HTTP/1.1\r\nHost: x\r\nRange: bytes=200-\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusRequestedRangeNotSatisfiable || res.Header.Get("Content-Range") != "bytes */100" {
		t.Fatalf("unsatisfiable range: HTTP %d, %q", res.StatusCode, res.Header.Get("Content-Range"))
	}

	for _, refused := range []struct{ from, request string }{
		{"127.0.0.1", "POST /blob HTTP/1.1\r\nHost: x\r\nContent-Length: 1\r\n\r\nx"},
		{"127.0.0.1", "GET http://elsewhere/blob HTTP/1.1\r\nHost: x\r\n\r\n"},
		{"127.0.0.2", "GET /blob HTTP/1.1\r\nHost: x\r\n\r\n"},
	} {
		if res, err := ask(refused.from, refused.request); err == nil {
			_ = res.Body.Close()
			t.Fatalf("%s from %s got HTTP %d", strings.Fields(refused.request)[0], refused.from, res.StatusCode)
		}
	}
}

func TestCloseEndsHandlersAndStopsListening(t *testing.T) {
	entered := make(chan struct{})
	var once sync.Once
	// Only this server answers with this token, so a listener another test or
	// process opens on the freed port can't pass for it.
	token := strconv.FormatUint(rand.Uint64(), 36)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Dockwell-Test-Server", token)
		w.WriteHeader(http.StatusOK)
		once.Do(func() { close(entered) })
		if r.URL.Path == "/hold" {
			<-r.Context().Done()
		}
	})
	host := netip.AddrFrom4([4]byte{127, byte(1 + rand.IntN(254)), byte(rand.IntN(256)), byte(rand.IntN(256))})
	// Two slots, so a server that still listened would answer while /hold holds one.
	s, addr, err := Listen(t.Context(), host.String(), 0, Options{Connections: 2}, handler)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp4", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET /hold HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	<-entered
	s.Close()
	c, err := net.DialTimeout("tcp4", addr.String(), time.Second)
	if err != nil {
		return
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		return
	}
	if res, err := http.ReadResponse(bufio.NewReader(c), nil); err == nil {
		_ = res.Body.Close()
		if res.Header.Get("Dockwell-Test-Server") == token {
			t.Fatal("the closed server still accepts connections")
		}
	}
}
