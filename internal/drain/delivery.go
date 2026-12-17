// SPDX-License-Identifier: AGPL-3.0-only

// Package drain sends masked records directly from agents to log stores.
package drain

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain/loki"
	"github.com/dockwell/dockwell/internal/drain/otlp"
	"github.com/dockwell/dockwell/internal/netguard"
)

// Per-server and per-request limits.
const (
	Budget     = 4 << 20
	MaxDrains  = 2
	MaxPayload = 256 << 10
	MaxRecords = 1000
)

// Record contains only values safe to send.
type Record struct {
	At                                                                  int64
	Level, Text, Stream, Replica, Revision, Container, Name, Image, UID string
	Service, Project, Environment, Host, HostID                         string
	Check                                                               bool
}

// Identity names one logical line across readers and rotations.
type Identity struct {
	Time   int64
	Stream string
	Seq    uint64
}

// UID identifies the record to a deduplicating receiver.
func (i Identity) UID(container string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d/%d", container, i.Stream, i.Time, i.Seq)))
	return hex.EncodeToString(sum[:16])
}

// Endpoint returns the complete ingest URL.
func Endpoint(c *r.ConnectionSpec) string {
	if c.GetLoki() != nil {
		return c.GetLoki().GetUrl()
	}
	return c.GetOtlp().GetUrl()
}

// Batch is a bounded wire payload. Offsets allow one split without retaining
// a second set of log records.
type Batch struct {
	raw          []byte
	ends         []int
	Loki, Legacy bool
}

// Len counts the records.
func (b *Batch) Len() int { return len(b.ends) }

// Append refuses a record that would overflow the batch.
func (b *Batch) Append(v Record) bool {
	if b.Len() >= MaxRecords {
		return false
	}
	if b.raw == nil {
		b.raw = make([]byte, 0, MaxPayload)
	}
	dst := b.raw
	if b.Loki {
		labels := [][2]string{{"service_name", v.Service}, {"service_namespace", v.Project}, {"deployment_environment", v.Environment}, {"host_name", v.Host}, {"dockwell_source", "container"}}
		meta := [][2]string{{"level", v.Level}, {"stream", v.Stream}, {"replica", v.Replica}, {"revision", v.Revision}, {"container_id", v.Container}, {"log_record_uid", v.UID}}
		if v.Check {
			meta = append(meta, [2]string{"dockwell_check", v.UID})
		}
		if b.Legacy {
			labels = append(labels, [2]string{"level", v.Level})
			meta = nil
		}
		if len(dst) > 0 {
			dst = append(dst, ',')
		}
		dst = loki.Append(dst, v.At, v.Text, labels, meta)
	} else {
		res := [][2]string{{"service.name", v.Service}, {"service.namespace", v.Project}, {"deployment.environment.name", v.Environment}, {"host.name", v.Host}, {"service.instance.id", v.Replica}, {"container.id", v.Container}, {"container.name", v.Name}, {"container.image.name", v.Image}, {"dockwell.revision", v.Revision}}
		if v.HostID != "" {
			res = append(res, [2]string{"host.id", v.HostID})
		}
		attrs := [][2]string{{"log.record.uid", v.UID}, {"log.iostream", v.Stream}}
		if v.Check {
			attrs = append(attrs, [2]string{"dockwell.check", v.UID})
		}
		dst = otlp.Append(dst, uint64(max(v.At, 0)), map[string]uint64{"trace": 1, "debug": 5, "info": 9, "warn": 13, "error": 17, "fatal": 21}[v.Level], v.Level, v.Text, res, attrs)
	}
	if len(dst) > MaxPayload-128 {
		return false
	}
	b.raw = dst
	b.ends = append(b.ends, len(dst))
	return true
}

// Result never contains provider text.
type Result struct {
	Code                       string
	Sent, Rejected             int
	Wait                       time.Duration
	Auth, Retry, Legacy, Reads bool
}

// Ack interprets only the protocol's receipts.
func Ack(isLoki bool, status, count int, body []byte) Result {
	switch {
	case status == 401 || status == 403:
		return Result{Code: "key", Auth: true}
	case isLoki && status == 204:
		return Result{Sent: count}
	case isLoki && status/100 == 2:
		return Result{Code: "blocked", Retry: true}
	case isLoki && status == 400:
		return Result{Rejected: count, Code: loki.Reason(body)}
	case !isLoki && status/100 == 2:
		n, ok := otlp.Rejected(body)
		if ok && count >= 0 && n <= uint64(count) {
			return Result{Sent: count - int(n), Rejected: int(n)} //nolint:gosec // bounded by the batch size
		}
	case !isLoki && status/100 == 4 && status != 429:
		return Result{Rejected: count, Code: "rejected"}
	}
	return Result{Code: "unreachable", Retry: true}
}

// Delay respects the provider's bounded Retry-After, otherwise backs off with jitter.
func Delay(attempt int, after string, now time.Time) time.Duration {
	if s, err := strconv.ParseUint(after, 10, 32); err == nil {
		return time.Duration(min(s, 3600)) * time.Second
	}
	if t, err := http.ParseTime(after); err == nil && t.After(now) {
		return min(t.Sub(now), time.Hour)
	}
	d := time.Second << min(max(attempt, 0), 9)
	return min(d+randv2.N(d/4), 5*time.Minute) //nolint:gosec // retry jitter
}

// Compressor is shared by all destinations on the agent.
type Compressor struct {
	mu sync.Mutex
	w  *gzip.Writer
}

func (z *Compressor) encode(raw []byte, isLoki, compress bool) ([]byte, error) {
	var out bytes.Buffer
	var w io.Writer = &out
	if compress {
		z.mu.Lock()
		defer z.mu.Unlock()
		if z.w == nil {
			z.w, _ = gzip.NewWriterLevel(&out, 2)
		} else {
			z.w.Reset(&out)
		}
		w = z.w
	}
	if isLoki {
		_, _ = io.WriteString(w, `{"streams":[`)
	}
	_, _ = w.Write(raw)
	if isLoki {
		_, _ = io.WriteString(w, "]}")
	}
	if compress {
		if err := z.w.Close(); err != nil {
			return nil, err
		}
		z.w.Reset(io.Discard)
	}
	if out.Len() > MaxPayload {
		return nil, errors.New("the compressed batch is too large")
	}
	return out.Bytes(), nil
}

// Sender owns one connection and one batch in flight.
type Sender struct {
	Spec   *r.ConnectionSpec
	Client *http.Client
	Zip    *Compressor
}

// Client uses no proxy, cookies or redirects.
func Client(dial netguard.DialFunc) *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{DialContext: dial, MaxConnsPerHost: 1, MaxIdleConns: 1, IdleConnTimeout: time.Minute, TLSHandshakeTimeout: 10 * time.Second, MaxResponseHeaderBytes: 16 << 10, DisableCompression: true}}
}

func (s *Sender) request(ctx context.Context, method, endpoint string, payload []byte, compressed bool) (int, []byte, string) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil {
		return 0, nil, ""
	}
	if c := s.Spec.GetLoki(); c != nil {
		req.Header.Set("Content-Type", "application/json")
		if c.GetTenant() != "" {
			req.Header.Set("X-Scope-OrgID", c.GetTenant())
		}
		if c.GetUser() != "" {
			req.SetBasicAuth(c.GetUser(), c.GetPassword())
		} else if c.GetPassword() != "" {
			req.Header.Set("Authorization", "Bearer "+c.GetPassword())
		}
	} else {
		req.Header.Set("Content-Type", "application/x-protobuf")
		for _, h := range s.Spec.GetOtlp().GetHeaders() {
			req.Header.Set(h.GetName(), h.GetValue())
		}
	}
	if compressed {
		req.Header.Set("Content-Encoding", "gzip")
	}
	res, err := s.Client.Do(req)
	if err != nil {
		return 0, nil, ""
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	if err != nil || (len(b) == 16<<10 && res.StatusCode/100 == 2 && s.Spec.GetLoki() == nil) {
		return 0, nil, ""
	}
	return res.StatusCode, b, res.Header.Get("Retry-After")
}

// Send sends a range of records. A caller splits a permanent refusal once and
// checkpoints the first half before it attempts the second.
func (s *Sender) Send(ctx context.Context, b *Batch, start, end, attempt int) Result {
	off := 0
	if start > 0 {
		off = b.ends[start-1]
		if b.Loki {
			off++
		}
	}
	compress := !s.Spec.GetOtlp().GetUncompressed()
	payload, err := s.Zip.encode(b.raw[off:b.ends[end-1]], b.Loki, compress)
	if err != nil {
		return Result{Code: "size", Rejected: end - start}
	}
	status, body, after := s.request(ctx, http.MethodPost, Endpoint(s.Spec), payload, compress)
	res := Ack(b.Loki, status, end-start, body)
	if res.Retry {
		res.Wait = Delay(attempt, after, time.Now())
	}
	return res
}

// Check uses the same sender and acknowledgement as a real batch.
func (s *Sender) Check(ctx context.Context) Result {
	// A probe can be the only record on a quiet server. Let it release
	// the compression workspace instead of retaining it until the next check.
	defer func() {
		s.Zip.mu.Lock()
		s.Zip.w = nil
		s.Zip.mu.Unlock()
	}()
	b := &Batch{Loki: s.Spec.GetLoki() != nil}
	v := Record{At: time.Now().UnixNano(), Service: "dockwell.check", Level: "info", Text: "dockwell.check", UID: rand.Text(), Stream: "stdout", Check: true}
	b.Append(v)
	res := s.Send(ctx, b, 0, 1, 0)
	if b.Loki && res.Code == "metadata" {
		b = &Batch{Loki: true, Legacy: true}
		b.Append(v)
		res = s.Send(ctx, b, 0, 1, 0)
		res.Legacy = true
	}
	if b.Loki && res.Sent == 1 {
		u, _ := url.Parse(Endpoint(s.Spec))
		u.Path = "/loki/api/v1/labels"
		u.RawPath = ""
		status, _, _ := s.request(ctx, http.MethodGet, u.String(), nil, false)
		res.Reads = status == http.StatusOK
	}
	if res.Rejected > 0 && strings.TrimSpace(res.Code) == "" {
		res.Code = "rejected"
	}
	return res
}

// Reset reuses one destination's batch between sources. Discard all previous
// bytes before the next service fills it.
func (b *Batch) Reset(lokiProtocol, legacy bool) {
	clear(b.raw)
	b.raw = b.raw[:0]
	b.ends = b.ends[:0]
	b.Loki, b.Legacy = lokiProtocol, legacy
}
