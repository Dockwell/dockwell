// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"slices"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// The server's drain budget, part by part (ADR 0141 section 5). The plan
// uses the agent's charges to size each reservation for the reported
// inventory.
const (
	// CheckpointBytes is a log drain's open position file.
	CheckpointBytes = 128 << 10
	// WorkerBytes is a drain's connection with TLS and its batch's index of
	// positions.
	WorkerBytes = TLSBytes + 80*MaxRecords
	// BatchBytes is a drain's batch filling and in flight, and its receipt.
	BatchBytes = 2*MaxPayload + 8*MaxRecords + responseBytes
	// FileReaderBytes is the server's one reader of Docker's log files:
	// physical lines, joined fragments and decompression.
	FileReaderBytes = (128 + 2*64 + 64 + 16 + 208) << 10
	// MaskingBytes is the largest the log reader's masking takes at once:
	// the sealed, decrypted and decoded history and the matcher.
	MaskingBytes = (512 + 3*256) << 10
	// H2Bytes is a gRPC connection's HTTP/2 framing: a read frame, a
	// stream's receive window, the header tables and the write buffer,
	// as ClientFor bounds them.
	H2Bytes = (16 + 16 + 8 + 8) << 10
	// MetricsFixedBytes is a metrics drain's position and its batch's index
	// of group weights.
	MetricsFixedBytes = MetricsCheckpointBytes + 4*MaxRecords
	// MetricsCheckpointBytes bounds the metric position file.
	MetricsCheckpointBytes = 1 << 10
)

// Shape is what decides a drain's reservations: what it sends, over gRPC or
// not, and its kind's own working memory (KindBytes).
type Shape struct {
	Logs, Metrics, GRPC bool
	Kind                int
}

// ShapeOf is a drain's shape.
func ShapeOf(d *r.DrainSpec, c *r.ConnectionSpec) Shape {
	return Shape{Logs: Reads(d.GetSources()), Metrics: Metrics(d.GetSources()), GRPC: GRPC(c), Kind: KindBytes(c)}
}

// What each kind of slice 3 holds beyond the batch and its connection, each
// bound by construction (ADR 0141 slice 3):
//   - Datadog writes into the batch and reads its receipt, errors and all,
//     in place, within the batch's 16 KiB. Its logs and its series go to two
//     hosts, so a drain may hold a second TLS connection: TLSBytes more.
//   - syslog parses a CA of its own, at most MaxSyslogCA of PEM, into a
//     pool it holds with its connection.
//   - JSON lines sign each body: an HMAC's state and its header.
const (
	// MaxSyslogCA is the longest CA a syslog connection may hold, in PEM.
	MaxSyslogCA = 16 << 10
	// SyslogCABytes is that CA parsed, with its pool.
	SyslogCABytes = 4 * MaxSyslogCA
	// SignBytes is a JSON lines body's signature.
	SignBytes = 1 << 10
)

// KindBytes is what a connection's kind reserves beyond the batch and its
// connection.
func KindBytes(c *r.ConnectionSpec) int {
	switch {
	case c.GetDatadog() != nil:
		return TLSBytes
	case c.GetSyslog().GetCa() != "":
		return SyslogCABytes
	case c.GetHttpsJson().GetSecret() != "":
		return SignBytes
	}
	return 0
}

// Limits slice 3 holds to by construction, each checked by a test
// (TestSliceThreeBounds):
const (
	// HandshakeTimeout bounds a TLS handshake: a receiver that stalls in it
	// holds the drain's one connection no longer.
	HandshakeTimeout = 10 * time.Second
	// DatadogLogsRequest and DatadogLogsRecords are Datadog's log intake's
	// limits, past a batch's MaxPayload and MaxRecords.
	DatadogLogsRequest = 5_000_000
	DatadogLogsRecords = 1000
	// DatadogSeriesCompressed is its series intake's limit, past a batch
	// gzipped.
	DatadogSeriesCompressed = 500_000
	// DatadogLogAge is the oldest line Datadog takes; an older one is
	// dropped as TOO_OLD before it's sent.
	DatadogLogAge = 18 * time.Hour
	// DatadogPointAge and DatadogPointAhead bound a point's time: older,
	// or further ahead, and its minute is dropped as TOO_OLD.
	DatadogPointAge   = time.Hour
	DatadogPointAhead = 10 * time.Minute
)

// Fixed is everything a server's drains reserve before their metrics: what
// they share, reserved once, and what each one holds.
func Fixed(shapes []Shape) int {
	if len(shapes) == 0 {
		return 0
	}
	n := compressorBytes
	logs := false
	for _, s := range shapes {
		n += WorkerBytes + BatchBytes
		if s.Logs {
			n += CheckpointBytes
			logs = true
		}
		if s.Metrics {
			n += MetricsFixedBytes
		}
		if s.GRPC {
			n += H2Bytes + receiptInflate
		}
		n += s.Kind
	}
	if logs {
		n += FileReaderBytes + max(MaskingBytes, ListBytes)
	}
	return n
}

// Share is the room each metrics drain on a server has for its live series,
// its buffered minutes and its working memory: what the budget leaves after
// every fixed reservation, the log reader's whole workspace included, split
// evenly. Logs never wait on metrics.
func Share(shapes []Shape) int {
	n := 0
	for _, s := range shapes {
		if s.Metrics {
			n++
		}
	}
	room := Budget - Fixed(shapes)
	if n == 0 || room <= 0 {
		return 0
	}
	return room / n
}

// Hard counts, checked at plan time or before anything is read, so the bytes
// below never have to cover an unbounded input (ADR 0141 slice 2).
const (
	// MaxServices is the most services a metrics drain sends on a server:
	// with their health, four series each, they fit one drain's share. A
	// plan over it is refused.
	MaxServices = 64
	// MaxBindingFile is the largest binding file a drain reads, far above
	// any real binding; a bigger one is unreadable, and isn't opened.
	MaxBindingFile = 64 << 10
)

// What the agent charges a metrics drain's share for, in bytes, each a bound
// measured against the heap the folder and the runner retain
// (TestChargeCoversTheHeap).
const (
	// EntryBytes is one live series: its accumulator and its map slot,
	// each as it comes, until a minute closes and the map is made again
	// without the series that left.
	EntryBytes = 320
	// DescriptorBytes is the minimum the plan counts for a series whose
	// attributes come from the server. The agent charges each by its
	// strings' length, once live and once in each minute that holds it.
	DescriptorBytes = 224
	// pointBytes is a buffered point, which shares its series' descriptor,
	// and groupBytes a group's own share of a minute.
	pointBytes = 32
	groupBytes = 64
	// BindingBytes is a replica's binding as a sample keeps it, read from
	// the agent's store at that sample, and SampleBytes what the sample
	// costs the replica until it's folded.
	BindingBytes = 512
	SampleBytes  = 384
	// StoppedBindingBytes covers each stopped replica past the agent's
	// fixed scratch space during an oversized binding inventory scan.
	StoppedBindingBytes = 512
	// ServiceBytes is a service's health as a sample keeps it.
	ServiceBytes = 128
	// workingBase is a sample's own working memory, whatever it holds.
	workingBase = 8 << 10
)

// Need is what a metrics drain needs of its share for an inventory: its
// live series, one buffered minute of them and its working memory.
type Need struct {
	Entries, Points, Groups, Containers, Services int
	descriptorBytes                               int
}

// Bytes is the need in bytes, including descriptors live and in one minute.
func (n Need) Bytes() int {
	return n.Entries*EntryBytes + 2*n.descriptorBytes + MinuteSize(n.Points, n.Groups) + Working(n.Containers, n.Services)
}

// MinuteSize is what a buffered minute of points in groups holds.
func MinuteSize(points, groups int) int { return groupBytes + groups*groupBytes + points*pointBytes }

// Working is a sample's working memory, with the bindings it keeps for
// replicas and the health it keeps for services.
func Working(containers, services int) int {
	return workingBase + containers*(BindingBytes+SampleBytes) + services*ServiceBytes
}

// HostInventory sizes the descriptors the agent builds from its sample. A
// mount absent from the inventory sent at connect time can have any device
// name up to the agent's cut, so charge the full length for that attribute.
func HostInventory(stats *v.ServerStats, reported *v.ServerInventory) Inventory {
	fs, disks, ifaces := stats.GetDisks(), stats.GetDiskIo(), stats.GetNetworkIo()
	inv := Inventory{Filesystems: len(fs), Disks: len(disks), Interfaces: len(ifaces)}
	for _, d := range fs[:min(len(fs), MaxFilesystems)] {
		mount := d.GetMountPoint()
		var device string
		for _, disk := range reported.GetDisks() {
			if disk.GetMountPoint() == mount && len(disk.GetDevice()) > len(device) {
				device = disk.GetDevice()
			}
		}
		attrs := [3][2]string{{"system.device", cut(device)}, {"system.filesystem.mountpoint", cut(mount)}, {"system.filesystem.state", "used"}}
		unknownDeviceBytes := 0
		if device == "" {
			unknownDeviceBytes = maxMetricAttributeBytes
		}
		inv.hostDescriptorBytes += 2*max(DescriptorBytes, descriptorSize(attrs[:])+unknownDeviceBytes) +
			max(DescriptorBytes, descriptorSize(attrs[:2])+unknownDeviceBytes)
	}
	for _, d := range disks[:min(len(disks), MaxDisks)] {
		attrs := [2][2]string{{"system.device", cut(d.GetDevice())}, {"disk.io.direction", "write"}}
		inv.hostDescriptorBytes += 4 * max(DescriptorBytes, descriptorSize(attrs[:]))
	}
	for _, n := range ifaces[:min(len(ifaces), MaxInterfaces)] {
		attrs := [2][2]string{{"network.interface.name", cut(n.GetInterface())}, {"network.io.direction", "transmit"}}
		inv.hostDescriptorBytes += 2 * max(DescriptorBytes, descriptorSize(attrs[:]))
	}
	return inv
}

// NeedOf is what a drain sending sources needs for an inventory, at the
// bounds the agent keeps.
func NeedOf(inv Inventory, sources []string) Need {
	var n Need
	if !Metrics(sources) {
		return n
	}
	own := 0
	for _, s := range AllSources {
		if slices.Contains(sources, s) {
			own++
		}
	}
	// The drain's own series share descriptors every drain has.
	n.Entries += own * (1 + len(Reasons))
	n.Groups = 1
	if slices.Contains(sources, SourceHostMetrics) {
		fs, disks, ifaces := min(inv.Filesystems, MaxFilesystems), min(inv.Disks, MaxDisks), min(inv.Interfaces, MaxInterfaces)
		dynamic := 3*fs + 4*disks + 2*ifaces
		n.Entries += 8 + dynamic
		n.descriptorBytes = max(dynamic*DescriptorBytes, inv.hostDescriptorBytes)
	}
	if slices.Contains(sources, SourceContainerMetrics) {
		// Each service's health is four series, all or none. A drain past
		// MaxServices is refused before its bytes count.
		services, replicas := len(inv.Replicas), 0
		for _, r := range inv.Replicas {
			replicas += r
		}
		replicas = min(replicas, MaxReplicas)
		n.Entries += 4*services + 3*replicas
		n.Groups += services + replicas
		n.Containers, n.Services = replicas, services
	}
	n.Points = n.Entries
	return n
}

// Room says what a metrics drain's share holds, in series, for the plan's
// words: how many series of this need fit.
func Room(share int, n Need) int {
	if n.Entries == 0 {
		return 0
	}
	return int(int64(max(0, share)) * int64(n.Entries) / int64(n.Bytes()))
}

// Misfit is what keeps a server's drains from fitting its budget.
type Misfit int

// The ways drains don't fit a server.
const (
	Fits Misfit = iota
	// TooMany is past MaxDrains.
	TooMany
	// NoRoom is fixed reservations past the budget, as two gRPC drains
	// beside the log reader's workspace are.
	NoRoom
	// TooManySeries is a metrics drain whose need is past its share.
	TooManySeries
	// TooManyServices is a metrics drain past MaxServices on a server.
	TooManyServices
)

// Admit checks a server's drains as a plan would leave them, in the order
// given: none past MaxDrains, every fixed reservation within the budget, and
// each metrics drain within MaxServices and its need within its share. For
// TooManyServices it says which drain, and MaxServices; for TooManySeries,
// which drain, and the series its share has room for. The planner covers the
// agent's charges for the reported inventory.
func Admit(shapes []Shape, needs []Need) (misfit Misfit, drain, room int) {
	switch {
	case !Admits(len(shapes)):
		return TooMany, -1, 0
	case Fixed(shapes) > Budget:
		return NoRoom, -1, 0
	}
	for i, n := range needs {
		if shapes[i].Metrics && n.Services > MaxServices {
			return TooManyServices, i, MaxServices
		}
	}
	share := Share(shapes)
	for i, n := range needs {
		if shapes[i].Metrics && n.Bytes() > share {
			return TooManySeries, i, Room(share, n)
		}
	}
	return Fits, -1, 0
}

// Bounds on what a server's own sources read, by construction (ADR 0141
// slice 4a). The plan and the agent use the same figures.
const (
	// MaxJournalLine is the longest line of journalctl's JSON a drain reads:
	// an entry past it is passed and counted as cut. A message is cut to
	// MaxMessage after it's decoded, as a container's line is.
	MaxJournalLine = 32 << 10
	// JournalBuffer is journalctl's output buffer, the drain budget's, which
	// holds one line at most.
	JournalBuffer = MaxJournalLine
	// MaxMessage is where a journal or access record's text is cut.
	MaxMessage = 16 << 10
	// MaxAccessLine is the longest line of the ingress's access log a drain
	// reads; a longer one, with many headers, is passed and counted as cut.
	MaxAccessLine = 16 << 10
	// MaxMessagesLine is the longest line of /var/log/messages a drain reads.
	MaxMessagesLine = 16 << 10
	// MaxUnmanaged is the first 32 containers by name on a server.
	MaxUnmanaged = 32
	// ListObjectBytes bounds the buffer for one Docker summary.
	// ListBytes covers the input buffer, decoder, names and
	// labels, one sealed binding and its decoded copy, the managed IDs and
	// the bounded candidate and claim tables. Listing and masking share the
	// same lock and reservation. Neither overlaps the other.
	ListObjectBytes    = 32 << 10
	ListCandidateBytes = 128 << 10
	ListBytes          = 4*ListObjectBytes + 4*MaxBindingFile + ManagedBytes + ListCandidateBytes + (96 << 10)
	// ManagedBytes covers the snapshot, presence bits, missing IDs and
	// sealing a pruned record. Delivery only checks the in-memory IDs.
	ManagedBytes = 160 << 10
	// HeadBytes is how much of a file's start its position hashes, to tell a
	// copytruncate or a reused inode.
	HeadBytes = 256
	// ServerReadBytes is the largest a server source's read takes at once:
	// journalctl's buffer and the parser's scratch, or an access log line, the
	// parser's scratch and the body it writes (ServerReadNeeds). It's taken
	// while the reading lock is held, as the masking reservation is, so it
	// never adds to the peak (MaskingBytes).
	ServerReadBytes = 72 << 10
	// RotationBytes is a scan of a log's rotated files, at most MaxRotated
	// of them out of MaxRotationEntries in its folder.
	RotationBytes      = 32 << 10
	MaxRotated         = 8
	MaxRotationEntries = 1024
	// AccessConfigRead is the most of Caddy's config one read of a check of
	// the access log takes: a logger, or a server's logs, never its routes.
	// A check reserves AccessCheckBytes while it runs: three such reads, and
	// the admin client's buffers for each.
	AccessConfigRead = 8 << 10
	AccessCheckBytes = 64 << 10
	// AccessLogRoll and AccessLogKeep are the ingress's access log: rolled
	// at 10 MiB, two kept.
	AccessLogRoll = 10
	AccessLogKeep = 2
)

// ServerReadNeeds is what each server source's read holds, each within
// ServerReadBytes (TestServerReadsFit).
var ServerReadNeeds = map[string]int{
	SourceDockwellLogs: JournalBuffer + JournalScratch,
	SourceSystemLog:    max(JournalBuffer+JournalScratch, MaxMessagesLine+MaxMessage),
	SourceAccessLogs:   MaxAccessLine + accessScratch + accessBody,
}
