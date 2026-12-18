// SPDX-License-Identifier: AGPL-3.0-only

// Package drain sends masked records directly from agents to log stores.
package drain

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain/datadog"
	"github.com/dockwell/dockwell/internal/drain/jsonl"
	"github.com/dockwell/dockwell/internal/drain/loki"
	"github.com/dockwell/dockwell/internal/drain/otlp"
	"github.com/dockwell/dockwell/internal/drain/syslog"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/webhook"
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
	// Source is the drain source the record is from (SourceLogs and the
	// server sources); empty is a container's.
	Source string
	Check  bool
}

// label is the dockwell_source a record carries.
func (v *Record) label() string { return LokiSource(v.Source) }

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

// Endpoint returns where a connection's logs go: its complete ingest URL, or
// tls://host:port for syslog.
func Endpoint(c *r.ConnectionSpec) string {
	switch {
	case c.GetLoki() != nil:
		return c.GetLoki().GetUrl()
	case c.GetDatadog() != nil:
		return datadog.LogsURL(c.GetDatadog().GetSite())
	case c.GetSyslog() != nil:
		return "tls://" + net.JoinHostPort(c.GetSyslog().GetHost(), strconv.FormatUint(uint64(c.GetSyslog().GetPort()), 10))
	case c.GetHttpsJson() != nil:
		return c.GetHttpsJson().GetUrl()
	}
	return c.GetOtlp().GetUrl()
}

// EndpointHost is the host and port a connection sends to, for words, or an
// error when its address can't be read, as one saved before it was checked.
func EndpointHost(c *r.ConnectionSpec) (string, error) {
	u, err := url.Parse(Endpoint(c))
	switch {
	case err != nil:
		return "", err
	case u.Host == "":
		return "", errors.New("the destination has no host")
	}
	return u.Host, nil
}

// Format is how a batch's records are written, by the connection's kind.
type Format uint8

// The formats, one for each kind of connection.
const (
	FormatOTLP Format = iota
	FormatLoki
	FormatDatadog
	FormatSyslog
	FormatJSONL
)

// FormatOf is the format a connection takes.
func FormatOf(c *r.ConnectionSpec) Format {
	switch {
	case c.GetLoki() != nil:
		return FormatLoki
	case c.GetDatadog() != nil:
		return FormatDatadog
	case c.GetSyslog() != nil:
		return FormatSyslog
	case c.GetHttpsJson() != nil:
		return FormatJSONL
	}
	return FormatOTLP
}

// joined says a format's records are elements of one JSON array, separated
// by commas, which the request's frame opens and closes.
func (f Format) joined() bool { return f == FormatLoki || f == FormatDatadog }

// Batch is a bounded wire payload. Offsets allow one split without retaining
// a second set of log records.
type Batch struct {
	mem           *Memory
	charge        int
	size, records int
	wire, receipt []byte
	raw           []byte
	ends          []int
	Format        Format
	Legacy        bool
	token         *r.ConnectionSyslog
	// Cut says the last record Append took was cut to fit its format, as
	// syslog's 8,192 octets.
	Cut bool
	// Metrics holds ResourceMetrics groups, each weighing its data points,
	// cumulative in weights.
	Metrics bool
	weights []int32
}

// count is how many records, or data points, a range of the batch holds.
func (b *Batch) count(start, end int) int {
	if !b.Metrics {
		return end - start
	}
	n := b.weights[end-1]
	if start > 0 {
		n -= b.weights[start-1]
	}
	return int(n)
}

// Len counts the records.
func (b *Batch) Len() int { return len(b.ends) }

// Append refuses a record that would overflow the batch.
func (b *Batch) Append(v Record) bool {
	if b.mem == nil || b.Len() >= b.records || b.Metrics {
		return false
	}
	// Bound the largest representation before append can grow past the
	// reservation. JSON may escape any byte as six bytes. Metadata has
	// fixed names and bounded IDs, but include every variable input.
	metadata := len(v.Source) + len(v.Service) + len(v.Project) + len(v.Environment) + len(v.Host) + len(v.HostID) + len(v.Container) + len(v.Name) + len(v.Image) + len(v.Level) + len(v.Stream) + len(v.Replica) + len(v.Revision) + len(v.UID)
	if v.Check {
		metadata += len(v.UID)
	}
	var need int
	var line syslog.Record
	switch b.Format {
	case FormatOTLP:
		need = 1024 + metadata + len(v.Text)
	case FormatLoki:
		need = 1024 + 6*metadata + loki.QuotedSize(v.Text)
	case FormatDatadog, FormatJSONL:
		need = 1024 + 6*metadata + jsonl.QuotedSize(v.Text)
	case FormatSyslog:
		line = v.syslog(b.token)
		need = syslog.Size(&line, v.Text)
	}
	if need > b.size-len(b.raw) {
		return false
	}
	if b.raw == nil {
		b.raw = make([]byte, 0, b.size)
		b.ends = make([]int, 0, b.records)
	}
	dst := b.raw
	b.Cut = false
	// Each record's names and values are put together on the stack: an
	// encoder takes no memory of its own per record.
	var res, attrs [10][2]string
	if b.Format.joined() && len(dst) > 0 {
		dst = append(dst, ',')
	}
	switch b.Format {
	case FormatLoki:
		labels := [][2]string{{"service_name", v.Service}, {"service_namespace", v.Project}, {"deployment_environment", v.Environment}, {"host_name", v.Host}, {"dockwell_source", v.label()}}
		meta := [][2]string{{"level", v.Level}, {"stream", v.Stream}, {"replica", v.Replica}, {"revision", v.Revision}, {"container_id", v.Container}, {"log_record_uid", v.UID}}
		if v.Check {
			meta = append(meta, [2]string{"dockwell_check", v.UID})
		}
		if b.Legacy {
			labels = append(labels, [2]string{"level", v.Level})
			meta = nil
		}
		dst = loki.Append(dst, v.At, v.Text, labels, meta)
	case FormatDatadog:
		tags := [...][2]string{{"project", v.Project}, {"environment", v.Environment}, {"replica", v.Replica}, {"source", v.label()}}
		dst = datadog.AppendLog(dst, v.At, v.Level, v.Text, v.Service, v.Host, tags[:], v.attributes(attrs[:0], false))
	case FormatSyslog:
		dst, b.Cut = syslog.Append(dst, &line, v.Text)
		if len(dst) == len(b.raw) {
			// A header past a record, which its bounds keep from happening.
			return false
		}
	case FormatJSONL:
		dst = jsonl.AppendLog(dst, v.At, v.Level, v.Text, v.resource(res[:0]), v.attributes(attrs[:0], true))
	default:
		dst = otlp.Append(dst, uint64(max(v.At, 0)), map[string]uint64{"trace": 1, "debug": 5, "info": 9, "warn": 13, "error": 17, "fatal": 21}[v.Level], v.Level, v.Text, v.resource(res[:0]), v.attributes(attrs[:0], true))
	}
	if len(dst) > MaxPayload-128 {
		return false
	}
	b.raw = dst
	b.ends = append(b.ends, len(dst))
	return true
}

// syslog is the record as RFC 5424 has it, with a provider's token.
func (v *Record) syslog(t *r.ConnectionSyslog) syslog.Record {
	rec := syslog.Record{At: v.At, Level: v.Level, Host: v.Host, App: v.Service, Source: v.label(), Project: v.Project, Environment: v.Environment, Replica: v.Replica, UID: v.UID}
	if v.Check {
		rec.Check = v.UID
	}
	if t.GetToken() != "" {
		rec.TokenElement, rec.TokenParam, rec.Token = t.GetTokenElement(), t.GetTokenParam(), t.GetToken()
	}
	return rec
}

// resource is a log record's resource (ADR 0141 section 7): the metric's,
// and the container's ID, name, image and the revision.
// It's written into dst, which has room for it on the caller's stack.
func (v *Record) resource(dst [][2]string) [][2]string {
	dst = append(dst, [2]string{"service.name", v.Service}, [2]string{"service.namespace", v.Project}, [2]string{"deployment.environment.name", v.Environment}, [2]string{"host.name", v.Host}, [2]string{"service.instance.id", v.Replica}, [2]string{"container.id", v.Container}, [2]string{"container.name", v.Name}, [2]string{"container.image.name", v.Image}, [2]string{"dockwell.revision", v.Revision})
	if v.HostID != "" {
		dst = append(dst, [2]string{"host.id", v.HostID})
	}
	return dst
}

// attributes is what a JSON record carries beside its resource: the
// record's identity and stream, the check's ID, and for Datadog, which has
// no resource of its own, the container's and the revision.
func (v *Record) attributes(attrs [][2]string, own bool) [][2]string {
	attrs = append(attrs, [2]string{"log.record.uid", v.UID}, [2]string{"log.iostream", v.Stream})
	if !own {
		attrs = append(attrs, [2]string{"container.id", v.Container}, [2]string{"container.name", v.Name}, [2]string{"container.image.name", v.Image}, [2]string{"dockwell.revision", v.Revision})
		if v.HostID != "" {
			attrs = append(attrs, [2]string{"host.id", v.HostID})
		}
	}
	if v.Check {
		attrs = append(attrs, [2]string{"dockwell.check", v.UID})
	}
	// A server's own record says which: its unit or the ingress is its
	// service, so a store can't tell it from an app's by that alone.
	if v.Source != "" && v.Source != SourceLogs {
		attrs = append(attrs, [2]string{"dockwell.source", v.label()})
	}
	return attrs
}

// Result never contains provider text.
type Result struct {
	Code                       string
	Sent, Rejected             int
	Wait                       time.Duration
	Auth, Retry, Legacy, Reads bool
	// Unknown says a syslog connection dropped with records written on it
	// before this request, which may not have arrived: no receipt says.
	Unknown bool
}

// Ack interprets only the protocol's receipts, as ADR 0141 section 5's
// table says. metrics says the batch holds data points, for Datadog, whose
// series receipt names refused series in errors. Syslog has no receipt.
func Ack(f Format, metrics bool, status, count int, body []byte) Result {
	retry := status == 408 || status == 429 || status/100 == 5
	switch {
	case status == 401 || status == 403:
		return Result{Code: "key", Auth: true}
	case f == FormatLoki && status == 204:
		return Result{Sent: count}
	case f == FormatLoki && status == 260:
		return Result{Code: "loki_blocked", Retry: true}
	case f == FormatLoki && status/100 == 2:
		return Result{Code: "blocked", Retry: true}
	case f == FormatLoki && status == 400:
		return Result{Rejected: count, Code: loki.Reason(body)}
	case f == FormatDatadog && status == 202 && metrics:
		n := datadog.Errors(body, max(count, 0))
		return Result{Sent: count - n, Rejected: n}
	case f == FormatDatadog && status == 202:
		return Result{Sent: count}
	case f == FormatDatadog && retry:
	case f == FormatDatadog && status == 413:
		return Result{Rejected: count, Code: "too_large"}
	case f == FormatDatadog && status/100 == 4:
		return Result{Rejected: count, Code: "rejected"}
	case f == FormatJSONL && status/100 == 2:
		return Result{Sent: count}
	case f == FormatJSONL && retry:
	case f == FormatJSONL && status/100 == 4:
		return Result{Rejected: count, Code: "rejected"}
	case f == FormatOTLP && status/100 == 2:
		n, ok := otlp.Rejected(body)
		if ok && count >= 0 && n <= uint64(count) {
			return Result{Sent: count - int(n), Rejected: int(n)} //nolint:gosec // bounded by the batch size
		}
	case f == FormatOTLP && status/100 == 4 && status != 429:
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
	mu  sync.Mutex
	w   *gzip.Writer
	mem *Memory
}

// Reset lets go of the flate workspace after the last export stops.
func (z *Compressor) Reset() {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.w = nil
	if z.mem != nil {
		z.mem.Give(compressorBytes)
		z.mem = nil
	}
}

// fixedOutput never grows its backing storage. The extra space left at
// batch close covers the gzip framing of an incompressible payload.
type fixedOutput []byte

func (o *fixedOutput) Write(p []byte) (int, error) {
	if len(p) > cap(*o)-len(*o) {
		return 0, io.ErrShortBuffer
	}
	*o = append(*o, p...)
	return len(p), nil
}

var errBudget = errors.New("drain memory limit reached")

// frame is what opens and closes a request's records, by format.
func (b *Batch) frame() (string, string) {
	switch {
	case b.Format == FormatLoki:
		return `{"streams":[`, "]}"
	case b.Format == FormatDatadog && b.Metrics:
		return `{"series":[`, "]}"
	case b.Format == FormatDatadog:
		return "[", "]"
	}
	return "", ""
}

func (z *Compressor) encode(b *Batch, raw []byte, compress, grpc bool) ([]byte, error) {
	if b.mem == nil {
		return nil, errBudget
	}
	if b.wire == nil {
		b.wire = make([]byte, 0, b.size)
		b.receipt = make([]byte, responseBytes)
	}
	out := fixedOutput(b.wire[:0])
	if grpc {
		// gRPC's message prefix: the compressed flag and the length, set
		// once the message is written.
		out = append(out, 0, 0, 0, 0, 0)
	}
	var w io.Writer = &out
	if compress {
		z.mu.Lock()
		defer z.mu.Unlock()
		if z.w == nil {
			if !b.mem.Take(compressorBytes) {
				return nil, errBudget
			}
			z.mem = b.mem
			z.w, _ = gzip.NewWriterLevel(&out, gzip.HuffmanOnly)
		} else {
			z.w.Reset(&out)
		}
		defer z.w.Reset(io.Discard)
		w = z.w
	}
	open, closing := b.frame()
	if _, err := io.WriteString(w, open); err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, closing); err != nil {
		return nil, err
	}
	if compress {
		if err := z.w.Close(); err != nil {
			return nil, err
		}
	}
	if grpc {
		if compress {
			out[0] = 1
		}
		binary.BigEndian.PutUint32(out[1:5], uint32(len(out)-5)) //nolint:gosec // within the batch
	}
	return out, nil
}

// Sender owns one connection and one batch in flight.
type Sender struct {
	Spec   *r.ConnectionSpec
	Client *http.Client
	Zip    *Compressor
	Memory *Memory
	// Dial opens a syslog connection, through the drain's address policy.
	// Nil takes the Client's transport's.
	Dial netguard.DialFunc
	// The syslog connection, and whether anything was written on it.
	conn  net.Conn
	wrote bool
}

// Client uses no proxy, cookies or redirects.
func Client(dial netguard.DialFunc) *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{DialContext: dial, MaxConnsPerHost: 1, MaxIdleConns: 1, IdleConnTimeout: time.Minute, TLSHandshakeTimeout: HandshakeTimeout, MaxResponseHeaderBytes: 16 << 10, DisableCompression: true}}
}

// compressed says a format's requests are gzipped. JSON lines go as they
// are, so the signature is over the very bytes a receiver parses.
func (s *Sender) compressed() bool {
	switch FormatOf(s.Spec) {
	case FormatJSONL, FormatSyslog:
		return false
	case FormatOTLP:
		return !s.Spec.GetOtlp().GetUncompressed()
	case FormatLoki, FormatDatadog:
	}
	return true
}

func (s *Sender) request(ctx context.Context, method, endpoint string, payload []byte, compressed bool, receipt []byte) (int, []byte, string) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(payload))
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil {
		return 0, nil, ""
	}
	switch c := s.Spec; {
	case c.GetLoki() != nil:
		l := c.GetLoki()
		req.Header.Set("Content-Type", "application/json")
		if l.GetTenant() != "" {
			req.Header.Set("X-Scope-OrgID", l.GetTenant())
		}
		if l.GetUser() != "" {
			req.SetBasicAuth(l.GetUser(), l.GetPassword())
		} else if l.GetPassword() != "" {
			req.Header.Set("Authorization", "Bearer "+l.GetPassword())
		}
	case c.GetDatadog() != nil:
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(datadog.Header, c.GetDatadog().GetApiKey())
	case c.GetHttpsJson() != nil:
		j := c.GetHttpsJson()
		req.Header.Set("Content-Type", "application/x-ndjson")
		if j.GetHeader() != "" {
			req.Header.Set(j.GetHeader(), j.GetValue())
		}
		if j.GetSecret() != "" && method == http.MethodPost {
			req.Header.Set(webhook.Header, webhook.Signature(j.GetSecret(), time.Now(), payload))
		}
	default:
		req.Header.Set("Content-Type", "application/x-protobuf")
		for _, h := range c.GetOtlp().GetHeaders() {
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
	// The receipt is read into the batch's 16 KiB and no further. OTLP's
	// partial success must be read whole to count; Datadog's errors are
	// counted as far as they're read, and the rest need nothing of it.
	n, err := io.ReadFull(res.Body, receipt)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) || (n == len(receipt) && res.StatusCode/100 == 2 && FormatOf(s.Spec) == FormatOTLP) {
		return 0, nil, ""
	}
	b := receipt[:n]
	return res.StatusCode, b, res.Header.Get("Retry-After")
}

// Send sends a range of records. A caller splits a permanent refusal once and
// checkpoints the first half before it attempts the second.
func (s *Sender) Send(ctx context.Context, b *Batch, start, end, attempt int) Result {
	if start < 0 || end <= start || end > b.Len() {
		// Nothing to send, as a record the batch had no room for.
		return Result{Code: "size"}
	}
	off := 0
	if start > 0 {
		off = b.ends[start-1]
		if b.Format.joined() {
			off++
		}
	}
	count := b.count(start, end)
	if b.Format == FormatSyslog {
		res := s.write(ctx, b.raw[off:b.ends[end-1]], count)
		if res.Retry {
			res.Wait = Delay(attempt, "", time.Now())
		}
		return res
	}
	compress := s.compressed()
	grpc := GRPC(s.Spec)
	payload, err := s.Zip.encode(b, b.raw[off:b.ends[end-1]], compress, grpc)
	if errors.Is(err, errBudget) {
		return Result{Retry: true, Code: "limit", Wait: time.Second}
	}
	if err != nil {
		return Result{Code: "size", Rejected: count}
	}
	if grpc {
		res := s.call(ctx, b.Metrics, payload, compress, b.receipt, count)
		if res.Retry && res.Wait == 0 {
			res.Wait = Delay(attempt, "", time.Now())
		}
		return res
	}
	endpoint := Endpoint(s.Spec)
	if b.Metrics {
		endpoint = MetricsURL(s.Spec)
	}
	status, body, after := s.request(ctx, http.MethodPost, endpoint, payload, compress, b.receipt)
	res := Ack(b.Format, b.Metrics, status, count, body)
	if res.Retry {
		res.Wait = Delay(attempt, after, time.Now())
	}
	return res
}

// Check uses the same sender and acknowledgement as a real batch: a log
// record, and a metric point for a drain that sends metrics.
func (s *Sender) Check(ctx context.Context) Result { return s.CheckSources(ctx, true, false) }

// CheckSources checks what a drain sends: a log record, a metric point, or
// both. Datadog's key is checked at /api/v1/validate first.
func (s *Sender) CheckSources(ctx context.Context, logs, metrics bool) Result {
	if d := s.Spec.GetDatadog(); d != nil {
		receipt := make([]byte, 512)
		status, _, _ := s.request(ctx, http.MethodGet, datadog.ValidateURL(d.GetSite()), nil, false, receipt)
		switch {
		case status == 401 || status == 403:
			return Result{Code: "key", Auth: true}
		case status != http.StatusOK:
			return Result{Code: "unreachable", Retry: true}
		}
	}
	defer s.Close()
	if !logs {
		return s.checkMetrics(ctx)
	}
	res := s.checkLogs(ctx)
	if metrics && res.Sent == 1 {
		m := s.checkMetrics(ctx)
		if m.Sent != 1 {
			return m
		}
	}
	return res
}

func (s *Sender) checkLogs(ctx context.Context) Result {
	// A probe can be the only record on a quiet server. Let it release
	// the compression workspace instead of retaining it until the next check.
	defer s.Zip.Reset()
	mem := s.Memory
	if mem == nil {
		mem = &Memory{}
	}
	b := NewBatch(mem, true)
	if b == nil {
		return Result{Code: "limit"}
	}
	defer b.Close()
	b.ResetFor(s.Spec, false)
	v := Record{At: time.Now().UnixNano(), Service: "dockwell.check", Level: "info", Text: "dockwell.check", UID: rand.Text(), Stream: "stdout", Check: true}
	if !b.Append(v) {
		return Result{Code: "limit"}
	}
	res := s.Send(ctx, b, 0, 1, 0)
	isLoki := b.Format == FormatLoki
	if isLoki && res.Code == "metadata" {
		b.ResetFor(s.Spec, true)
		b.Append(v)
		res = s.Send(ctx, b, 0, 1, 0)
		res.Legacy = true
	}
	if isLoki && res.Sent == 1 {
		if u, err := url.Parse(Endpoint(s.Spec)); err == nil {
			u.Path = "/loki/api/v1/labels"
			u.RawPath = ""
			status, _, _ := s.request(ctx, http.MethodGet, u.String(), nil, false, b.receipt)
			res.Reads = status == http.StatusOK
		}
	}
	if res.Rejected > 0 && strings.TrimSpace(res.Code) == "" {
		res.Code = "rejected"
	}
	return res
}

// Reset reuses one destination's batch between sources. Discard all previous
// bytes before the next service fills it.
func (b *Batch) Reset(f Format, legacy bool) {
	clear(b.raw)
	b.raw = b.raw[:0]
	b.ends = b.ends[:0]
	b.Format, b.Legacy, b.Metrics, b.Cut = f, legacy, false, false
	b.weights = b.weights[:0]
}

// ResetFor resets the batch for a connection's format, with what its records
// carry of the connection: a syslog provider's token.
func (b *Batch) ResetFor(c *r.ConnectionSpec, legacy bool) {
	b.Reset(FormatOf(c), legacy)
	b.token = c.GetSyslog()
}

// PaceDelay is the time still owed for the bytes read in one turn.
func PaceDelay(used, pace int, elapsed time.Duration) time.Duration {
	return time.Duration(used)*time.Second/time.Duration(max(1, pace)) - elapsed
}
