// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain/datadog"
	"github.com/dockwell/dockwell/internal/drain/jsonl"
	"github.com/dockwell/dockwell/internal/drain/otlp"
	"github.com/dockwell/dockwell/internal/netguard"
)

// OTLP over gRPC is written here, as gRPC's framing over the standard
// library's HTTP/2, rather than through connect-go's client. connect marshals
// each message into buffers of its own pool and compresses with gzip writers
// of its own at the default level, neither of them within the drain's
// reserved budget (ADR 0141 section 5). Here the request is the batch's own
// reserved bytes behind the 5-byte prefix, the shared Huffman-only writer
// compresses it, and the receipt is read into the batch's 16 KiB.

// GRPC reports whether an OTLP connection sends over gRPC.
func GRPC(c *r.ConnectionSpec) bool { return c.GetOtlp().GetProtocol() == "grpc" }

// MetricsURL is where metrics go: over HTTP the logs URL with /v1/metrics in
// place of /v1/logs, or empty when the URL doesn't end so. Over gRPC it's the
// collector's address, as for logs.
func MetricsURL(c *r.ConnectionSpec) string {
	switch {
	case c.GetDatadog() != nil:
		return datadog.SeriesURL(c.GetDatadog().GetSite())
	case c.GetHttpsJson() != nil:
		// One stream of lines, each with its type.
		return c.GetHttpsJson().GetUrl()
	}
	o := c.GetOtlp()
	if o == nil {
		return ""
	}
	if GRPC(c) {
		return o.GetUrl()
	}
	u, err := url.Parse(o.GetUrl())
	if err != nil || !strings.HasSuffix(u.Path, "/v1/logs") {
		return ""
	}
	u.Path = strings.TrimSuffix(u.Path, "/v1/logs") + "/v1/metrics"
	u.RawPath = ""
	return u.String()
}

// ClientFor is Client, over HTTP/2 alone for a gRPC connection: a receiver
// that doesn't offer h2 in its TLS handshake gets no request, so neither the
// key nor the payload. Its frames, windows and header tables are bounded to
// what H2Bytes reserves.
func ClientFor(c *r.ConnectionSpec, dial netguard.DialFunc) *http.Client {
	client := Client(dial)
	if GRPC(c) {
		if t, ok := client.Transport.(*http.Transport); ok {
			bound(t)
		}
	}
	return client
}

// bound makes a transport HTTP/2 only, within H2Bytes. It does the TLS
// handshake itself and refuses the connection, before any request byte,
// unless the receiver chose h2. Go's client writes DATA frames, and sizes
// its scratch buffer, by the frame size the receiver allows, so a receiver
// that allows more is told, as the connection reads its SETTINGS, that it
// allows 16 KiB, which is always valid to send.
func bound(t *http.Transport) {
	t.Protocols = new(http.Protocols)
	t.Protocols.SetHTTP2(true)
	t.HTTP2 = &http.HTTP2Config{
		MaxReadFrameSize:              maxFrame,
		MaxReceiveBufferPerConnection: 64 << 10,
		MaxReceiveBufferPerStream:     maxFrame,
		MaxDecoderHeaderTableSize:     4 << 10,
		MaxEncoderHeaderTableSize:     4 << 10,
	}
	t.MaxResponseHeaderBytes = maxFrame
	dial := t.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	base := t.TLSClientConfig
	// Go dials apart from the request, so its cancel never reaches a
	// handshake: the transport's timeout bounds it, and the connection's
	// deadline with it, or a receiver that stalls holds the drain's one
	// connection for good.
	handshake := t.TLSHandshakeTimeout
	if handshake <= 0 {
		handshake = 10 * time.Second
	}
	t.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		raw, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			_ = raw.Close()
			return nil, err
		}
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if base != nil {
			cfg = base.Clone()
		}
		cfg.ServerName, cfg.NextProtos = host, []string{"h2"}
		tc := tls.Client(raw, cfg)
		ctx, cancel := context.WithTimeout(ctx, handshake)
		defer cancel()
		_ = raw.SetDeadline(time.Now().Add(handshake))
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		_ = raw.SetDeadline(time.Time{})
		if tc.ConnectionState().NegotiatedProtocol != "h2" {
			_ = tc.Close()
			return nil, errNoH2
		}
		return &h2Conn{Conn: tc}, nil
	}
}

// maxFrame is the largest HTTP/2 frame a drain reads or writes.
const maxFrame = 16 << 10

var errNoH2 = errors.New("the receiver doesn't speak HTTP/2, which gRPC needs")

// h2Conn passes a receiver's frames through as they come, but holds each
// SETTINGS frame whole and says no frame size above maxFrame in it.
type h2Conn struct {
	*tls.Conn
	pending []byte
	body    int
	frame   [9 + 1024]byte
}

func (c *h2Conn) Read(p []byte) (int, error) {
	if len(c.pending) == 0 && c.body == 0 {
		if err := c.next(); err != nil {
			return 0, err
		}
	}
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		return n, nil
	}
	n, err := c.Conn.Read(p[:min(len(p), c.body)])
	c.body -= n
	return n, err
}

// next reads one frame's header, and a SETTINGS frame's payload with it.
func (c *h2Conn) next() error {
	head := c.frame[:9]
	if _, err := io.ReadFull(c.Conn, head); err != nil {
		return err
	}
	length := int(head[0])<<16 | int(head[1])<<8 | int(head[2])
	if head[3] != 0x4 || length == 0 { // not SETTINGS, or an ACK
		c.pending, c.body = head, length
		return nil
	}
	if length > len(c.frame)-9 || length%6 != 0 {
		return errors.New("the receiver sent a malformed SETTINGS frame")
	}
	payload := c.frame[9 : 9+length]
	if _, err := io.ReadFull(c.Conn, payload); err != nil {
		return err
	}
	for i := 0; i+6 <= len(payload); i += 6 {
		if binary.BigEndian.Uint16(payload[i:]) == 0x5 && binary.BigEndian.Uint32(payload[i+2:]) > maxFrame { // MAX_FRAME_SIZE
			binary.BigEndian.PutUint32(payload[i+2:], maxFrame)
		}
	}
	c.pending = c.frame[:9+length]
	return nil
}

func procedure(base string, metrics bool) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	service := "/opentelemetry.proto.collector.logs.v1.LogsService/Export"
	if metrics {
		service = "/opentelemetry.proto.collector.metrics.v1.MetricsService/Export"
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + service
	u.RawPath = ""
	return u.String()
}

// gRPC status codes ADR 0141 section 5 reads.
const (
	grpcOK                = 0
	grpcCancelled         = 1
	grpcDeadlineExceeded  = 4
	grpcPermissionDenied  = 7
	grpcResourceExhausted = 8
	grpcAborted           = 10
	grpcOutOfRange        = 11
	grpcUnavailable       = 14
	grpcDataLoss          = 15
	grpcUnauthenticated   = 16
)

// httpToGRPC is gRPC's mapping of an HTTP status that came without one of
// its own, as from a proxy in front of the collector.
func httpToGRPC(status int) int {
	switch status {
	case http.StatusUnauthorized:
		return grpcUnauthenticated
	case http.StatusForbidden:
		return grpcPermissionDenied
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return grpcUnavailable
	case http.StatusNotFound:
		return 12 // unimplemented
	case http.StatusBadRequest:
		return 13 // internal
	}
	return 2 // unknown
}

// AckGRPC interprets a gRPC status as section 5's table says. message is the
// response's one message, without its prefix, and retry what RetryInfo asked
// for, or -1 without one.
func AckGRPC(code, count int, message []byte, retry time.Duration) Result {
	switch code {
	case grpcOK:
		n, ok := otlp.Rejected(message)
		if ok && count >= 0 && n <= uint64(count) {
			return Result{Sent: count - int(n), Rejected: int(n)} //nolint:gosec // bounded by the batch size
		}
		return Result{Code: "unreachable", Retry: true}
	case grpcUnauthenticated, grpcPermissionDenied:
		return Result{Code: "key", Auth: true}
	case grpcUnavailable, grpcDeadlineExceeded, grpcAborted, grpcOutOfRange, grpcDataLoss, grpcCancelled:
		return Result{Code: "unreachable", Retry: true, Wait: min(max(retry, 0), time.Hour)}
	case grpcResourceExhausted:
		if retry >= 0 {
			return Result{Code: "unreachable", Retry: true, Wait: min(retry, time.Hour)}
		}
	}
	return Result{Code: "rejected", Rejected: count}
}

// call sends one OTLP export over gRPC and reads its status from the
// trailers, or from the headers of a trailers-only answer. A success needs
// its one whole message.
func (s *Sender) call(ctx context.Context, metrics bool, payload []byte, compressed bool, receipt []byte, count int) Result {
	unreachable := Result{Code: "unreachable", Retry: true}
	endpoint := procedure(s.Spec.GetOtlp().GetUrl(), metrics)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil {
		return unreachable
	}
	req.Header.Set("Content-Type", "application/grpc+proto")
	req.Header.Set("Te", "trailers")
	req.Header.Set("Grpc-Accept-Encoding", "identity")
	req.Header.Set("Grpc-Timeout", "14S")
	if compressed {
		req.Header.Set("Grpc-Encoding", "gzip")
	}
	for _, h := range s.Spec.GetOtlp().GetHeaders() {
		req.Header.Set(h.GetName(), h.GetValue())
	}
	res, err := s.Client.Do(req)
	if err != nil {
		return unreachable
	}
	defer res.Body.Close()
	if res.ProtoMajor != 2 {
		return unreachable
	}
	n, err := io.ReadFull(res.Body, receipt)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) || n == len(receipt) {
		return unreachable
	}
	// Trailers arrive with the body's end, which ReadFull reached.
	if res.StatusCode != http.StatusOK {
		return AckGRPC(httpToGRPC(res.StatusCode), count, nil, -1)
	}
	body := receipt[:n]
	status, details := res.Trailer.Get("Grpc-Status"), res.Trailer.Get("Grpc-Status-Details-Bin")
	if status == "" {
		// Trailers-only: the status in the headers, with no message.
		if len(body) != 0 {
			return unreachable
		}
		status, details = res.Header.Get("Grpc-Status"), res.Header.Get("Grpc-Status-Details-Bin")
	}
	code, err := strconv.Atoi(status)
	if err != nil {
		return unreachable
	}
	var message []byte
	if code == grpcOK {
		if len(body) < 5 || body[0] > 1 || int(binary.BigEndian.Uint32(body[1:5])) != len(body)-5 {
			return unreachable // not one whole message
		}
		message = body[5:]
		if body[0] == 1 {
			// A grpc-go server answers in the request's encoding, whatever
			// it was asked to accept. The worker reserved receiptInflate.
			if res.Header.Get("Grpc-Encoding") != "gzip" {
				return unreachable
			}
			if message, err = inflate(message); err != nil {
				return unreachable
			}
		}
		return AckGRPC(code, count, message, -1)
	}
	// RetryInfo matters only where the answer is sent again.
	retry := time.Duration(-1)
	switch code {
	case grpcResourceExhausted, grpcUnavailable, grpcDeadlineExceeded, grpcAborted, grpcOutOfRange, grpcDataLoss, grpcCancelled:
		retry = retryInfo(details)
	default:
	}
	return AckGRPC(code, count, nil, retry)
}

// receiptInflate covers a gzip reader's window and tables, and the receipt
// it inflates into.
const receiptInflate = 64 << 10

// ReceiptInflate is what a gRPC worker reserves to read a gzip receipt.
const ReceiptInflate = receiptInflate

// inflate reads a gzip receipt to its verified end: a stream cut short, or one
// past the receipt's size, is refused.
func inflate(b []byte) ([]byte, error) {
	z, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	out := make([]byte, responseBytes)
	n := 0
	for {
		if n == len(out) {
			return nil, errors.New("the receipt is too long")
		}
		k, err := z.Read(out[n:])
		n += k
		switch {
		case errors.Is(err, io.EOF):
			return out[:n], nil
		case err != nil:
			return nil, err
		}
	}
}

// maxDetails is the longest grpc-status-details-bin header read for
// RetryInfo. A longer one is ignored, as if it had none.
const maxDetails = 2 << 10

// retryInfo reads google.rpc.RetryInfo from a google.rpc.Status's details,
// or -1 without it, at most an hour. It decodes into a fixed buffer and walks
// the fields in place, so a hostile header costs nothing more. Nothing else
// of the status, its message included, is kept.
func retryInfo(bin string) time.Duration {
	bin = strings.TrimRight(bin, "=")
	if bin == "" || len(bin) > maxDetails {
		return -1
	}
	var buf [maxDetails * 3 / 4]byte
	n, err := base64.RawStdEncoding.Decode(buf[:], []byte(bin))
	if err != nil {
		return -1
	}
	raw := buf[:n]
	for len(raw) > 0 {
		f, detail, rest, ok := next(raw)
		if !ok {
			return -1
		}
		raw = rest
		if f != 3 || detail == nil {
			continue
		}
		var kind, value []byte
		for len(detail) > 0 {
			g, b, more, ok := next(detail)
			if !ok {
				return -1
			}
			detail = more
			switch g {
			case 1:
				kind = b
			case 2:
				value = b
			default:
			}
		}
		if !bytes.HasSuffix(kind, []byte("/google.rpc.RetryInfo")) {
			continue
		}
		var d time.Duration
		for len(value) > 0 {
			g, delay, more, ok := next(value)
			if !ok {
				return -1
			}
			value = more
			if g != 1 {
				continue
			}
			for len(delay) > 0 {
				h, t, k := protowire.ConsumeTag(delay)
				if k < 0 || t != protowire.VarintType {
					return -1
				}
				v, m := protowire.ConsumeVarint(delay[k:])
				if m < 0 {
					return -1
				}
				delay = delay[k+m:]
				switch h {
				case 1:
					d += time.Duration(min(v, 3600)) * time.Second
				case 2:
					d += time.Duration(min(v, 999999999))
				default:
				}
			}
		}
		return min(d, time.Hour)
	}
	return -1
}

// next reads one field in place: its number, its bytes if it's
// length-delimited, and what follows it.
func next(b []byte) (protowire.Number, []byte, []byte, bool) {
	n, t, k := protowire.ConsumeTag(b)
	if k < 0 {
		return 0, nil, nil, false
	}
	b = b[k:]
	size := protowire.ConsumeFieldValue(n, t, b)
	if size < 0 {
		return 0, nil, nil, false
	}
	var value []byte
	if t == protowire.BytesType {
		value, _ = protowire.ConsumeBytes(b)
	}
	return n, value, b[size:], true
}

// ResetMetrics empties the batch for metric groups in a format. The first
// time, it reserves the index of each group's weight, which a batch of logs
// never needs; false says the budget has no room for it.
func (b *Batch) ResetMetrics(f Format) bool {
	b.Reset(f, false)
	if b.mem == nil {
		return false
	}
	if b.weights == nil {
		if !b.mem.Take(4 * b.records) {
			return false
		}
		b.charge += 4 * b.records
		b.weights = make([]int32, 0, b.records)
	}
	b.Metrics = true
	return true
}

// AppendGroup adds one resource's points for the minute that starts at at
// (Unix seconds), in the batch's format. It refuses a group that doesn't fit,
// before writing it.
func (b *Batch) AppendGroup(at int64, resource [][2]string, points []otlp.Point, weight int) bool {
	if b.mem == nil || !b.Metrics || b.Len() >= b.records {
		return false
	}
	var bound int
	var host string
	var tags [][2]string
	switch b.Format {
	case FormatDatadog:
		host, tags = splitHost(resource)
		bound = 1 + datadog.SeriesSize(host, tags, points)
	case FormatJSONL:
		bound = jsonl.MetricsSize(resource, points)
	case FormatOTLP:
		bound = otlp.Bound(resource, points)
	default:
		return false
	}
	if bound > min(MaxPayload, b.size)-128-len(b.raw) {
		return false
	}
	if b.raw == nil {
		b.raw = make([]byte, 0, b.size)
	}
	if b.ends == nil {
		b.ends = make([]int, 0, b.records)
	}
	end := uint64(at+60) * uint64(time.Second) //nolint:gosec // a minute after 1970
	switch b.Format {
	case FormatDatadog:
		if len(b.raw) > 0 {
			b.raw = append(b.raw, ',')
		}
		b.raw = datadog.AppendSeries(b.raw, at+60, host, tags, points)
	case FormatJSONL:
		b.raw = jsonl.AppendMetrics(b.raw, int64(end), resource, points) //nolint:gosec // a minute after 1970
	default:
		b.raw = otlp.AppendResourceMetrics(b.raw, end, resource, points)
	}
	total := int32(min(weight, 1<<20)) //nolint:gosec // a group's points
	if n := len(b.weights); n > 0 {
		total += b.weights[n-1]
	}
	b.ends = append(b.ends, len(b.raw))
	b.weights = append(b.weights, total)
	return true
}

// splitHost takes host.name out of a resource: Datadog's series name their
// host as a resource, and carry the rest as tags.
func splitHost(resource [][2]string) (string, [][2]string) {
	for i, a := range resource {
		if a[0] == "host.name" {
			tags := make([][2]string, 0, len(resource)-1)
			tags = append(tags, resource[:i]...)
			return a[1], append(tags, resource[i+1:]...)
		}
	}
	return "", resource
}

// Host is what a server's metric resource says of it. ID, Arch and OS are
// install facts, sent only in drains with install authority.
type Host struct{ Name, ID, Arch, OS string }

// Attributes is a group's resource (ADR 0141 section 7): the host, and a
// service's names and replica identity for its metrics. Never a container's
// ID, name or image, or a revision, which change with each deploy.
func (h Host) Attributes(res Resource) [][2]string {
	out := [][2]string{{"host.name", h.Name}}
	for _, a := range [][2]string{{"host.id", h.ID}, {"host.arch", h.Arch}, {"os.type", h.OS}} {
		if a[1] != "" {
			out = append(out, a)
		}
	}
	if s := res.Service; s != nil {
		out = append(out, [2]string{"service.name", s.Name}, [2]string{"service.namespace", s.Project}, [2]string{"deployment.environment.name", s.Environment})
		if res.Instance != "" {
			out = append(out, [2]string{"service.instance.id", res.Instance})
		}
	}
	return out
}

// checkMetrics sends one gauge point, dockwell.check, with the same
// attributes every time: a backend that keeps or bills a series for each
// name and attribute set, as Datadog does, holds one for a drain's checks
// however many run. The check's own ID goes with its log record, which
// makes no series.
func (s *Sender) checkMetrics(ctx context.Context) Result {
	if MetricsURL(s.Spec) == "" {
		return Result{Code: "metrics_url"}
	}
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
	if !b.ResetMetrics(FormatOf(s.Spec)) {
		return Result{Code: "limit"}
	}
	p := []otlp.Point{{Series: &otlp.Series{Name: "dockwell.check", Unit: "1", Attributes: [][2]string{{"dockwell.check", "true"}}}, Value: 1, Max: 1}}
	if !b.AppendGroup(time.Now().Unix()/60*60, [][2]string{{"service.name", "dockwell.check"}}, p[:1], 2) {
		return Result{Code: "limit"}
	}
	res := s.Send(ctx, b, 0, 1, 0)
	// One point counts twice, as its average and its high: both must pass.
	switch {
	case res.Sent == 2 && res.Rejected == 0:
		res.Sent = 1
	case !res.Retry && !res.Auth:
		res.Sent, res.Code = 0, "rejected"
	default:
		res.Sent = 0
	}
	return res
}
