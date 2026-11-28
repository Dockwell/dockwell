// SPDX-License-Identifier: AGPL-3.0-only

// Package terminal runs a server's terminals for a person: root's login shell on
// a pseudo-terminal the agent holds, apart from any stream, so a connection that
// drops leaves it running, and the newest of what it printed kept for the next
// attachment. What's typed and printed is never written anywhere. See
// docs/adr/0037-a-terminal-on-a-server.md and docs/security/terminal.md.
package terminal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/human"
)

// Limits (ADR 0037).
const (
	// MaxOpen is how many terminals a server has at once.
	MaxOpen = 8
	// Keep is how much of what a terminal printed it keeps for the next
	// attachment, and how much an attachment may fall behind before the shell
	// waits for it.
	Keep = 256 << 10
	// MaxInput is how much of what's typed a terminal holds that its shell hasn't
	// read yet.
	MaxInput = 256 << 10
	// MaxWrite is the most one write carries.
	MaxWrite = 64 << 10
	// DetachedFor ends a terminal nobody has been attached to for this long.
	DetachedFor = 10 * time.Minute
	// IdleFor ends a terminal nothing has been typed into for this long.
	IdleFor = time.Hour
	// MaxColumns bounds a terminal's width.
	MaxColumns = 500
	// MaxRows bounds a terminal's height.
	MaxRows = 200
)

// chunk is the most one message carries of what a terminal printed.
const chunk = 32 << 10

// hangUpWait is how long a shell that was hung up gets to exit before it and what
// it started are killed.
const hangUpWait = 3 * time.Second

// drainWait is how long what a shell wrote last gets to be read once it exits.
const (
	drainWait       = 200 * time.Millisecond
	hostStartWithin = 5 * time.Second
	maxHostStarts   = 4
)

// ErrNotFound is a terminal this agent doesn't have.
var ErrNotFound = errors.New("there's no such terminal on this server")

// Options configures a Manager.
type Options struct {
	Logger *slog.Logger
	// Shell runs in place of root's login shell, with its arguments, as for a
	// test. Nil runs root's.
	Shell []string
	// Home is where Shell starts. Empty is root's home.
	Home string
	// Passwd is where root's account is read. Empty is /etc/passwd.
	Passwd string
	// DetachedFor and IdleFor change the package's limits, as for a test.
	DetachedFor, IdleFor time.Duration
	// Docker opens shells in this server's containers. Nil opens none.
	Docker *docker.Client
	// AsGoodAsRoot says whether a container, by its full ID, reaches as far as root
	// on the server, so a shell in it takes a passkey. Nil counts every one so.
	AsGoodAsRoot func(ctx context.Context, container string) (bool, error)
	// BeforeSetWriter can delay writer decisions in integration tests.
	BeforeSetWriter func(context.Context, *agentv1.SetTerminalWriterCall)
	// Now is the clock. Nil is time.Now.
	Now func() time.Time
}

// Manager holds a server's terminals, across the agent's streams.
type Manager struct {
	opts   Options
	logger *slog.Logger
	now    func() time.Time

	mu         sync.Mutex
	open       map[string]*Terminal // nil reserves a place while its shell starts
	starting   sync.WaitGroup
	hostStarts chan struct{}
	startHost  func(cols, rows uint16, directory string) (process, string, error)
	stopping   bool
	ended      []*agentv1.TerminalEnded // not yet told
	ready      chan struct{}            // signalled when ended has something
}

// New returns a Manager with no terminals. Run it for its timeouts to apply.
func New(opts Options) *Manager {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.DetachedFor <= 0 {
		opts.DetachedFor = DetachedFor
	}
	if opts.IdleFor <= 0 {
		opts.IdleFor = IdleFor
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	m := &Manager{opts: opts, logger: opts.Logger, now: now, open: map[string]*Terminal{}, ready: make(chan struct{}, 1), hostStarts: make(chan struct{}, maxHostStarts)}
	m.startHost = m.startOnServer
	return m
}

// Run ends terminals that time out, until ctx is done, then hangs up every one: a
// shell is the agent's child, and goes with it. The control plane hears from the
// next agent's hello that they're gone.
func (m *Manager) Run(ctx context.Context) {
	every := min(m.opts.DetachedFor, m.opts.IdleFor) / 10
	every = max(min(every, 15*time.Second), 10*time.Millisecond)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			m.closeAll()
			return
		case <-tick.C:
			m.expire()
		}
	}
}

func (m *Manager) expire() {
	now := m.now()
	for _, t := range m.terminals() {
		t.mu.Lock()
		detached := (len(t.attachments) == 0 && now.Sub(t.detachedSince) >= m.opts.DetachedFor) ||
			(t.shared && t.attachments[""] == nil && now.Sub(t.ownerDetachedSince) >= m.opts.DetachedFor)
		idle := now.Sub(t.lastInput) >= m.opts.IdleFor
		t.mu.Unlock()
		switch {
		case detached:
			go t.hangUp(dockwellv1.TerminalEndReason_TERMINAL_END_REASON_DETACHED,
				fmt.Sprintf("Nobody was connected to it for %s, so it closed.", human.Duration(m.opts.DetachedFor)))
		case idle:
			go t.hangUp(dockwellv1.TerminalEndReason_TERMINAL_END_REASON_IDLE,
				fmt.Sprintf("Nothing was typed into it for %s, so it closed.", human.Duration(m.opts.IdleFor)))
		}
	}
}

func (m *Manager) closeAll() {
	m.mu.Lock()
	m.stopping = true
	m.mu.Unlock()
	// No more starts can be added. Those in flight must finish before their
	// shells can be hung up, including one Docker hasn't opened yet.
	m.starting.Wait()
	var wg sync.WaitGroup
	for _, t := range m.terminals() {
		wg.Go(func() {
			t.hangUp(dockwellv1.TerminalEndReason_TERMINAL_END_REASON_AGENT_RESTARTED, "The agent stopped, and its shell with it.")
		})
	}
	wg.Wait()
}

func (m *Manager) terminals() []*Terminal {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Terminal, 0, len(m.open))
	for _, t := range m.open {
		if t != nil {
			out = append(out, t)
		}
	}
	return out
}

func (m *Manager) get(id string) (*Terminal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.open[id]; t != nil {
		return t, nil
	}
	return nil, fmt.Errorf("%w: %s may have ended. Open another", ErrNotFound, id)
}

// Known is every terminal the control plane hasn't heard the end of: those open,
// and those whose end hasn't gone yet.
func (m *Manager) Known() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.open)+len(m.ended))
	for id, t := range m.open {
		if t != nil {
			out = append(out, id)
		}
	}
	for _, e := range m.ended {
		out = append(out, e.GetId())
	}
	slices.Sort(out)
	return out
}

// Ended signals when a terminal's end is there to tell, with TakeEnded.
func (m *Manager) Ended() <-chan struct{} { return m.ready }

// TakeEnded returns what there is to tell of terminals that ended. Give back what
// couldn't be sent with Untold, so the next stream tells it.
func (m *Manager) TakeEnded() []*agentv1.TerminalEnded {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.ended
	m.ended = nil
	return out
}

// Untold gives back ends that couldn't be told.
func (m *Manager) Untold(ended []*agentv1.TerminalEnded) {
	if len(ended) == 0 {
		return
	}
	m.mu.Lock()
	m.ended = append(ended, m.ended...)
	m.mu.Unlock()
	m.signal()
}

func (m *Manager) signal() {
	select {
	case m.ready <- struct{}{}:
	default:
	}
}

// ValidateWorkingDirectory checks the optional host-only path that cmd.Dir uses.
func ValidateWorkingDirectory(directory, container, containerID string) error {
	if directory == "" {
		return nil
	}
	if container != "" || containerID != "" {
		return errors.New("a starting folder is available only for a server terminal")
	}
	return files.CheckPath(directory)
}

// Open starts root's login shell on a new terminal, or the first shell a container
// has, in it. A container that's as good as root on the server takes a passkey,
// which call says confirmed it, or Open returns ErrNeedsStepUp and starts nothing.
func (m *Manager) Open(ctx context.Context, call *agentv1.OpenTerminalCall) (*agentv1.OpenTerminalResult, error) {
	if err := ValidateWorkingDirectory(call.GetWorkingDirectory(), call.GetContainer(), call.GetContainerId()); err != nil {
		return nil, err
	}
	if err := ValidateContainerTarget(call.GetContainer(), call.GetContainerId(), call.GetArgv()); err != nil {
		return nil, err
	}
	if err := ValidateDatabaseConsole(call.GetContainer(), call.GetContainerId(), call.GetArgv(), call.GetDatabaseConsole(), call.GetDatabase()); err != nil {
		return nil, err
	}
	id := call.GetId()
	if id == "" {
		return nil, errors.New("a terminal needs an ID; the control plane gives it one")
	}
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil, errors.New("the agent is stopping, so it can't open a terminal. Wait for it to reconnect, then open another")
	}
	if _, taken := m.open[id]; taken {
		m.mu.Unlock()
		return nil, fmt.Errorf("there's a terminal %s on this server already", id)
	}
	if len(m.open) >= MaxOpen {
		m.mu.Unlock()
		return nil, fmt.Errorf("this server has %d terminals open, which is as many as it keeps. Close one, then open another", MaxOpen)
	}
	// Reserve the place, without publishing an uninitialized process or timers.
	m.open[id] = nil
	m.starting.Add(1)
	m.mu.Unlock()
	defer m.starting.Done()
	cols, rows := clampColumns(call.GetColumns()), clampRows(call.GetRows())
	var (
		proc  process
		title string
		in    found
		err   error
	)
	if container, exact := call.GetContainer(), call.GetContainerId(); container != "" || exact != "" {
		proc, title, in, err = m.startInContainer(ctx, container, exact, call.GetArgv(), call.GetDatabaseConsole(), call.GetDatabase(), call.GetConfirmed(), cols, rows)
	} else {
		proc, title, err = m.openOnServer(ctx, cols, rows, call.GetWorkingDirectory())
	}
	if err != nil {
		m.mu.Lock()
		delete(m.open, id)
		m.mu.Unlock()
		if errors.Is(err, ErrNeedsStepUp) {
			return &agentv1.OpenTerminalResult{NeedsStepUp: true, ContainerId: in.id, ContainerName: in.name}, nil
		}
		return nil, err
	}
	m.mu.Lock()
	t := &Terminal{m: m, id: id, record: call.GetRecord(), out: newOutput(Keep), changed: make(chan struct{}), exited: make(chan struct{}), removed: make(chan struct{}), columns: uint32(cols), rows: uint32(rows)}
	t.begin(proc, title)
	m.open[id] = t
	m.mu.Unlock()
	m.logger.Info("opened a terminal", slog.String("terminal", id), slog.String("as", title))
	return &agentv1.OpenTerminalResult{Title: t.title, Opened: timestamppb.New(t.opened), ContainerId: in.id, ContainerName: in.name}, nil
}

// Close hangs up a terminal's shell, and says how it ended.
func (m *Manager) Close(id string, reason dockwellv1.TerminalEndReason) (*dockwellv1.TerminalEnd, error) {
	t, err := m.get(id)
	if err != nil {
		return nil, err
	}
	message := "It was closed."
	switch reason {
	case dockwellv1.TerminalEndReason_TERMINAL_END_REASON_SIGNED_OUT:
		message = "The session that opened it ended, so it closed."
	case dockwellv1.TerminalEndReason_TERMINAL_END_REASON_CONTROL_PLANE_RESTARTED:
		message = "The control plane restarted, so it closed."
	case dockwellv1.TerminalEndReason_TERMINAL_END_REASON_SERVER_REMOVED:
		message = "Its server was removed from Dockwell, so it closed."
	default:
		reason = dockwellv1.TerminalEndReason_TERMINAL_END_REASON_CLOSED
	}
	return t.hangUp(reason, message), nil
}

// WorkingDirectory returns a host terminal's live working directory when it can
// be read from /proc, together with the shell account's home directory as a
// fallback. For a container shell, both are empty because the server's Files
// view shows the host filesystem rather than the container's.
func (m *Manager) WorkingDirectory(id string) (*agentv1.TerminalCwdResult, error) {
	t, err := m.get(id)
	if err != nil {
		return nil, err
	}
	cwd, home := t.proc.cwd()
	if home == "" {
		if _, isHost := t.proc.(*ptyShell); isHost {
			home = m.defaultHome()
		}
	}
	return &agentv1.TerminalCwdResult{Cwd: cwd, Home: home}, nil
}

func (m *Manager) defaultHome() string {
	if m.opts.Home != "" && strings.HasPrefix(m.opts.Home, "/") {
		return filepath.Clean(m.opts.Home)
	}
	acct := accountOf(cmpOr(m.opts.Passwd, "/etc/passwd"), os.Getuid())
	if strings.HasPrefix(acct.home, "/") {
		return filepath.Clean(acct.home)
	}
	return "/"
}

// Conn is one attachment's stream: what the terminal prints goes up it, and
// what's typed comes down.
type Conn interface {
	Send(*agentv1.TerminalRequest) error
	Receive() (*agentv1.TerminalResponse, error)
}

// Attach carries a terminal's bytes over conn until ctx ends, conn fails, another
// attachment takes its place, or the terminal ends, which the result says. The
// first message names call's stream. Cancel conn's context once it returns, as a
// receive may still wait on it.
func (m *Manager) Attach(ctx context.Context, call *agentv1.AttachTerminalCall, conn Conn) (*agentv1.AttachTerminalResult, error) {
	t, err := m.get(call.GetId())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a, from, taken, generation := t.attach(ctx, call, conn, cancel)
	defer t.detach(a)
	t.resizeFor(a, 0, call.GetColumns(), call.GetRows(), true)
	t.mu.Lock()
	a.columns, a.rows = t.columns, t.rows
	t.mu.Unlock()
	if err := a.send(&agentv1.TerminalRequest{
		Stream: call.GetStream(), Offset: from, InputOffset: taken, Generation: generation, Columns: a.columns, Rows: a.rows,
	}); err != nil {
		return nil, err
	}
	received := make(chan error, 1)
	go func() { received <- t.receive(ctx, a, conn) }()
	for {
		frame, end, moved, wait := t.next(a)
		switch {
		case moved:
			return &agentv1.AttachTerminalResult{Moved: true}, nil
		case frame != nil:
			if err := a.send(frame); err != nil {
				return nil, err
			}
			if len(frame.GetData()) > 0 {
				t.sentTo(a, frame.GetOffset()+uint64(len(frame.GetData())))
			}
			continue
		case end != nil:
			if err := a.send(&agentv1.TerminalRequest{End: end}); err != nil {
				return nil, err
			}
			return &agentv1.AttachTerminalResult{End: end}, nil
		}
		select {
		case <-wait:
		case err := <-received:
			if ctx.Err() == nil && err != nil {
				return nil, err
			}
			return t.left(a, ctx.Err())
		case <-ctx.Done():
			return t.left(a, ctx.Err())
		}
	}
}

// Terminal is one shell on its pseudo-terminal.
type Terminal struct {
	m      *Manager
	id     string
	record string
	title  string
	opened time.Time
	proc   process
	exited chan struct{} // closed once the shell has exited
	// removed is closed once the terminal is out of what's open, and its end is
	// to be told, so a hang-up returns only then, whoever finished it.
	removed chan struct{}

	mu                 sync.Mutex
	out                *output
	changed            chan struct{} // closed and replaced whenever something here changes
	attachments        map[string]*attachment
	detachedSince      time.Time
	ownerDetachedSince time.Time
	shared             bool
	writer             string
	generation         uint64
	resizing           sync.Mutex
	resizeInProgress   bool
	columns, rows      uint32
	lastInput          time.Time
	taken              uint64 // of all that's been typed
	input              []byte // typed, not yet written to the shell
	end                *dockwellv1.TerminalEnd
}

// notify wakes whatever waits on the terminal. Call it with mu held.
func (t *Terminal) notify() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// openOnServer bounds the actual shell start, including a chdir in the child.
// A start left on a dead mount holds its own place until it can be reaped.
func (m *Manager) openOnServer(ctx context.Context, cols, rows uint16, directory string) (process, string, error) {
	select {
	case m.hostStarts <- struct{}{}:
	default:
		return nil, "", errors.New("several server shells are still starting. Check the server's mounts, then try again")
	}
	ctx, cancel := context.WithTimeout(ctx, hostStartWithin)
	defer cancel()
	type started struct {
		process process
		title   string
		err     error
	}
	answer := make(chan started)
	go func() {
		defer func() { <-m.hostStarts }()
		proc, title, err := m.startHost(cols, rows, directory)
		select {
		case answer <- started{proc, title, err}:
		case <-ctx.Done():
			if proc != nil {
				proc.signal(syscall.SIGKILL)
				_ = proc.close()
				_, _ = proc.wait(nil)
			}
		}
	}()
	select {
	case out := <-answer:
		return out.process, out.title, out.err
	case <-ctx.Done():
		return nil, "", errors.New("the server's shell stopped answering while it started. Check the starting folder and its mount, then try again")
	}
}

// startOnServer runs the agent's own user's login shell, root's on a server, on a
// pseudo-terminal, and says who it runs as where.
func (m *Manager) startOnServer(cols, rows uint16, directory string) (process, string, error) {
	opts := m.opts
	acct := accountOf(cmpOr(opts.Passwd, "/etc/passwd"), os.Getuid())
	var cmd *exec.Cmd
	if len(opts.Shell) > 0 {
		// Not tied to a context: a shell ends when it's hung up, not when a call does.
		cmd = exec.CommandContext(context.WithoutCancel(context.Background()), opts.Shell[0], opts.Shell[1:]...) //nolint:gosec // a test's own shell
		acct.shell = opts.Shell[0]
	} else {
		if acct.shell == "" {
			return nil, "", fmt.Errorf("this server has no shell for %s: /etc/passwd names none that runs, and there's no /bin/bash or /bin/sh. "+
				"Connect over SSH to fix %s's shell", acct.name, acct.name)
		}
		cmd = &exec.Cmd{Path: acct.shell, Args: []string{"-" + filepath.Base(acct.shell)}} // a login shell
	}
	if opts.Home != "" {
		acct.home = opts.Home
	}
	cmd.Env = environment(acct)
	cmd.Dir = "/"
	if st, err := os.Stat(acct.home); err == nil && st.IsDir() && unix.Access(acct.home, unix.X_OK) == nil {
		cmd.Dir = acct.home
	}
	home := cmd.Dir
	if directory != "" {
		cmd.Dir = directory
	}
	p, err := start(cmd, cols, rows)
	if err != nil {
		return nil, "", fmt.Errorf("can't start a shell: %w", err)
	}
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	return &ptyShell{pty: p, cmd: cmd, home: home}, acct.name + "@" + cmpOr(host, "server"), nil
}

// begin carries proc's terminal from now on.
func (t *Terminal) begin(proc process, title string) {
	t.proc, t.title = proc, title
	now := t.m.now()
	t.opened, t.lastInput, t.detachedSince, t.ownerDetachedSince = now, now, now, now
	read := make(chan struct{})
	go t.readOutput(read)
	go t.writeInput()
	go t.wait(read)
}

// readOutput keeps what the shell prints and waits if the writer falls behind,
// like SSH. Other attachments read what remains in the ring at their own pace.
func (t *Terminal) readOutput(done chan<- struct{}) {
	defer close(done)
	buf := make([]byte, chunk)
	for {
		t.mu.Lock()
		writer := t.attachments[t.writer]
		for t.end == nil && writer != nil && writer.sent >= t.out.start && t.out.end-writer.sent >= Keep {
			wait := t.changed
			t.mu.Unlock()
			<-wait
			t.mu.Lock()
			writer = t.attachments[t.writer]
		}
		room := chunk
		if writer != nil && writer.sent >= t.out.start && t.end == nil {
			room = min(room, Keep-int(t.out.end-writer.sent)) //nolint:gosec // bounded by the ring
		}
		ended := t.end != nil && t.end.GetReason() != dockwellv1.TerminalEndReason_TERMINAL_END_REASON_EXITED
		t.mu.Unlock()
		if ended {
			return
		}
		n, err := t.proc.Read(buf[:room])
		if n > 0 {
			t.mu.Lock()
			t.out.write(buf[:n])
			t.notify()
			t.mu.Unlock()
		}
		if err != nil {
			if !isHangUp(err) {
				t.m.logger.Warn("can't read a terminal; ending it", slog.String("terminal", t.id), slog.String("error", err.Error()))
			}
			return
		}
	}
}

// inputPiece is the most of what's typed one write to the shell carries.
const inputPiece = 4 << 10

// writeInput writes what's typed to the shell, in order, a piece at a time. A
// piece leaves the queue only once the shell has it, so what's being written still
// counts, and the queue never holds more than MaxInput, however long a write blocks.
func (t *Terminal) writeInput() {
	piece := make([]byte, 0, inputPiece)
	for {
		t.mu.Lock()
		for len(t.input) == 0 && t.end == nil {
			wait := t.changed
			t.mu.Unlock()
			<-wait
			t.mu.Lock()
		}
		if t.end != nil {
			t.mu.Unlock()
			return
		}
		piece = append(piece[:0], t.input[:min(len(t.input), inputPiece)]...)
		t.mu.Unlock()
		n, err := t.proc.Write(piece)
		t.mu.Lock()
		t.input = t.input[n:]
		if len(t.input) == 0 {
			t.input = nil
		}
		t.notify() // there's room for more
		t.mu.Unlock()
		if err != nil {
			if !isHangUp(err) {
				t.m.logger.Warn("can't write to a terminal", slog.String("terminal", t.id), slog.String("error", err.Error()))
			}
			return
		}
	}
}

// wait ends the terminal when its shell exits, once what it wrote last is read.
func (t *Terminal) wait(read <-chan struct{}) {
	code, err := t.proc.wait(read)
	close(t.exited)
	message := fmt.Sprintf("The shell exited with code %d.", code)
	if code < 0 {
		message = fmt.Sprintf("The shell ended: %s.", err)
	}
	t.mu.Lock()
	if t.end == nil {
		t.end = &dockwellv1.TerminalEnd{Reason: dockwellv1.TerminalEndReason_TERMINAL_END_REASON_EXITED, ExitCode: int32(code), Message: message} //nolint:gosec // an exit status, at most 255, or 128 and a signal
	}
	t.mu.Unlock()
	// A program the shell left running can hold the terminal open; it's hung up
	// once this is done, as SSH does.
	select {
	case <-read:
	case <-time.After(drainWait):
	}
	t.finish()
}

// hangUp ends the terminal for reason, hangs up its shell, and kills it and what it
// started if they're still there after hangUpWait. It returns how the terminal
// ended, which is what came first.
func (t *Terminal) hangUp(reason dockwellv1.TerminalEndReason, message string) *dockwellv1.TerminalEnd {
	t.mu.Lock()
	if t.end == nil {
		t.end = &dockwellv1.TerminalEnd{Reason: reason, Message: message}
	}
	end := t.end
	t.notify()
	t.mu.Unlock()
	t.proc.signal(syscall.SIGHUP)
	t.finish()
	select {
	case <-t.exited:
	case <-time.After(hangUpWait):
		t.proc.signal(syscall.SIGKILL)
	}
	return end
}

// finish closes the terminal's side of the pseudo-terminal, which hangs up the
// shell's, and tells the control plane how it ended, once. Whoever calls it second,
// as a hang-up does once its shell exited first, returns only once the first has
// taken the terminal out of what's open, so a place a close frees is free (#716).
func (t *Terminal) finish() {
	t.mu.Lock()
	first := t.end.GetTime() == nil
	if first {
		t.end.Time = timestamppb.New(t.m.now())
	}
	end := t.end
	t.notify()
	t.mu.Unlock()
	if !first {
		<-t.removed
		return
	}
	_ = t.proc.close()
	m := t.m
	m.mu.Lock()
	delete(m.open, t.id)
	m.ended = append(m.ended, &agentv1.TerminalEnded{Id: t.id, Record: t.record, End: end, Opened: timestamppb.New(t.opened)})
	m.mu.Unlock()
	close(t.removed)
	m.signal()
	m.logger.Info("a terminal ended", slog.String("terminal", t.id), slog.String("reason", end.GetReason().String()))
}

// attachment is one stream a terminal's bytes go over.
type attachment struct {
	cancel        context.CancelFunc
	sendMu        sync.Mutex
	conn          Conn
	sent          uint64 // what's gone, by the terminal's mu
	moved         bool   // by the terminal's mu
	participant   string
	columns, rows uint32 // geometry last sent on this attachment
	readOnly      bool
	ctx           context.Context //nolint:containedctx // this attachment stops with its stream
}

// SetWriter changes who can type. Delayed calls and delayed writes from older
// tenures are fenced independently of the attachment's lifetime.
func (m *Manager) SetWriter(ctx context.Context, call *agentv1.SetTerminalWriterCall) error {
	if m.opts.BeforeSetWriter != nil {
		m.opts.BeforeSetWriter(ctx, call)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	t, err := m.get(call.GetId())
	if err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	who := call.GetParticipant()
	if t.end == nil && call.GetGeneration() == t.generation && who == t.writer {
		return nil
	}
	if t.end != nil || call.GetGeneration() <= t.generation {
		return errors.New("the terminal's control changed; try again")
	}
	if a := t.attachments[who]; who != "" && (a == nil || a.readOnly || a.ctx.Err() != nil) {
		return errors.New("the requested writer must be connected with permission to join")
	}
	t.writer, t.generation, t.taken = who, call.GetGeneration(), 0
	t.notify()
	return nil
}

func (t *Terminal) attach(ctx context.Context, call *agentv1.AttachTerminalCall, conn Conn, cancel context.CancelFunc) (a *attachment, from, taken, generation uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.attachments == nil {
		t.attachments = make(map[string]*attachment)
	}
	who := call.GetParticipant()
	if prev := t.attachments[who]; prev != nil {
		prev.moved = true
		prev.cancel()
	}
	a = &attachment{
		cancel: cancel, conn: conn, sent: min(max(call.GetOffset(), t.out.start), t.out.end),
		participant: who, readOnly: call.GetReadOnly(), ctx: ctx,
	}
	t.attachments[who] = a
	t.shared = t.shared || who != ""
	t.notify()
	if who == t.writer {
		taken = t.taken
	}
	return a, a.sent, taken, t.generation
}

// left is how an attachment that stopped before the terminal ended went.
func (t *Terminal) left(a *attachment, err error) (*agentv1.AttachTerminalResult, error) {
	t.mu.Lock()
	moved := a.moved
	t.mu.Unlock()
	if moved {
		return &agentv1.AttachTerminalResult{Moved: true}, nil
	}
	return &agentv1.AttachTerminalResult{}, err
}

// detach lets the terminal go on without a, if it still has it.
func (t *Terminal) detach(a *attachment) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.attachments[a.participant] == a {
		delete(t.attachments, a.participant)
		if a.participant == "" {
			t.ownerDetachedSince = t.m.now()
		}
		if len(t.attachments) == 0 {
			t.detachedSince = t.m.now()
		}
		t.notify()
	}
}

func (a *attachment) send(m *agentv1.TerminalRequest) error {
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	return a.conn.Send(m)
}

// next returns what a has yet to send, or how the terminal ended once a has sent
// all it printed, or that another attachment took a's place, or what to wait on.
func (t *Terminal) next(a *attachment) (frame *agentv1.TerminalRequest, end *dockwellv1.TerminalEnd, moved bool, wait <-chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if a.moved {
		return nil, nil, true, nil
	}
	if t.resizeInProgress && t.end == nil {
		return nil, nil, false, t.changed
	}
	if a.columns != t.columns || a.rows != t.rows {
		a.columns, a.rows = t.columns, t.rows
		return &agentv1.TerminalRequest{Columns: a.columns, Rows: a.rows}, nil, false, nil
	}
	if a.sent < t.out.start {
		a.sent = t.out.start
	}
	if a.sent < t.out.end {
		return &agentv1.TerminalRequest{Offset: a.sent, Data: t.out.read(a.sent, chunk)}, nil, false, nil
	}
	if t.end != nil && t.end.GetTime() != nil {
		return nil, t.end, false, nil
	}
	return nil, nil, false, t.changed
}

func (t *Terminal) sentTo(a *attachment, off uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	a.sent = max(a.sent, off)
	t.notify()
}

// receive takes what's typed, and the terminal's size, from conn, and answers each
// write with how much the terminal has taken.
func (t *Terminal) receive(ctx context.Context, a *attachment, conn Conn) error {
	for {
		down, err := conn.Receive()
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		t.resizeFor(a, down.GetGeneration(), down.GetColumns(), down.GetRows(), false)
		if len(down.GetData()) == 0 {
			continue // a resize alone has no answer
		}
		taken, allowed := t.accept(a, down.GetGeneration(), down.GetOffset(), down.GetData())
		if err := a.send(&agentv1.TerminalRequest{
			InputOffset: taken, Taken: true, Generation: down.GetGeneration(), Refused: !allowed,
		}); err != nil {
			return err
		}
	}
}

// canWrite checks both the agent's current attachment and the current tenure.
func (t *Terminal) canWrite(a *attachment) bool {
	return t.end == nil && a.ctx.Err() == nil && t.attachments[a.participant] == a && a.participant == t.writer && !a.readOnly
}

// accept takes what's typed from off, skipping what the terminal has taken already,
// as far as there's room, and reports how much it has taken in this tenure.
func (t *Terminal) accept(a *attachment, generation, off uint64, data []byte) (uint64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.canWrite(a) || generation != t.generation {
		return 0, false
	}
	if off > t.taken || len(data) == 0 {
		return t.taken, true // a gap: the client sends again from what it's told
	}
	skip := t.taken - off
	if skip >= uint64(len(data)) {
		return t.taken, true
	}
	data = data[skip:]
	n := min(len(data), MaxInput-len(t.input))
	if n <= 0 {
		return t.taken, true
	}
	t.input = append(t.input, data[:n]...)
	t.taken += uint64(n)
	t.lastInput = t.m.now()
	t.notify()
	return t.taken, true
}

// resizeFor orders resizes without holding the terminal lock across Docker I/O.
func (t *Terminal) resizeFor(a *attachment, generation uint64, cols, rows uint32, attaching bool) {
	hasSize := cols > 0 && rows > 0
	if !attaching && !hasSize {
		return
	}
	t.resizing.Lock()
	defer t.resizing.Unlock()
	t.mu.Lock()
	allowed := t.canWrite(a) && (attaching || generation == t.generation)
	cols, rows = uint32(clampColumns(cols)), uint32(clampRows(rows))
	resize := allowed && hasSize && (t.columns != cols || t.rows != rows)
	if resize {
		t.resizeInProgress = true
	}
	t.mu.Unlock()
	if resize {
		err := t.proc.resize(clampColumns(cols), clampRows(rows))
		t.mu.Lock()
		t.resizeInProgress = false
		if err == nil {
			t.columns, t.rows = cols, rows
		}
		t.notify()
		t.mu.Unlock()
		if err != nil && !isHangUp(err) {
			t.m.logger.Warn("can't resize a terminal", slog.String("terminal", t.id), slog.String("error", err.Error()))
		}
	}
	if allowed && attaching {
		// A full-screen program redraws when a writer reconnects.
		t.proc.redraw()
	}
}

func clampColumns(n uint32) uint16 { return uint16(min(max(n, 2), MaxColumns)) }
func clampRows(n uint32) uint16    { return uint16(min(max(n, 1), MaxRows)) }

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
