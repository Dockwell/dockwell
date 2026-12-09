// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	paths "github.com/dockwell/dockwell/internal/mesh"
)

// The first-handshake measurement (#1086) runs this many pairs of servers
// at once, each through this many rounds in each mode: 50 rounds a mode.
const (
	handshakePairs  = 5
	handshakeRounds = 10
)

const (
	// handshakeLead is how far ahead a round's start is set, so both ends
	// are waiting for it.
	handshakeLead = 200 * time.Millisecond
	// handshakeTogetherLimit ends a round where both ends start at once
	// after two crossed rounds of 5 to 5.8 s each. Those rounds are only
	// measured, so they stop early.
	handshakeTogetherLimit = 11 * time.Second
	// handshakeHeldLimit ends a round with the agent's hold.
	handshakeHeldLimit = 6 * time.Second
	// handshakeHeldWorst is what every round with the hold must beat: well
	// under WireGuard's 5 s retry, which a crossed round costs.
	handshakeHeldWorst = 2 * time.Second
	// handshakeResultPrefix marks a helper's result lines among the test
	// binary's own output.
	handshakeResultPrefix = "handshake-result "
)

// handshakeRound is one instruction to a namespace helper.
type handshakeRound struct {
	// Reset removes the peer and has the agent's WireGuard configuration add
	// it again, as a policy push that adds a server does: no session, no
	// handshake state and no WireGuard timers.
	Reset bool
	// At is when the agent reads WireGuard and sends its inner echoes, as it
	// does after every policy push.
	At time.Time
	// Hold has the agent echo as after a policy push, holding its first
	// echoes (#1086). Without it both ends echo at once, as on each agent's
	// own ticks and as every agent did before.
	Hold bool
	// Limit is how long after At to wait for the first handshake.
	Limit time.Duration
}

type handshakeResult struct {
	Ready bool `json:",omitempty"`
	// Handshake is the kernel's first handshake with the peer, zero if none
	// came within the limit.
	Handshake time.Time
	// Passed says the echo passed.
	Passed bool
	Error  string `json:",omitempty"`
}

// runHandshakeHelper installs the agent's firewall and WireGuard policy in
// its namespace, then runs each round its parent sends on stdin and writes
// one result line for it.
func runHandshakeHelper(t *testing.T, m *Manager, c pathNamespaceCase) {
	ctx := t.Context()
	reply := func(r handshakeResult) {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%s%s\n", handshakeResultPrefix, raw)
	}
	if err := m.runNft(ctx, firewall(c.Desired, nil, true, ingressSockets{}, nil), false); err != nil {
		t.Fatalf("load the agent's firewall: %v", err)
	}
	if err := configureKernelFrom(c.Desired, nil, &c.Key); err != nil {
		t.Fatalf("configure WireGuard: %v", err)
	}
	peer, err := wgtypes.NewKey(c.Desired.GetPeers()[0].GetPublicKey())
	if err != nil {
		t.Fatal(err)
	}
	reply(handshakeResult{Ready: true})
	decoder := json.NewDecoder(os.Stdin)
	for {
		var round handshakeRound
		if err := decoder.Decode(&round); err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			t.Fatal(err)
		}
		var result handshakeResult
		var err error
		if round.Reset {
			err = resetHandshakePeer(c, peer)
			result.Ready = err == nil
		} else {
			result, err = runHandshakeRound(ctx, c, peer, round)
		}
		if err != nil {
			result.Error = err.Error()
		}
		reply(result)
	}
}

func resetHandshakePeer(c pathNamespaceCase, peer wgtypes.Key) error {
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer client.Close()
	if err := client.ConfigureDevice(paths.Interface, wgtypes.Config{Peers: []wgtypes.PeerConfig{{PublicKey: peer, Remove: true}}}); err != nil {
		return fmt.Errorf("remove the peer: %w", err)
	}
	if err := configureKernelFrom(c.Desired, c.Desired, &c.Key); err != nil {
		return fmt.Errorf("add the peer again as the agent does: %w", err)
	}
	device, err := client.Device(paths.Interface)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(device.Peers, func(p wgtypes.Peer) bool { return p.PublicKey == peer })
	if i < 0 {
		return errors.New("the agent did not add the peer again")
	}
	if p := device.Peers[i]; !p.LastHandshakeTime.IsZero() || p.ReceiveBytes != 0 || p.TransmitBytes != 0 {
		return fmt.Errorf("the added peer is not new: handshake %s, received %d bytes, sent %d", p.LastHandshakeTime, p.ReceiveBytes, p.TransmitBytes)
	}
	return nil
}

func runHandshakeRound(ctx context.Context, c pathNamespaceCase, peer wgtypes.Key, round handshakeRound) (handshakeResult, error) {
	var result handshakeResult
	echo := probePeerEchoesContext
	if round.Hold {
		echo = func(ctx context.Context, desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool) {
			probePeerEchoesHolding(ctx, desired, rows, full, time.Time{})
		}
	}
	client, err := wgctrl.New()
	if err != nil {
		return result, err
	}
	defer client.Close()
	// Sleep to just before the start and spin the rest, so both ends start
	// as close together as two agents fed by one controller can.
	time.Sleep(time.Until(round.At) - 2*time.Millisecond)
	for time.Now().Before(round.At) {
	}
	// What every policy push starts: the agent reads WireGuard and sends
	// its inner echoes, which start the handshake when there's no session.
	var passed bool
	echoed := make(chan error, 1)
	go func() {
		rows, err := readKernel(c.Desired)
		if err == nil {
			echo(ctx, c.Desired, rows, true)
			passed = len(rows) == 1 && rows[0].GetProbePassed()
		}
		echoed <- err
	}()
	var readErr error
	for deadline := round.At.Add(round.Limit); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		device, err := client.Device(paths.Interface)
		if err != nil {
			readErr = err
			break
		}
		i := slices.IndexFunc(device.Peers, func(p wgtypes.Peer) bool { return p.PublicKey == peer })
		if i >= 0 && !device.Peers[i].LastHandshakeTime.IsZero() {
			result.Handshake = device.Peers[i].LastHandshakeTime
			break
		}
	}
	if err := <-echoed; err != nil {
		return result, fmt.Errorf("read WireGuard for the echo: %w", err)
	}
	result.Passed = passed
	return result, readErr
}

// handshakeHelper is a namespace helper that runs rounds.
type handshakeHelper struct {
	ns      string
	stdin   io.WriteCloser
	results chan handshakeResult
	mu      sync.Mutex
	output  []string // what else it printed, for a failure
}

func startHandshakeHelper(ctx context.Context, t *testing.T, ns, exe string, c pathNamespaceCase) *handshakeHelper {
	t.Helper()
	cmd := pathNamespaceHelper(ctx, t, ns, exe, c)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &handshakeHelper{ns: ns, stdin: stdin, results: make(chan handshakeResult, 4)}
	read := make(chan struct{})
	go func() {
		defer close(read)
		defer close(h.results)
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			raw, ok := strings.CutPrefix(lines.Text(), handshakeResultPrefix)
			if !ok {
				h.mu.Lock()
				h.output = append(h.output, lines.Text())
				h.mu.Unlock()
				continue
			}
			var result handshakeResult
			if err := json.Unmarshal([]byte(raw), &result); err != nil {
				result.Error = fmt.Sprintf("decode %q: %v", raw, err)
			}
			select {
			case h.results <- result:
			case <-ctx.Done():
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		// Drain what the helper still prints, so it can exit.
		for range h.results {
		}
		<-read
		_ = cmd.Wait()
	})
	return h
}

func (h *handshakeHelper) send(round handshakeRound) error {
	if err := json.NewEncoder(h.stdin).Encode(round); err != nil {
		return fmt.Errorf("send a round to the helper in %s: %w", h.ns, err)
	}
	return nil
}

func (h *handshakeHelper) receive(ctx context.Context, limit time.Duration) (handshakeResult, error) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case result, ok := <-h.results:
		if !ok {
			h.mu.Lock()
			defer h.mu.Unlock()
			return result, fmt.Errorf("the helper in %s exited: %s", h.ns, lastLines(strings.Join(h.output, "\n"), 20))
		}
		if result.Error != "" {
			return result, fmt.Errorf("the helper in %s: %s", h.ns, result.Error)
		}
		return result, nil
	case <-timer.C:
		return handshakeResult{}, fmt.Errorf("the helper in %s did not answer within %s", h.ns, limit)
	case <-ctx.Done():
		return handshakeResult{}, ctx.Err()
	}
}

// handshakePair is two servers, each in its own namespace on one veth link,
// with the agent's policy for the other.
type handshakePair struct {
	id      int
	names   [2]string
	low     int // the end whose public key sorts lower, which echoes at once
	helpers [2]*handshakeHelper
	capture *handshakeCapture
}

func newHandshakePair(ctx context.Context, t *testing.T, exe string, id int) *handshakePair {
	t.Helper()
	p := &handshakePair{id: id}
	wan := [2]string{"198.51.100.1", "198.51.100.2"}
	var keys [2]wgtypes.Key
	for i := range p.names {
		p.names[i] = fmt.Sprintf("dockwell-hs-%d-%d%c", os.Getpid(), id, 'a'+i)
		meshTrialCommand(ctx, t, "", "ip", "netns", "add", p.names[i])
		t.Cleanup(func() {
			if out, err := exec.Command("ip", "netns", "delete", p.names[i]).CombinedOutput(); err != nil {
				t.Errorf("remove namespace %s: %v: %s", p.names[i], err, out)
			}
		})
		meshTrialCommand(ctx, t, "", "ip", "-n", p.names[i], "link", "set", "lo", "up")
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = key
	}
	meshTrialCommand(ctx, t, "", "ip", "link", "add", "wan0", "netns", p.names[0], "type", "veth", "peer", "name", "wan0", "netns", p.names[1])
	for i, ns := range p.names {
		meshTrialCommand(ctx, t, "", "ip", "-n", ns, "addr", "add", wan[i]+"/24", "dev", "wan0")
		meshTrialCommand(ctx, t, "", "ip", "-n", ns, "link", "set", "wan0", "up")
	}
	p.capture = startHandshakeCapture(ctx, t, p.names[0], wan)
	overlay, pool, err := paths.Ranges(paths.DefaultOverlay, paths.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	public := [2]wgtypes.Key{keys[0].PublicKey(), keys[1].PublicKey()}
	if bytes.Compare(public[0][:], public[1][:]) > 0 {
		p.low = 1
	}
	for i, ns := range p.names {
		own, block := paths.Server(overlay, pool, uint32(i+1))
		remote, remoteBlock := paths.Server(overlay, pool, uint32(2-i))
		desired := &agentv1.MeshDesired{
			Address: own.String(), ContainerBlock: block.String(), ListenPort: paths.Port, PublicKey: public[i][:],
			OverlayRange: overlay.String(), ContainerPool: pool.String(), Generation: 2,
			Peers: []*agentv1.MeshPeer{{
				ServerId: p.names[1-i], PublicKey: public[1-i][:], Address: remote.String(), ContainerBlock: remoteBlock.String(),
				Endpoint: net.JoinHostPort(wan[1-i], strconv.Itoa(paths.Port)), OuterAddress: wan[1-i], RouteMtu: paths.PathMTUIPv4,
			}},
		}
		p.helpers[i] = startHandshakeHelper(ctx, t, ns, exe, pathNamespaceCase{Handshakes: true, Desired: desired, Key: keys[i]})
	}
	for _, h := range p.helpers {
		if _, err := h.receive(ctx, 60*time.Second); err != nil {
			t.Fatalf("install the agent's policy: %v", err)
		}
	}
	return p
}

// handshakeRun is one round of one pair.
type handshakeRun struct {
	pair, round int
	low         int // the end with the lower public key
	start, end  time.Time
	from        time.Time // where the round's census starts
	// took is the time from the echo to both ends' first handshake, or the
	// round's limit when done is false.
	took   time.Duration
	done   bool
	passed [2]bool
	census handshakeCensus
}

func (p *handshakePair) rounds(ctx context.Context, hold bool, limit time.Duration) ([]*handshakeRun, error) {
	var runs []*handshakeRun
	for r := range handshakeRounds {
		for _, h := range p.helpers {
			if err := h.send(handshakeRound{Reset: true}); err != nil {
				return runs, err
			}
		}
		for _, h := range p.helpers {
			if _, err := h.receive(ctx, 30*time.Second); err != nil {
				return runs, fmt.Errorf("pair %d round %d: add the peer again: %w", p.id, r, err)
			}
		}
		run := &handshakeRun{pair: p.id, round: r, low: p.low, start: time.Now().Add(handshakeLead), took: limit}
		for _, h := range p.helpers {
			if err := h.send(handshakeRound{At: run.start, Hold: hold, Limit: limit}); err != nil {
				return runs, err
			}
		}
		var shook [2]time.Time
		for i, h := range p.helpers {
			result, err := h.receive(ctx, handshakeLead+limit+30*time.Second)
			if err != nil {
				return runs, fmt.Errorf("pair %d round %d: %w", p.id, r, err)
			}
			shook[i], run.passed[i] = result.Handshake, result.Passed
		}
		run.end = time.Now()
		if !shook[0].IsZero() && !shook[1].IsZero() {
			run.took, run.done = max(shook[0].Sub(run.start), shook[1].Sub(run.start)), true
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func runHandshakeMode(ctx context.Context, t *testing.T, pairs []*handshakePair, hold bool, limit time.Duration) []*handshakeRun {
	t.Helper()
	runs := make([][]*handshakeRun, len(pairs))
	errs := make([]error, len(pairs))
	var wg sync.WaitGroup
	for i, pair := range pairs {
		wg.Go(func() { runs[i], errs[i] = pair.rounds(ctx, hold, limit) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	return slices.Concat(runs...)
}

// handshakeCapture records one pair's WireGuard handshake messages on the
// link between them: initiations, responses and cookie replies, not data.
type handshakeCapture struct {
	cmd  *exec.Cmd
	file string
	log  bytes.Buffer
	wan  [2]string
	once sync.Once
	// stopped is when the test stopped tcpdump, for a round it missed.
	stopped time.Time
}

func startHandshakeCapture(ctx context.Context, t *testing.T, ns string, wan [2]string) *handshakeCapture {
	t.Helper()
	c := &handshakeCapture{file: filepath.Join(t.TempDir(), "handshakes.pcap"), wan: wan}
	// The first byte of a WireGuard message is its type: 1 initiation, 2
	// response, 3 cookie reply, 4 data. Without immediate mode, libpcap
	// leaves packets in a kernel block for up to its 1 s timeout, and the
	// interrupt that stops tcpdump drops that block: the last round's
	// initiation went missing that way (#1126).
	c.cmd = exec.CommandContext(ctx, "ip", "netns", "exec", ns, "tcpdump", "--immediate-mode", "-i", "wan0", "-Z", "root", "-U", "-n", "-w", c.file,
		"udp port 51820 and (udp[8] = 1 or udp[8] = 2 or udp[8] = 3)")
	c.cmd.Stdout, c.cmd.Stderr = &c.log, &c.log
	if err := c.cmd.Start(); err != nil {
		t.Fatalf("start tcpdump in %s: %v", ns, err)
	}
	t.Cleanup(c.stop)
	for until := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(c.file); err == nil {
			return c
		}
		if time.Now().After(until) {
			c.stop()
			t.Fatalf("the packet capture in %s did not start: %s", ns, c.log.String())
		}
	}
}

func (c *handshakeCapture) stop() {
	c.once.Do(func() {
		c.stopped = time.Now()
		_ = c.cmd.Process.Signal(os.Interrupt)
		_ = c.cmd.Wait()
	})
}

// packets stops the capture and reads what it recorded.
func (c *handshakeCapture) packets(ctx context.Context) ([]handshakePacket, error) {
	c.stop()
	out, err := exec.CommandContext(ctx, "tcpdump", "-Z", "root", "-nn", "-tt", "-q", "-r", c.file).Output()
	if err != nil {
		return nil, fmt.Errorf("read the packet capture: %w (%s)", err, c.log.String())
	}
	return parseHandshakeCapture(string(out), c.wan)
}

// summary is what tcpdump said about its capture when it stopped: packets
// captured, received by the filter and dropped by the kernel.
func (c *handshakeCapture) summary() string {
	var lines []string
	for line := range strings.SplitSeq(c.log.String(), "\n") {
		if strings.Contains(line, "packets ") {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	if len(lines) == 0 {
		return "tcpdump printed no packet counts"
	}
	return strings.Join(lines, ", ")
}

type handshakePacket struct {
	at   time.Time
	from int  // the end that sent it
	kind byte // 'i' initiation, 'r' response, 'c' cookie reply
}

var handshakeCaptureLine = regexp.MustCompile(`^(\d+)\.(\d{6}) IP (\S+)\.51820 > (\S+)\.51820: .*\blength (\d+)$`)

// parseHandshakeCapture reads tcpdump -nn -tt -q lines of WireGuard
// handshake messages between the two addresses.
func parseHandshakeCapture(out string, wan [2]string) ([]handshakePacket, error) {
	var packets []handshakePacket
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		m := handshakeCaptureLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("unexpected packet capture line %q", line)
		}
		sec, _ := strconv.ParseInt(m[1], 10, 64)
		usec, _ := strconv.ParseInt(m[2], 10, 64)
		from := slices.Index(wan[:], m[3])
		if from < 0 || m[4] != wan[1-from] {
			return nil, fmt.Errorf("a handshake message between unexpected addresses: %q", line)
		}
		var kind byte
		switch m[5] {
		case "148":
			kind = 'i'
		case "92":
			kind = 'r'
		case "64":
			kind = 'c'
		default:
			return nil, fmt.Errorf("a handshake message of unexpected length: %q", line)
		}
		packets = append(packets, handshakePacket{at: time.Unix(sec, usec*1000), from: from, kind: kind})
	}
	return packets, nil
}

// handshakeCensus counts one round's handshake messages and its crossings:
// an end sending an initiation while the other end's is still unanswered.
// WireGuard then drops both answers (#1086).
type handshakeCensus struct {
	initiations, responses, cookies [2]int
	crossings                       []handshakeCrossing
}

type handshakeCrossing struct {
	after time.Duration // from the round's start to the first of the two initiations
	apart time.Duration // between the two initiations
}

// crossedWithin is how close two initiations must be to count as crossed.
// A crossing on one kernel is microseconds apart, on a real link within its
// one-way delay; an initiation unanswered for this long was lost instead.
const crossedWithin = 500 * time.Millisecond

// censusLead is how far before a round's start its census looks, for a
// packet stamped just before the round's own clock read.
const censusLead = 50 * time.Millisecond

// censusFrom is where a round's census starts: censusLead before the round,
// but never before the end of the pair's previous round.
func censusFrom(start, previousEnd time.Time) time.Time {
	if from := start.Add(-censusLead); from.After(previousEnd) {
		return from
	}
	return previousEnd
}

// countHandshakes counts the packets from from to end. A crossing's time
// is measured from start.
func countHandshakes(packets []handshakePacket, from, start, end time.Time) handshakeCensus {
	var c handshakeCensus
	var pending [2]time.Time
	for _, p := range packets {
		if p.at.Before(from) || p.at.After(end) {
			continue
		}
		switch p.kind {
		case 'i':
			c.initiations[p.from]++
			if other := pending[1-p.from]; !other.IsZero() && p.at.Sub(other) < crossedWithin {
				c.crossings = append(c.crossings, handshakeCrossing{after: other.Sub(start), apart: p.at.Sub(other)})
			}
			pending[p.from] = p.at
		case 'r':
			c.responses[p.from]++
			pending[1-p.from] = time.Time{}
		case 'c':
			c.cookies[p.from]++
		}
	}
	return c
}

func handshakeStats(runs []*handshakeRun) (median, worst time.Duration, undone, crossed, crossings int) {
	took := make([]time.Duration, 0, len(runs))
	for _, run := range runs {
		took = append(took, run.took)
		if !run.done {
			undone++
		}
		if n := len(run.census.crossings); n != 0 {
			crossed++
			crossings += n
		}
	}
	slices.Sort(took)
	if len(took) != 0 {
		median, worst = took[len(took)/2], took[len(took)-1]
	}
	return median, worst, undone, crossed, crossings
}

func logHandshakeMode(t *testing.T, label string, runs []*handshakeRun, limit time.Duration) {
	t.Helper()
	median, worst, undone, crossed, crossings := handshakeStats(runs)
	ceiling := ""
	if undone != 0 {
		ceiling = fmt.Sprintf(" or more (%d rounds had none within %s)", undone, limit)
	}
	var lower, higher int
	for _, run := range runs {
		lower += run.census.initiations[run.low]
		higher += run.census.initiations[1-run.low]
	}
	t.Logf("%s: %d rounds, first handshake after median %s, worst %s%s; %d rounds crossed, %d crossings in all; the lower key sent %d initiations, the higher %d",
		label, len(runs), median.Round(time.Millisecond), worst.Round(time.Millisecond), ceiling, crossed, crossings, lower, higher)
	var again, retries int
	var widest time.Duration
	for _, run := range runs {
		if len(run.census.crossings) == 0 {
			continue
		}
		var at []string
		for k, crossing := range run.census.crossings {
			at = append(at, fmt.Sprintf("+%s (%s apart)", crossing.after.Round(time.Millisecond), crossing.apart.Round(time.Microsecond)))
			widest = max(widest, crossing.apart)
			if k > 0 {
				again++
			}
		}
		// Each crossing but the last was followed by a retry that crossed
		// again; a round that came up had one more, which didn't.
		retries += len(run.census.crossings) - 1
		if run.done {
			retries++
		}
		took := "no handshake within " + limit.String()
		if run.done {
			took = "first handshake after " + run.took.Round(time.Millisecond).String()
		}
		t.Logf("%s: pair %d round %d crossed at %s; %s; initiations %d and %d, responses %d and %d",
			label, run.pair, run.round, strings.Join(at, ", "), took,
			run.census.initiations[0], run.census.initiations[1], run.census.responses[0], run.census.responses[1])
	}
	if crossed != 0 {
		t.Logf("%s: after a crossing, WireGuard's own retry crossed again %d times out of %d; the widest crossing was %s apart",
			label, again, retries, widest.Round(time.Microsecond))
	}
}

// kernelClock names the kernel and its tick rate, which sets how coarsely
// the timer wheel rounds WireGuard's 5 s retries.
func kernelClock() string {
	raw, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "kernel unknown"
	}
	release := strings.TrimSpace(string(raw))
	hz := "unknown"
	if config, err := os.ReadFile("/boot/config-" + release); err == nil {
		for line := range strings.SplitSeq(string(config), "\n") {
			if v, ok := strings.CutPrefix(line, "CONFIG_HZ="); ok {
				hz = v
			}
		}
	}
	return fmt.Sprintf("kernel %s, CONFIG_HZ=%s", release, hz)
}

// wireGuardDebug turns on the one kernel debug message that names a dropped
// handshake response, when the kernel has dynamic debug. The func it
// returns counts those messages so far; the kernel rate limits them to 10
// every 5 s, so the count is a floor. ok is false without dynamic debug.
func wireGuardDebug(ctx context.Context, t *testing.T) (count func() int, ok bool) {
	t.Helper()
	const query = `module wireguard format "Invalid handshake response" `
	for _, control := range []string{"/proc/dynamic_debug/control", "/sys/kernel/debug/dynamic_debug/control"} {
		if os.WriteFile(control, []byte(query+"+p\n"), 0o600) != nil {
			continue
		}
		t.Cleanup(func() { _ = os.WriteFile(control, []byte(query+"-p\n"), 0o600) })
		count := func() int {
			out, err := exec.CommandContext(ctx, "dmesg").Output()
			if err != nil {
				return -1
			}
			return bytes.Count(out, []byte("Invalid handshake response"))
		}
		return count, true
	}
	return func() int { return 0 }, false
}

// TestMeshFirstHandshakeOnRealKernel measures the time from the inner echo
// after a policy push that adds a peer to both ends' first WireGuard
// handshake, 50 times with both ends echoing at once, as before #1086, and
// 50 times with the agent's hold. It counts crossed initiations from a
// packet capture of each pair's link. With the hold, the lower key must
// start every round, the higher key must send no initiation, and every
// round must come up well within WireGuard's 5 s retry.
func TestMeshFirstHandshakeOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("creating private network namespaces needs DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Minute)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Log(kernelClock())
	invalid, debug := wireGuardDebug(ctx, t)
	if !debug {
		t.Log("the kernel has no dynamic debug, so only the packet capture shows crossings")
	}
	pairs := make([]*handshakePair, handshakePairs)
	for i := range pairs {
		pairs[i] = newHandshakePair(ctx, t, exe, i)
	}
	invalidBefore := invalid()
	together := runHandshakeMode(ctx, t, pairs, false, handshakeTogetherLimit)
	invalidTogether := invalid()
	held := runHandshakeMode(ctx, t, pairs, true, handshakeHeldLimit)
	invalidHeld := invalid()
	// Give each tcpdump a moment to write what the kernel has handed it
	// before the interrupt stops it.
	time.Sleep(250 * time.Millisecond)
	captured := make(map[int][]handshakePacket, len(pairs))
	for _, pair := range pairs {
		packets, err := pair.capture.packets(ctx)
		if err != nil {
			t.Fatalf("pair %d: %v", pair.id, err)
		}
		captured[pair.id] = packets
		var previousEnd time.Time
		for _, run := range slices.Concat(together, held) {
			if run.pair == pair.id {
				run.from = censusFrom(run.start, previousEnd)
				run.census = countHandshakes(packets, run.from, run.start, run.end)
				previousEnd = run.end
			}
		}
	}
	logHandshakeMode(t, "both ends at once (before #1086)", together, handshakeTogetherLimit)
	logHandshakeMode(t, "with the agent's hold", held, handshakeHeldLimit)
	if debug {
		t.Logf("the kernel logged at least %d dropped handshake responses with both ends at once, and %d with the hold",
			invalidTogether-invalidBefore, invalidHeld-invalidTogether)
	}
	var unseen int
	for _, run := range held {
		where := fmt.Sprintf("pair %d round %d with the hold", run.pair, run.round)
		if run.census.initiations[run.low] == 0 {
			// The round's handshake proves an initiation went out, so a round
			// that came up with none captured is the capture's miss, and only
			// says why. One that didn't come up fails below.
			unseen++
			t.Logf("%s: the packet capture saw no initiation from the lower key; %s", where,
				missedInitiation(captured[run.pair], run, pairs[run.pair].capture))
		}
		switch {
		case run.census.initiations[run.low] == 0 && !run.done:
			t.Errorf("%s: no first handshake within %s, and the packet capture saw no initiation from the lower key", where, handshakeHeldLimit)
		case run.census.initiations[1-run.low] != 0:
			// The higher key's held echo finds the session the lower key
			// started, so its kernel never initiates.
			t.Errorf("%s: the higher key sent %d initiations", where, run.census.initiations[1-run.low])
		case len(run.census.crossings) != 0:
			t.Errorf("%s: the two ends' initiations crossed %d times", where, len(run.census.crossings))
		case !run.done || run.took >= handshakeHeldWorst:
			t.Errorf("%s: the first handshake took %s or more, limit %s", where, run.took, handshakeHeldWorst)
		}
	}
	// A round the capture missed can't show the higher key stayed quiet, so
	// the capture must see nearly all of them.
	if unseen*10 > len(held) {
		t.Errorf("the packet capture missed the lower key's initiation in %d of %d rounds with the hold, too many to show the higher key never initiates", unseen, len(held))
	}
}

// missedInitiation says, for a round whose census found no initiation from
// the lower key, where the capture's nearest ones were and how the capture
// ended, to tell a packet stamped outside the round from one never captured.
func missedInitiation(packets []handshakePacket, run *handshakeRun, capture *handshakeCapture) string {
	var before, after time.Time
	for _, p := range packets {
		if p.kind != 'i' || p.from != run.low {
			continue
		}
		if p.at.Before(run.from) {
			before = p.at
		} else if p.at.After(run.end) && after.IsZero() {
			after = p.at
		}
	}
	near := func(at time.Time) string {
		if at.IsZero() {
			return "none"
		}
		return fmt.Sprintf("%+dms from the round's start", at.Sub(run.start).Milliseconds())
	}
	took := "no handshake"
	if run.done {
		took = "handshake after " + run.took.Round(time.Millisecond).String()
	}
	return fmt.Sprintf("%s; census from %dms before the start to %s after it; the lower key's nearest initiation before: %s, after: %s; the capture stopped %s after the round ended; %s",
		took, run.start.Sub(run.from).Milliseconds(), run.end.Sub(run.start).Round(time.Millisecond),
		near(before), near(after), capture.stopped.Sub(run.end).Round(time.Millisecond), capture.summary())
}

func TestHandshakeCensusCountsCrossedInitiations(t *testing.T) {
	wan := [2]string{"198.51.100.1", "198.51.100.2"}
	// Two crossed rounds 5.4 s apart, as on one kernel, then the third
	// initiation is answered.
	capture := `
1765155600.000100 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 148
1765155600.000140 IP 198.51.100.2.51820 > 198.51.100.1.51820: UDP, length 148
1765155600.000400 IP 198.51.100.2.51820 > 198.51.100.1.51820: UDP, length 92
1765155600.000420 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 92
1765155605.423100 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 148
1765155605.423110 IP 198.51.100.2.51820 > 198.51.100.1.51820: UDP, length 148
1765155605.423400 IP 198.51.100.2.51820 > 198.51.100.1.51820: UDP, length 92
1765155605.423430 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 92
1765155610.851000 IP 198.51.100.2.51820 > 198.51.100.1.51820: UDP, length 148
1765155610.851300 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 92
1765155620.000000 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 148
1765155620.000300 IP 198.51.100.2.51820 > 198.51.100.1.51820: UDP, length 92
1765155630.000000 IP 198.51.100.2.51820 > 198.51.100.1.51820: UDP, length 148
1765155632.000000 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 148
1765155632.000100 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 64
`
	packets, err := parseHandshakeCapture(capture, wan)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1765155600, 0)
	crossed := countHandshakes(packets, censusFrom(start, time.Time{}), start, start.Add(17*time.Second))
	want := []handshakeCrossing{{after: 100 * time.Microsecond, apart: 40 * time.Microsecond}, {after: 5423100 * time.Microsecond, apart: 10 * time.Microsecond}}
	if !slices.Equal(crossed.crossings, want) || crossed.initiations != [2]int{2, 3} || crossed.responses != [2]int{3, 2} {
		t.Fatalf("crossed rounds: %+v", crossed)
	}
	// One end's initiation answered at once: the hold's round.
	clean := countHandshakes(packets, censusFrom(start.Add(20*time.Second), start.Add(18*time.Second)), start.Add(20*time.Second), start.Add(21*time.Second))
	if len(clean.crossings) != 0 || clean.initiations != [2]int{1, 0} || clean.responses != [2]int{0, 1} {
		t.Fatalf("a clean round: %+v", clean)
	}
	// The census looks censusLead back, but not into the previous round.
	early := start.Add(20030 * time.Millisecond)
	if c := countHandshakes(packets, censusFrom(early, time.Time{}), early, start.Add(21*time.Second)); c.initiations != [2]int{1, 0} {
		t.Fatalf("a packet stamped just before the round: %+v", c)
	}
	if c := countHandshakes(packets, censusFrom(early, start.Add(20001*time.Millisecond)), early, start.Add(21*time.Second)); c.initiations != [2]int{} || c.responses != [2]int{} {
		t.Fatalf("a packet from the previous round: %+v", c)
	}
	// An initiation unanswered for 2 s was lost, not crossed.
	lost := countHandshakes(packets, censusFrom(start.Add(30*time.Second), start.Add(29*time.Second)), start.Add(30*time.Second), start.Add(33*time.Second))
	if len(lost.crossings) != 0 || lost.initiations != [2]int{1, 1} || lost.cookies != [2]int{1, 0} {
		t.Fatalf("a lost initiation: %+v", lost)
	}
	for _, line := range []string{
		"1765155600.000100 IP 198.51.100.3.51820 > 198.51.100.2.51820: UDP, length 148",
		"1765155600.000100 IP 198.51.100.1.51820 > 198.51.100.2.51820: UDP, length 32",
		"1765155600.000100 IP6 2001:db8::1.51820 > 2001:db8::2.51820: UDP, length 148",
	} {
		if _, err := parseHandshakeCapture(line, wan); err == nil {
			t.Errorf("parsed %q", line)
		}
	}
	runs := []*handshakeRun{
		{took: 3 * time.Millisecond, done: true},
		{took: 10851 * time.Millisecond, done: true, census: crossed},
		{took: 17 * time.Second, census: handshakeCensus{crossings: want}},
	}
	median, worst, undone, rounds, crossings := handshakeStats(runs)
	if median != 10851*time.Millisecond || worst != 17*time.Second || undone != 1 || rounds != 2 || crossings != 4 {
		t.Fatalf("stats: median %s, worst %s, %d undone, %d rounds crossed, %d crossings", median, worst, undone, rounds, crossings)
	}
}
