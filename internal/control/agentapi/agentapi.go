// SPDX-License-Identifier: AGPL-3.0-only

// Package agentapi serves dockwell.agent.v1.AgentService on the control
// plane's agent listener.
//
// The listener asks every client for a certificate and verifies any it is
// given against the install's CA. Join is the one method that works
// without one; every other method needs a verified server certificate,
// and the server it names must still be active.
package agentapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/gen/dockwell/agent/v1/agentv1connect"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/health"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
)

type peerKey struct{}

// Peer is the server a request's verified client certificate names.
type Peer struct {
	ServerID string
	// Serial is the serial of the certificate it connected with.
	Serial string
	// Cert is that certificate.
	Cert *x509.Certificate
}

// PeerFrom returns the verified server behind a request, if any.
func PeerFrom(ctx context.Context) (Peer, bool) {
	p, ok := ctx.Value(peerKey{}).(Peer)
	return p, ok
}

type meshControl interface {
	Connect(context.Context, string, func(*agentv1.MeshDesired) error) func(*agentv1.MeshReport)
	HealthChanged(server string)
	Wake()
}

// DatabaseFailoverReceiver handles automatic database failover lease renewals,
// standby witness reports, and Hello generation adoption (ADR 0137).
type DatabaseFailoverReceiver interface {
	AdoptAgentHello(ctx context.Context, serverID string, states []*agentv1.DatabaseFailoverAgentState)
	HandleLeaseRenew(ctx context.Context, serverID string, renew *agentv1.DatabaseLeaseRenew) *agentv1.DatabaseLeaseReply
	HandleWitnessReport(ctx context.Context, serverID string, report *agentv1.DatabaseWitnessReport)
}

// Handler implements AgentService.
type Handler struct {
	mesh     meshControl
	failover DatabaseFailoverReceiver
	// mover hands the control plane over for a move, and generations says the
	// generation it leads under (ADR 0126). Either may be nil.
	mover       Mover
	generations Generations

	auth          *identity.Authority
	fleet         *fleet.Hub
	beginAdmit    func(context.Context, string) (bool, func(), error)
	admit         func(context.Context, string) error
	agents        *Agents
	artifactPlans *store.DB
	// history keeps each server's samples a minute at a time (ADR 0065); nil keeps none.
	history Sampler
	// services finds a service's ID from its Compose project and name, for the
	// containers a sample carries (#797); nil leaves them unplaced.
	services func(ctx context.Context, project, name string) string
	logger   *slog.Logger
	// silence is how long a stream may say nothing before it is closed, and
	// recheck how often a connected server's revocation is checked.
	silence time.Duration
	recheck time.Duration
}

var _ agentv1connect.AgentServiceHandler = (*Handler)(nil)

// Stream timing.
const (
	// UnreachableAfter is how long an agent may stay silent before its
	// stream is closed. Agents send stats every fleet.StatsInterval while
	// anyone watches, and every fleet.IdleInterval, a third of this, while
	// nobody does, so two samples can be late before it closes.
	UnreachableAfter = 30 * time.Second
	revocationCheck  = 30 * time.Second
)

// Option adjusts a Handler.
type Option func(*Handler)

// WithAdmission lets returning agents finish stale deletions before fleet publication.
func WithAdmission(begin func(context.Context, string) (bool, func(), error), wait func(context.Context, string) error) Option {
	return func(h *Handler) {
		h.beginAdmit, h.admit = begin, wait
	}
}

// WithStreamTiming sets how long a stream may stay silent, and how often a
// connected server's revocation is checked.
func WithStreamTiming(silence, recheck time.Duration) Option {
	return func(h *Handler) { h.silence, h.recheck = silence, recheck }
}

// WithMesh binds WireGuard and discovery updates to authenticated agent streams.
func WithMesh(mesh meshControl) Option {
	return func(h *Handler) { h.mesh = mesh }
}

// WithDatabaseFailover wires automatic database failover lease and witness
// handling onto authenticated agent streams (ADR 0137).
func WithDatabaseFailover(failover DatabaseFailoverReceiver) Option {
	return func(h *Handler) { h.failover = failover }
}

func (h *Handler) failoverReceiver() DatabaseFailoverReceiver {
	if h.failover != nil {
		return h.failover
	}
	return h.agents.databaseFailover()
}

// WithAgents makes each stream's agent reachable through agents, for the
// engine's calls. Without it, streams only report.
func WithAgents(agents *Agents) Option {
	return func(h *Handler) { h.agents = agents }
}

// WithArtifactPlans enables reconciliation of durable archive pins.
func WithArtifactPlans(db *store.DB) Option {
	return func(h *Handler) { h.artifactPlans = db }
}

// Sampler keeps a server's history from its samples.
type Sampler interface {
	Sample(serverID string, stats *dockwellv1.ServerStats)
	// Connected says the server's agent has just connected: its next sample may
	// be a new collector's first, which reports no CPU.
	Connected(serverID string)
}

// WithHistory hands each stats sample to history as well as to the fleet.
func WithHistory(history Sampler) Option {
	return func(h *Handler) { h.history = history }
}

// WithServices has samples' containers placed by their service's ID, found from
// its Compose project and name (#797).
func WithServices(find func(ctx context.Context, project, name string) string) Option {
	return func(h *Handler) { h.services = find }
}

// NewHandler returns the agent listener's root handler.
func NewHandler(auth *identity.Authority, hub *fleet.Hub, logger *slog.Logger, opts ...Option) http.Handler {
	h := &Handler{auth: auth, fleet: hub, logger: logger, silence: UnreachableAfter, recheck: revocationCheck}
	for _, o := range opts {
		o(h)
	}
	if h.agents != nil {
		hub.OnPace(func(pace time.Duration) { h.agents.SetPace(h.paceFor(pace)) })
	}
	mux := http.NewServeMux()
	mux.Handle(agentv1connect.NewAgentServiceHandler(h, serve.HandlerOptions(logger)...))
	return serve.Recover(logger, identify(auth, mux))
}

// paceFor is the pace agents are told: the hub's, but never so slow that a stream
// says nothing for a third of the time it may stay silent, so a slow uplink or a
// sample delayed by TCP's backoff doesn't close it.
func (h *Handler) paceFor(pace time.Duration) time.Duration {
	return min(pace, h.silence/3)
}

// identify puts the server a verified client certificate names into the
// request's context. Revocation is checked by the methods that need it.
func identify(auth *identity.Authority, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 {
			leaf := r.TLS.VerifiedChains[0][0]
			if id, err := auth.CA().ServerID(leaf); err == nil {
				p := Peer{ServerID: id, Serial: pki.SerialString(leaf), Cert: leaf}
				r = r.WithContext(context.WithValue(r.Context(), peerKey{}, p))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Join spends a join ticket for a new server.
func (h *Handler) Join(ctx context.Context, req *connect.Request[agentv1.JoinRequest]) (*connect.Response[agentv1.JoinResponse], error) {
	m := req.Msg
	joined, err := h.auth.Join(ctx, m.GetTokenId(), m.GetSecret(), m.GetCsr(), m.GetHostname(), req.Peer().Addr)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	// Listed straight away, as waiting for its agent, rather than when it first connects.
	h.fleet.Joined(joined.Server)
	return connect.NewResponse(&agentv1.JoinResponse{
		ServerId:      joined.Server.ID,
		ServerName:    joined.Server.Name,
		Certificate:   joined.Cert.Raw,
		CaCertificate: h.auth.CA().Certificate().Raw,
	}), nil
}

// tellPublicAddress tells a server's agent the public address it goes by, as its
// stream opens and whenever that changes, until the stream ends. An agent from
// before this ignores it, and goes on reading only its own interfaces.
func (h *Handler) tellPublicAddress(ctx context.Context, server string, session *Session) {
	changed, stop := h.fleet.WatchPublicAddress(server)
	defer stop()
	for {
		msg := &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_PublicAddress{PublicAddress: h.fleet.PublicAddress(server)}}
		if err := session.write(msg); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

// RenewCertificate signs a fresh certificate for the calling server.
func (h *Handler) RenewCertificate(ctx context.Context, req *connect.Request[agentv1.RenewCertificateRequest]) (*connect.Response[agentv1.RenewCertificateResponse], error) {
	peer, err := requireServer(ctx)
	if err != nil {
		return nil, err
	}
	cert, err := h.auth.Renew(ctx, peer.ServerID, peer.Serial, req.Msg.GetCsr())
	if errors.Is(err, identity.ErrStaleCertificate) && h.takeOnce(ctx, peer) {
		cert, err = h.auth.Renew(ctx, peer.ServerID, peer.Serial, req.Msg.GetCsr())
	}
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	h.logger.InfoContext(ctx, "server renewed its certificate", slog.String("server", peer.ServerID), slog.Time("not_after", cert.NotAfter))
	return connect.NewResponse(&agentv1.RenewCertificateResponse{Certificate: cert.Raw}), nil
}

// Connect keeps a server's stream: a hello, then stats, until the agent
// goes away, goes quiet, or the server is removed.
func (h *Handler) Connect(ctx context.Context, stream *connect.BidiStream[agentv1.ConnectRequest, agentv1.ConnectResponse]) error {
	peer, err := requireServer(ctx)
	if err != nil {
		return err
	}
	srv, err := h.auth.CheckConnection(ctx, peer.ServerID, peer.Serial)
	if errors.Is(err, identity.ErrStaleCertificate) && h.takeOnce(ctx, peer) {
		srv, err = h.auth.CheckConnection(ctx, peer.ServerID, peer.Serial)
	}
	if err != nil {
		return h.refuse(ctx, peer, err)
	}

	// Receive in the background, so silence and revocation can end the
	// stream, before the hello as much as after it.
	msgs := make(chan *agentv1.ConnectRequest)
	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Receive()
			if err != nil {
				recvErr <- err
				return
			}
			select {
			case msgs <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	silence := time.NewTimer(h.silence)
	defer silence.Stop()
	silent := func() error {
		return connect.NewError(connect.CodeDeadlineExceeded,
			fmt.Errorf("the agent sent nothing for %s, so the control plane closed the stream", human.Duration(h.silence)))
	}

	var hello *agentv1.Hello
	select {
	case <-ctx.Done():
		return nil
	case err := <-recvErr:
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	case <-silence.C:
		return silent()
	case first := <-msgs:
		if hello = first.GetHello(); hello == nil {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("a stream must start with a hello"))
		}
	}
	silence.Reset(h.silence)
	if h.generations != nil {
		// An agent that saw a generation above this control plane's, with a MAC
		// only the install's key makes, means a move or a restore replaced it: it
		// stops leading, and says so. One that connects once this control plane
		// moved is told where it went, before anything is written for it, as the
		// store takes no writes by then (ADR 0126).
		moved, err := h.generations.Admit(ctx, peer.ServerID, hello.GetSeenGeneration(), hello.GetFollowsControlMoves())
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, err)
		}
		if moved != nil {
			if err := stream.Send(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Welcome{Welcome: &agentv1.Welcome{
				ServerName: srv.Name, StatsInterval: durationpb.New(h.paceFor(fleet.StatsInterval)), Generation: h.generations.Current(),
			}}}); err != nil {
				return err
			}
			return stream.Send(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_ControlMoved{ControlMoved: moved}})
		}
	}

	var detach func()
	var heldStats *dockwellv1.ServerStats
	var heldNetwork *agentv1.Network
	var session *Session
	var meshReport func(*agentv1.MeshReport)
	var needsCleanup bool
	var releaseAdmission func()
	if h.beginAdmit != nil {
		var err error
		needsCleanup, releaseAdmission, err = h.beginAdmit(ctx, peer.ServerID)
		if err != nil {
			return h.rpcError(ctx, err)
		}
		defer func() {
			if releaseAdmission != nil {
				releaseAdmission()
			}
		}()
	}
	if needsCleanup {
		h.fleet.HoldAdmission(peer.ServerID)
		if h.agents != nil {
			h.agents.forgetHealth(peer.ServerID)
		}
		if h.mesh != nil {
			h.mesh.Wake()
		}
	}
	attach := func() error {
		var err error
		detach, err = h.fleet.AttachHello(ctx, srv, hello)
		if err != nil {
			return err
		}
		h.fleet.SeenConnecting(peer.ServerID, stream.Peer().Addr)
		h.fleet.FinishAdmission(peer.ServerID)
		if h.mesh != nil {
			h.mesh.Wake()
		}
		if h.history != nil {
			h.history.Connected(peer.ServerID)
		}
		return nil
	}
	if !needsCleanup {
		if err := attach(); err != nil {
			return h.rpcError(ctx, err)
		}
	}
	defer func() {
		// An agent moving to a new stream, as each renewed certificate has it do,
		// opens the next within a second, so its server doesn't read as gone in
		// between, unless it isn't back within MoveGrace.
		if detach != nil && session != nil && session.leftMoving() {
			h.fleet.Hold(peer.ServerID, h.agents.moveGracePeriod())
		}
		if detach != nil {
			detach()
		}
	}()
	// An agent from before paces follows none, and its samples say none: it's
	// welcomed at the pace for watching and stays there, as before paces, and its
	// samples are said to be at that pace, so its trends read true (ADR 0040).
	told := h.paceFor(fleet.StatsInterval)
	if hello.GetFollowsPace() {
		told = h.paceFor(h.fleet.Pace())
	}
	welcome := &agentv1.Welcome{ServerName: srv.Name, StatsInterval: durationpb.New(told), DatabaseFailoverEngines: hello.GetDatabaseFailoverEngines()}
	if h.generations != nil {
		welcome.Generation = h.generations.Current()
	}
	if err := stream.Send(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Welcome{Welcome: welcome}}); err != nil {
		return err
	}
	log := h.logger.With(slog.String("server", peer.ServerID), slog.String("name", srv.Name))
	logConnected := func() {
		log.InfoContext(ctx, "server connected", slog.String("agent", hello.GetBuild().GetVersion()),
			slog.String("build", string(buildinfo.EditionOf(hello.GetBuild()))), slog.Any("kinds", hello.GetKinds()),
			slog.Int("unavailable_kinds", len(hello.GetUnavailable())))
	}
	if !needsCleanup {
		logConnected()
	}
	if !hello.GetWritesReferences() {
		log.WarnContext(ctx, "the agent is from before a command could name a value, so nothing on this server that names one is read, planned or applied until you update the agent",
			slog.String("agent", hello.GetBuild().GetVersion()))
	}
	if n := hello.GetDesired().GetDamaged(); n > 0 {
		log.WarnContext(ctx, "the agent found records of what this server should run that don't open, as a power cut or an edit leaves one, and put them aside. "+
			"The control plane sends it what it lacks now, and its own log says why each didn't open", slog.Uint64("records", uint64(n)))
	}
	// The engine reaches the agent's drivers over the stream from now on.
	// Sends after the welcome go through the session, one at a time.
	if h.agents != nil {
		at, _ := netip.ParseAddrPort(stream.Peer().Addr)
		session = h.agents.open(peer.ServerID, srv.Name, hello, stream.Send, sessionPeer{serial: peer.Serial, addr: at.Addr().WithZone("").Unmap()})
		defer session.close()
		h.agents.reportPreviews(session, hello.GetPreviewSleep())
		if recv := h.failoverReceiver(); recv != nil {
			recv.AdoptAgentHello(ctx, peer.ServerID, hello.GetDatabaseFailoverStates())
		}
		go h.tellPublicAddress(ctx, peer.ServerID, session)
		if h.mesh != nil && hello.GetSupportsMesh() {
			meshReport = h.mesh.Connect(ctx, peer.ServerID, func(d *agentv1.MeshDesired) error {
				return session.write(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_MeshDesired{MeshDesired: d}})
			})
		}
	}

	if releaseAdmission != nil {
		releaseAdmission()
		releaseAdmission = nil
	}
	var admission <-chan error
	if needsCleanup {
		admissionCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		result := make(chan error, 1)
		admission = result
		go func() { result <- h.admit(admissionCtx, peer.ServerID) }()
	}

	recheck := time.NewTicker(h.recheck)
	defer recheck.Stop()
	var kicked <-chan struct{}
	if session != nil {
		kicked = session.kicked
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-recvErr:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case err := <-admission:
			admission = nil
			if err != nil {
				return h.rpcError(ctx, err)
			}
			if err := attach(); err != nil {
				return h.rpcError(ctx, err)
			}
			logConnected()
			if heldStats != nil {
				h.fleet.Record(peer.ServerID, heldStats)
				heldStats = nil
			}
			if heldNetwork != nil {
				h.fleet.RecordNetwork(peer.ServerID, heldNetwork)
				heldNetwork = nil
			}
		case msg := <-msgs:
			silence.Reset(h.silence)
			switch {
			case msg.GetDrainStatus() != nil && session != nil && h.agents.drainStatus != nil:
				h.agents.drainStatus(peer.ServerID, msg.GetDrainStatus())
			case msg.GetStats() != nil:
				stats := msg.GetStats()
				if stats.GetTime() != nil {
					h.agents.clocked(peer.ServerID, stats.GetTime().AsTime())
				}
				if !hello.GetFollowsPace() {
					stats.Interval = durationpb.New(told)
				}
				if _, known := dockwellv1.ContainerUsageUnread_name[int32(stats.GetContainersUnread())]; !known {
					stats.ContainersUnread = dockwellv1.ContainerUsageUnread_CONTAINER_USAGE_UNREAD_UNSPECIFIED
				}
				// Record raw per-container, per-disk and per-interface stats before
				// placeContainers folds managed containers into service-level totals.
				if h.history != nil {
					h.history.Sample(peer.ServerID, stats)
				}
				stats.Containers = h.placeContainers(ctx, peer.ServerID, stats.GetContainers())
				if detach == nil {
					heldStats = stats
				} else {
					h.fleet.Record(peer.ServerID, stats)
				}
			case msg.GetMeshReport() != nil && meshReport != nil:
				meshReport(msg.GetMeshReport())
			case msg.GetNetwork() != nil:
				if detach == nil {
					heldNetwork = msg.GetNetwork()
				} else {
					h.fleet.RecordNetwork(peer.ServerID, msg.GetNetwork())
				}
			case msg.GetPreviewSleep() != nil && session != nil:
				h.agents.reportPreviews(session, msg.GetPreviewSleep())
			case msg.GetResult() != nil && session != nil:
				session.deliver(msg.GetResult())
			case msg.GetDockerInventoryChanged() != nil && session != nil:
				session.dockerChanged(msg.GetDockerInventoryChanged())
			case msg.GetProgress() != nil && session != nil:
				session.progressed(msg.GetProgress())
			case msg.GetKinds() != nil && session != nil:
				k := msg.GetKinds()
				grew := session.setKinds(k.GetKinds(), k.GetUnavailable())
				log.InfoContext(ctx, "server's kinds changed", slog.Any("kinds", k.GetKinds()), slog.Int("unavailable_kinds", len(k.GetUnavailable())))
				if grew {
					// What waited for a kind it can run now, such as a
					// rollback waiting for Docker, goes on, as when it
					// connects.
					h.agents.connected(peer.ServerID)
				}
			case msg.GetUnstuck() != nil && session != nil:
				h.agents.connected(peer.ServerID)
			case msg.GetSaveEnded() != nil && h.agents != nil:
				h.agents.reportSaveEnded(peer.ServerID, msg.GetSaveEnded())
			case msg.GetArchiveJobEnded() != nil && h.agents != nil:
				h.agents.reportArchiveJobEnded(peer.ServerID, msg.GetArchiveJobEnded())
			case msg.GetTaskRunsReady() != nil && h.agents != nil:
				h.agents.reportTaskRunsReady(peer.ServerID)
			case msg.GetTerminalEnded() != nil && h.agents != nil:
				h.agents.reportTerminalEnded(peer.ServerID, msg.GetTerminalEnded())
			case msg.GetDomains() != nil && h.agents != nil:
				h.agents.Report(peer.ServerID, msg.GetDomains().GetDomains(), msg.GetDomains().GetIngress())
				h.fleet.RecordIngress(peer.ServerID, msg.GetDomains().GetIngress())
				h.fleet.RecordDomains(peer.ServerID, msg.GetDomains().GetDomains())
			case msg.GetBuild() != nil && h.agents != nil:
				h.agents.reportBuild(peer.ServerID, msg.GetBuild())
			case msg.GetReconciled() != nil && session != nil:
				go h.agents.reconciled(context.WithoutCancel(ctx), peer.ServerID, session, msg.GetReconciled())
			case msg.GetHealth() != nil && h.agents != nil && detach != nil:
				h.agents.ReportHealth(peer.ServerID, msg.GetHealth())
				h.fleet.RecordDocker(peer.ServerID, msg.GetHealth().GetDockerUnreadableSince())
				if meshReport != nil {
					h.mesh.HealthChanged(peer.ServerID)
				}
			case msg.GetDraining() != nil && session != nil:
				session.drain()
			case msg.GetDraining() != nil:
				// No calls go on a stream without a session, so it is
				// drained already. Answer at once, or the agent waits its
				// whole drain limit before it moves to the new stream.
				if err := stream.Send(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Drained{Drained: &agentv1.Drained{}}}); err != nil {
					return err
				}
			case msg.GetDatabaseLeaseRenew() != nil && h.failoverReceiver() != nil && session != nil:
				renew := msg.GetDatabaseLeaseRenew()
				recv := h.failoverReceiver()
				go func() {
					reply := recv.HandleLeaseRenew(ctx, peer.ServerID, renew)
					if reply != nil {
						_ = session.write(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_DatabaseLeaseReply{DatabaseLeaseReply: reply}})
					}
				}()
			case msg.GetDatabaseWitnessReport() != nil && h.failoverReceiver() != nil:
				h.failoverReceiver().HandleWitnessReport(ctx, peer.ServerID, msg.GetDatabaseWitnessReport())
			}
		case <-silence.C:
			log.WarnContext(ctx, "closing a silent stream", slog.String("silent_for", human.Duration(h.silence)))
			return silent()
		case <-kicked:
			kicked = nil
			_, err := h.auth.CheckConnection(ctx, peer.ServerID, peer.Serial)
			if err != nil {
				log.InfoContext(ctx, "closing the stream of a server that was removed", slog.String("reason", err.Error()))
				return h.refuse(ctx, peer, err)
			}
		case <-recheck.C:
			_, err := h.auth.CheckConnection(ctx, peer.ServerID, peer.Serial)
			if errors.Is(err, identity.ErrRevoked) || errors.Is(err, identity.ErrUnknownServer) || errors.Is(err, identity.ErrStaleCertificate) {
				log.InfoContext(ctx, "closing a stream the server may no longer hold", slog.String("reason", err.Error()))
				return h.refuse(ctx, peer, err)
			}
		}
	}
}

// SendLogs receives the log lines of one logs call. It hands each message to
// whoever waits for the call, and reads no more until they take it, so a reader
// that is slow holds up this stream, and flow control the agent that sends it.
// That is how a reader's pace reaches the agent, which alone drops lines, and
// counts them. See docs/adr/0025-logs-per-deploy.md.
func (h *Handler) SendLogs(ctx context.Context, stream *connect.ClientStream[agentv1.SendLogsRequest]) (*connect.Response[agentv1.SendLogsResponse], error) {
	peer, err := requireServer(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := h.auth.CheckConnection(ctx, peer.ServerID, peer.Serial); err != nil {
		return nil, h.refuse(ctx, peer, err)
	}
	if h.agents == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("this control plane reads no logs"))
	}
	var up *upload
	for stream.Receive() {
		msg := stream.Msg()
		if up == nil {
			if up = h.agents.uploadFor(peer.ServerID, msg.GetStream()); up == nil {
				// Whoever read it has gone, or it was never asked for.
				return nil, connect.NewError(connect.CodeNotFound, errors.New("nobody is waiting for these log lines"))
			}
		}
		select {
		case up.messages <- msg:
		case <-up.done:
			return connect.NewResponse(&agentv1.SendLogsResponse{}), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return connect.NewResponse(&agentv1.SendLogsResponse{}), nil
}

// refuse answers a stream the server may not hold. A server that was
// removed leaves the fleet too, so watchers drop it rather than show it as
// unreachable.
func (h *Handler) refuse(ctx context.Context, peer Peer, err error) error {
	if errors.Is(err, identity.ErrRevoked) || errors.Is(err, identity.ErrUnknownServer) {
		h.fleet.Removed(peer.ServerID)
	}
	return h.rpcError(ctx, err)
}

// ReasonKey is the error metadata an agent reads a refusal's reason from, as the
// API's reasons travel, and ReasonServerRemoved the reason for a server removed
// from the fleet. The agent names them too (agent.ReasonRemoved).
const (
	ReasonKey           = "Dockwell-Error"
	ReasonServerRemoved = "server_removed"
)

func requireServer(ctx context.Context) (Peer, error) {
	p, ok := PeerFrom(ctx)
	if !ok {
		return Peer{}, connect.NewError(connect.CodeUnauthenticated,
			errors.New("this method needs the server's certificate. Join the server first with dockwell join"))
	}
	return p, nil
}

// rpcError maps the authority's errors to codes. Anything unexpected is a
// fault on this side: it is logged, and the caller, who may not be
// authenticated, learns nothing about it.
func (h *Handler) rpcError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, identity.ErrRevoked):
		// Said apart from the rest, as the agent then forgets what it kept of what
		// its server ran, values and all (ADR 0054). A server the control plane
		// doesn't know isn't told so: that may be a control plane rebuilt, and the
		// agent's records are what puts its server back.
		cerr := connect.NewError(connect.CodePermissionDenied, err)
		cerr.Meta().Set(ReasonKey, ReasonServerRemoved)
		return cerr
	case errors.Is(err, identity.ErrTicketRejected), errors.Is(err, identity.ErrUnknownServer), errors.Is(err, identity.ErrStaleCertificate):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, identity.ErrBadRequest):
		return connect.NewError(connect.CodeInvalidArgument, err)
	default:
		h.logger.ErrorContext(ctx, "agent request failed", slog.String("error", err.Error()))
		return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't complete the request; try again, and check its logs if it keeps failing"))
	}
}

// TLSConfig is the agent listener's TLS configuration: TLS 1.3, a serving
// certificate from the install's CA for hosts, and client certificates
// verified against the same CA when given. addHost has the certificate name one
// more, from the next connection, as a joining server checks it against the
// address it dials, and a public address may only be known later.
func TLSConfig(auth *identity.Authority, hosts []string) (cfg *tls.Config, addHost func(string)) {
	sc := &servingCert{ca: auth.CA(), hosts: hosts, now: time.Now}
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      auth.CA().Pool(),
		GetCertificate: sc.get,
	}, sc.add
}

// servingCert issues the agent listener's certificate and reissues it when
// it is two thirds through its life, so a long-running control plane never
// serves an expired one.
type servingCert struct {
	ca    *pki.CA
	hosts []string
	now   func() time.Time

	mu   sync.Mutex
	cert *tls.Certificate
}

// add names one more host on the next certificate, and has it issued now.
func (s *servingCert) add(host string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.hosts, host) {
		s.hosts = append(slices.Clone(s.hosts), host)
		s.cert = nil
	}
}

func (s *servingCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cert == nil || !s.now().Before(pki.RenewAt(s.cert.Leaf)) {
		cert, err := s.ca.IssueServing(s.hosts, s.now())
		if err != nil {
			return nil, err
		}
		s.cert = &cert
	}
	return s.cert, nil
}

// placeContainers folds what a sample says each container uses into one figure
// for each service, by its ID, with how many containers it has, as the panel only
// ever reads an app's whole (#797; #848's review, M4): what's kept and sent is a
// service's, never a container's, and costs as many entries as there are apps.
// An agent is trusted with its own server and nothing more, so what it says is
// held to what its monitor would send: as many containers as it watches, by IDs
// Docker gives, with figures that are numbers, each placed by the control plane
// from the server's health, never by what the agent names. A container it can't
// place goes.
func (h *Handler) placeContainers(ctx context.Context, server string, list []*dockwellv1.ContainerUsage) []*dockwellv1.ContainerUsage {
	if len(list) == 0 || h.agents == nil || h.services == nil {
		return nil
	}
	report, _ := h.agents.Health(server)
	of := make(map[string]*dockwellv1.InstanceHealth, len(report.Instances))
	for _, i := range report.Instances {
		of[i.GetContainerId()] = i
	}
	var out []*dockwellv1.ContainerUsage
	byService := map[string]*dockwellv1.ContainerUsage{}
	limited := map[string]bool{}
	for n, c := range list {
		if n == health.MaxInstances {
			break
		}
		i, ok := of[c.GetContainerId()]
		if !ok || !containerID(c.GetContainerId()) {
			continue
		}
		id := h.services(ctx, i.GetProject(), i.GetService())
		if id == "" {
			continue
		}
		cpu := c.GetCpuPercent()
		if math.IsNaN(cpu) || math.IsInf(cpu, 0) || cpu < 0 {
			cpu = 0
		}
		u, seen := byService[id]
		if !seen {
			u = &dockwellv1.ContainerUsage{ServiceId: id}
			byService[id] = u
			limited[id] = true
			out = append(out, u)
		}
		u.Replicas++
		u.CpuPercent += cpu
		u.MemoryBytes += c.GetMemoryBytes()
		// A limit for the whole is one where every container has its own (L4).
		if c.GetMemoryLimitBytes() == 0 {
			limited[id] = false
		}
		u.MemoryLimitBytes += c.GetMemoryLimitBytes()
	}
	for _, u := range out {
		if !limited[u.GetServiceId()] {
			u.MemoryLimitBytes = 0
		}
	}
	return out
}

// containerID reports an ID Docker gives a container: 64 lowercase hex digits.
func containerID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
