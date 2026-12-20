// SPDX-License-Identifier: AGPL-3.0-only

// Package identity is the control plane's authority over who is who: the
// install's ID, its certificate authority, the join tickets that let new
// servers in, and the certificates that identify them afterwards.
//
// The CA's private key never leaves the control plane and is stored sealed
// (internal/seal). Join tokens are single-use and short-lived, only their
// secret's hash is stored, and creating or spending one is audited.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	serverlabels "github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/ticket"
)

// Ticket lifetimes.
const (
	DefaultTicketTTL = time.Hour
	MaxTicketTTL     = 24 * time.Hour
)

const (
	settingInstallID = "install.id"
	settingCACert    = "ca.cert"
	settingCAKey     = "ca.key"
	settingAgentURL  = "agent.url"
	// settingPublicAgentURLs are where agents may reach the control plane from
	// elsewhere, as the running control plane last worked out, in the order a ticket
	// tries them.
	settingPublicAgentURLs = "agent.public_urls"
	// settingAgentHosts are every host a ticket has named, which the agent listener's
	// certificate keeps naming, as a server that joined through one goes on using it.
	settingAgentHosts = "agent.hosts"
	purposeCAKey      = "ca-key"
)

// Errors for callers to map to API codes.
var (
	// ErrTicketRejected covers a wrong, spent or expired join token. One
	// error for all three gives a guesser nothing to learn.
	ErrTicketRejected = errors.New("this join ticket is invalid, already used or expired. Create a new one on the control server with dockwell token create")
	ErrRevoked        = errors.New("this server was removed from Dockwell. Join it again with a new ticket")
	ErrUnknownServer  = errors.New("this server isn't known to the control plane. Join it with a ticket")
	// ErrStaleCertificate means a renewal presented a certificate that was
	// already replaced: either a lost retry gone wrong, or another machine
	// holding a copy of the server's key.
	ErrStaleCertificate = errors.New("this server's certificate was already replaced by a newer one. " +
		"If this server didn't renew it, another machine has its key: remove the server and join it again")
	// ErrBadRequest wraps requests that are malformed, such as an invalid CSR.
	ErrBadRequest = errors.New("invalid request")
	// ErrNoInstall means the database has no install yet.
	ErrNoInstall = errors.New("this data directory has no Dockwell install yet. Start the control plane with dockwell run first")
)

// Authority issues and checks identities for one install.
type Authority struct {
	db        *store.DB
	ca        *pki.CA
	installID string
	logger    *slog.Logger
	now       func() time.Time
	// take is the window in which a certificate signed after the store went
	// back is taken once for its server, or nil (take.go).
	take atomic.Pointer[takeWindow]
}

// Bootstrap loads the install's identity, creating the install ID and CA on
// the first start.
func Bootstrap(ctx context.Context, db *store.DB, key *seal.Key, logger *slog.Logger) (*Authority, error) {
	return load(ctx, db, key, logger, true, false)
}

// Open loads an existing install's identity and never creates one, for
// commands that run beside the control plane.
func Open(ctx context.Context, db *store.DB, key *seal.Key, logger *slog.Logger) (*Authority, error) {
	return load(ctx, db, key, logger, false, false)
}

// OpenFrozen reads the identity of a receiver that already committed an undo.
func OpenFrozen(ctx context.Context, db *store.DB, key *seal.Key, logger *slog.Logger) (*Authority, error) {
	return load(ctx, db, key, logger, false, true)
}

func load(ctx context.Context, db *store.DB, key *seal.Key, logger *slog.Logger, create, frozen bool) (*Authority, error) {
	a := &Authority{db: db, logger: logger, now: time.Now}
	read := db.Update
	if frozen {
		read = db.View
	}
	err := read(ctx, func(tx *store.Tx) error {
		installID, err := tx.GetSetting(ctx, settingInstallID)
		if errors.Is(err, store.ErrNotFound) {
			if !create {
				return ErrNoInstall
			}
			return a.create(ctx, tx, key)
		}
		if err != nil {
			return err
		}
		certPEM, err := tx.GetSetting(ctx, settingCACert)
		if err != nil {
			return fmt.Errorf("the install has an ID but no CA certificate: %w", err)
		}
		sealed, err := tx.GetSetting(ctx, settingCAKey)
		if err != nil {
			return fmt.Errorf("the install has an ID but no CA key: %w", err)
		}
		keyDER, err := key.Open(purposeCAKey, sealed)
		if err != nil {
			return fmt.Errorf("can't unseal the CA key: %w. The key file doesn't match this database; restore the matching key or database", err)
		}
		ca, err := pki.LoadCA(certPEM, keyDER)
		if err != nil {
			return err
		}
		a.installID, a.ca = string(installID), ca
		if frozen {
			return nil
		}
		w, err := readTakeWindow(ctx, tx)
		if err != nil {
			return err
		}
		if w != nil && (w.ID == "" || !a.now().Before(w.Until)) {
			// The window ended while the control plane was stopped.
			return dropTakeWindow(ctx, tx)
		}
		a.take.Store(w)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (a *Authority) create(ctx context.Context, tx *store.Tx, key *seal.Key) error {
	installID := id.New("ins")
	ca, err := pki.NewCA(installID, a.now())
	if err != nil {
		return err
	}
	keyDER, err := ca.KeyDER()
	if err != nil {
		return err
	}
	for k, v := range map[string][]byte{
		settingInstallID: []byte(installID),
		settingCACert:    ca.CertPEM(),
		settingCAKey:     key.Seal(purposeCAKey, keyDER),
	} {
		if err := tx.PutSetting(ctx, k, v); err != nil {
			return err
		}
	}
	if err := a.audit(ctx, tx, "system", store.SurfaceAutomatic, "install.create", installID, "", "CA "+ca.Pin()); err != nil {
		return err
	}
	a.installID, a.ca = installID, ca
	a.logger.Info("created a new Dockwell install", slog.String("install", installID), slog.String("ca_pin", ca.Pin()))
	return nil
}

// SetAgentURL records where agents reach the control plane, so tickets made
// later (by dockwell token create, say) point there.
func (a *Authority) SetAgentURL(ctx context.Context, u string) error {
	return a.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, settingAgentURL, []byte(u)) })
}

// AgentURL returns where agents reach the control plane, as last recorded
// by the running control plane.
func (a *Authority) AgentURL(ctx context.Context) (string, error) {
	var u []byte
	err := a.db.View(ctx, func(tx *store.Tx) error {
		var err error
		u, err = tx.GetSetting(ctx, settingAgentURL)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return "", errors.New("the control plane hasn't recorded its address yet. Start it with dockwell run, or pass --control-url")
	}
	return string(u), err
}

// JoinURL is an address a join ticket can name, and what's known of it.
type JoinURL struct {
	URL string `json:"url"`
	// WayIn says the internet is known to come in there. Without it, it's how the
	// control server goes out, or an address only its own network reaches.
	WayIn bool `json:"way_in,omitempty"`
}

// SetPublicAgentURLs records where agents on other networks may reach the control
// plane, in the order a ticket tries them, or that nothing does with none. Every host
// among them is kept for the agent listener's certificate, whatever comes later.
func (a *Authority) SetPublicAgentURLs(ctx context.Context, urls []JoinURL) error {
	return a.db.Update(ctx, func(tx *store.Tx) error {
		raw, err := json.Marshal(append([]JoinURL{}, urls...))
		if err != nil {
			return err
		}
		if err := tx.PutSetting(ctx, settingPublicAgentURLs, raw); err != nil {
			return err
		}
		hosts, err := agentHosts(ctx, tx)
		if err != nil {
			return err
		}
		grew := false
		for _, u := range urls {
			if p, err := url.Parse(u.URL); err == nil && p.Hostname() != "" && !slices.Contains(hosts, p.Hostname()) {
				hosts, grew = append(hosts, p.Hostname()), true
			}
		}
		if !grew {
			return nil
		}
		raw, err = json.Marshal(hosts)
		if err != nil {
			return err
		}
		return tx.PutSetting(ctx, settingAgentHosts, raw)
	})
}

// PublicAgentURLs returns where agents on other networks may reach the control plane,
// or none when that isn't known.
func (a *Authority) PublicAgentURLs(ctx context.Context) ([]JoinURL, error) {
	var urls []JoinURL
	err := a.db.View(ctx, func(tx *store.Tx) error {
		raw, err := tx.GetSetting(ctx, settingPublicAgentURLs)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &urls); err != nil {
			return fmt.Errorf("can't read where other networks reach the control plane: %w. Restart dockwell run, which works it out again", err)
		}
		return nil
	})
	return urls, err
}

// AgentHosts returns every host a ticket has named.
func (a *Authority) AgentHosts(ctx context.Context) ([]string, error) {
	var hosts []string
	err := a.db.View(ctx, func(tx *store.Tx) (err error) {
		hosts, err = agentHosts(ctx, tx)
		return err
	})
	return hosts, err
}

func agentHosts(ctx context.Context, tx *store.Tx) ([]string, error) {
	raw, err := tx.GetSetting(ctx, settingAgentHosts)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var hosts []string
	if err := json.Unmarshal(raw, &hosts); err != nil {
		return nil, fmt.Errorf("can't read the hosts join tickets have named: %w. Remove the setting %s, and restart dockwell run", err, settingAgentHosts)
	}
	return hosts, nil
}

// JoinURLs returns the addresses a ticket names, in the order it tries them: the public
// ones when they're known, then the one a server on the same network reaches.
func (a *Authority) JoinURLs(ctx context.Context) ([]JoinURL, error) {
	local, err := a.AgentURL(ctx)
	if err != nil {
		return nil, err
	}
	urls, err := a.PublicAgentURLs(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(urls, func(u JoinURL) bool { return u.URL == local }) {
		urls = append(urls, JoinURL{URL: local, WayIn: reachedFromAnywhere(local)})
	}
	return urls, nil
}

// reachedFromAnywhere reports an agent URL whose host is a name, as a person gave it,
// or a public address, as on a VPS: not one only its own network reaches.
func reachedFromAnywhere(agentURL string) bool {
	u, err := url.Parse(agentURL)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return err != nil || resource.IsPublicAddress(ip)
}

// InstallID identifies this install.
func (a *Authority) InstallID() string { return a.installID }

// CA is the install's certificate authority.
func (a *Authority) CA() *pki.CA { return a.ca }

// Ticket is a join ticket ready to hand to the operator.
type Ticket struct {
	Value     string
	TokenID   string
	ExpiresAt time.Time
}

// CreateTicket makes a single-use join ticket for the control plane at
// controlURL, and otherURLs for a joining server to try after it, valid for ttl.
func (a *Authority) CreateTicket(ctx context.Context, controlURL, actor string, ttl time.Duration, otherURLs ...string) (Ticket, error) {
	return a.CreateLabeledTicket(ctx, controlURL, actor, ttl, nil, otherURLs...)
}

// CreateLabeledTicket is CreateTicket for a server that gets labels as it joins
// (ADR 0091). The labels stay with the join token, on the control plane: the
// ticket doesn't carry them.
func (a *Authority) CreateLabeledTicket(ctx context.Context, controlURL, actor string, ttl time.Duration, labels map[string]string, otherURLs ...string) (Ticket, error) {
	if err := resource.CheckLabels(labels); err != nil {
		return Ticket{}, err
	}
	if ttl < time.Second || ttl > MaxTicketTTL {
		return Ticket{}, fmt.Errorf("a join ticket can last from 1 s to %s, not %s", human.Duration(MaxTicketTTL), human.Duration(ttl))
	}
	secret := make([]byte, ticket.SecretSize)
	_, _ = rand.Read(secret)
	sum := sha256.Sum256(secret)
	now := a.now()
	tok := store.JoinToken{
		ID:         id.New(id.JoinToken),
		SecretHash: sum[:],
		CreatedAt:  now,
		CreatedBy:  actor,
		ExpiresAt:  now.Add(ttl),
		Labels:     labels,
	}
	value := ticket.Encode(&agentv1.JoinTicket{
		ControlUrl: controlURL,
		CaPin:      a.ca.Pin(),
		TokenId:    tok.ID,
		Secret:     secret,
		OtherUrls:  otherURLs,
	})
	if _, err := ticket.Decode(value); err != nil {
		return Ticket{}, fmt.Errorf("can't make a ticket for %q: %w", controlURL, err)
	}
	err := a.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateJoinToken(ctx, tok); err != nil {
			return err
		}
		detail := "expires " + tok.ExpiresAt.UTC().Format(time.RFC3339)
		if len(labels) > 0 {
			detail += ", labels " + strings.Join(serverlabels.Strings(labels), " ")
		}
		return a.audit(ctx, tx, actor, store.SurfaceOf(actor), "join_token.create", tok.ID, "", detail)
	})
	if err != nil {
		return Ticket{}, err
	}
	return Ticket{Value: value, TokenID: tok.ID, ExpiresAt: tok.ExpiresAt}, nil
}

// Now is the time by the clock Join, RevokeTicket and WaitingTickets decide by, for
// anything else that says whether a ticket still waits.
func (a *Authority) Now() time.Time { return a.now() }

// WaitingTickets returns the join tokens still waiting, newest first, by the same
// clock Join and RevokeTicket decide by, so the three agree on what waits.
func (a *Authority) WaitingTickets(ctx context.Context) ([]store.JoinToken, error) {
	var toks []store.JoinToken
	err := a.db.View(ctx, func(tx *store.Tx) (err error) {
		toks, err = tx.ListWaitingJoinTokens(ctx, a.now())
		return err
	})
	return toks, err
}

// RevokeTicket stops a waiting join token working at once, and records who did,
// for the activity log. One that expired already is left as it is, and isn't
// recorded again; one a server joined with is store.ErrConflict.
func (a *Authority) RevokeTicket(ctx context.Context, actor, tokenID string) (store.JoinToken, error) {
	var tok store.JoinToken
	err := a.db.Update(ctx, func(tx *store.Tx) error {
		before, err := tx.GetJoinToken(ctx, tokenID)
		if err != nil {
			return err
		}
		now := a.now()
		if err := tx.ExpireJoinToken(ctx, tokenID, now); err != nil {
			return err
		}
		if tok, err = tx.GetJoinToken(ctx, tokenID); err != nil {
			return err
		}
		if !before.ExpiresAt.After(now) {
			return nil
		}
		return a.audit(ctx, tx, actor, store.SurfaceOf(actor), "join_token.revoke", tok.ID, "", "")
	})
	return tok, err
}

// Joined is a server that has just joined.
type Joined struct {
	Server store.Server
	Cert   *x509.Certificate
}

// Join spends a join token and gives the server a name and a certificate
// for the key in csr. peer names where the request came from, for the audit log.
func (a *Authority) Join(ctx context.Context, tokenID string, secret, csr []byte, hostname, peer string) (Joined, error) {
	var joined Joined
	err := a.join(ctx, tokenID, secret, csr, hostname, peer, &joined)
	if err != nil {
		return Joined{}, err
	}
	a.logger.Info("server joined", slog.String("server", joined.Server.ID), slog.String("name", joined.Server.Name))
	return joined, nil
}

var errCloudAddressPending = errors.New("the cloud server address is still pending")

func (a *Authority) join(ctx context.Context, tokenID string, secret, csr []byte, hostname, peer string, joined *Joined) error {
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	noted := false
	for {
		err := a.db.Update(ctx, func(tx *store.Tx) error {
			tok, err := tx.GetJoinToken(ctx, tokenID)
			if errors.Is(err, store.ErrNotFound) {
				return ErrTicketRejected
			}
			if err != nil {
				return err
			}
			sum := sha256.Sum256(secret)
			now := a.now()
			if subtle.ConstantTimeCompare(sum[:], tok.SecretHash) != 1 || tok.UsedAt != nil || !now.Before(tok.ExpiresAt) {
				return ErrTicketRejected
			}
			if err := checkCloudPeer(ctx, tx, tok.ID, peer); err != nil {
				return err
			}
			*joined, err = a.enroll(ctx, tx, csr, hostname, now)
			if err != nil {
				return err
			}
			if err := tx.MarkJoinTokenUsed(ctx, tok.ID, joined.Server.ID, now); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return ErrTicketRejected
				}
				return err
			}
			return a.audit(ctx, tx, "server:"+joined.Server.ID, store.SurfaceCLI, "server.join", joined.Server.ID, joined.Server.ID,
				fmt.Sprintf("%s joined with %s from %s", joined.Server.Name, tok.ID, peer))
		})
		if !errors.Is(err, errCloudAddressPending) {
			return err
		}
		if !noted {
			noted = true
			a.noteCloudJoinAttempt(ctx, tokenID, peer)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return ErrTicketRejected
		case <-ticker.C:
		}
	}
}

// CloudJoinAttempt is the audit action for a join refused because its cloud
// server's addresses were never recorded, as for a create whose answer was lost.
// It's shown to an admin, never acted on (ADR 0146).
const CloudJoinAttempt = "cloud_server.join_attempt"

// noteCloudJoinAttempt records, once for each ticket and address, an address
// that tried to join with a cloud ticket whose server has no address.
func (a *Authority) noteCloudJoinAttempt(ctx context.Context, tokenID, peer string) {
	source, _ := netip.ParseAddr(peer)
	if addr, err := netip.ParseAddrPort(peer); err == nil {
		source = addr.Addr()
	}
	if !source.IsValid() {
		return
	}
	source = source.Unmap()
	sum := sha256.Sum256([]byte(tokenID + "/" + source.String()))
	ctx = context.WithoutCancel(ctx)
	err := a.db.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.RecordEventOnce(ctx, store.Event{
			ID: fmt.Sprintf("%s_join%x", id.Event, sum[:10]), At: a.now(), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: CloudJoinAttempt, Subject: tokenID, Detail: source.String(),
		})
		return err
	})
	if err != nil {
		a.logger.Warn("couldn't record a cloud join attempt", slog.String("ticket", tokenID), slog.Any("error", err))
	}
}

func checkCloudPeer(ctx context.Context, tx *store.Tx, tokenID, peer string) error {
	v4, v6, err := tx.CloudJoinAddresses(ctx, tokenID)
	if errors.Is(err, store.ErrNotFound) {
		return nil // An ordinary join ticket has no provider receipt.
	}
	if err != nil {
		return err
	}
	if v4 == "" && v6 == "" {
		return errCloudAddressPending
	}
	source, _ := netip.ParseAddr(peer)
	if addr, err := netip.ParseAddrPort(peer); err == nil {
		source = addr.Addr()
	}
	source = source.Unmap()
	ipv4, _ := netip.ParseAddr(v4)
	ipv6, _ := netip.ParsePrefix(v6)
	if source.IsValid() && (source == ipv4 || ipv6.Contains(source)) {
		return nil
	}
	return ErrTicketRejected
}

// EnrollLocal gives the control server's own agent its identity, without a
// ticket: it shares the machine, and the data directory, with the CA.
func (a *Authority) EnrollLocal(ctx context.Context, csr []byte, hostname string) (Joined, error) {
	var joined Joined
	err := a.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		joined, err = a.enroll(ctx, tx, csr, hostname, a.now())
		if err != nil {
			return err
		}
		return a.audit(ctx, tx, "system", store.SurfaceAutomatic, "server.join", joined.Server.ID, joined.Server.ID,
			joined.Server.Name+" is the control server")
	})
	return joined, err
}

func (a *Authority) enroll(ctx context.Context, tx *store.Tx, csr []byte, hostname string, now time.Time) (Joined, error) {
	serverID := id.New(id.Server)
	cert, err := a.ca.SignServer(csr, serverID, now)
	if err != nil {
		return Joined{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	base := ServerName(hostname)
	for n := 1; n <= 100; n++ {
		name := base
		if n > 1 {
			name = base + "-" + strconv.Itoa(n)
		}
		s := store.Server{
			ID:           serverID,
			Name:         name,
			CreatedAt:    now,
			CertSerial:   pki.SerialString(cert),
			CertNotAfter: cert.NotAfter,
			CertKeyHash:  pki.KeyHash(cert),
			LastSeenAt:   &now,
		}
		err := tx.CreateServer(ctx, s)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return Joined{}, err
		}
		return Joined{Server: s, Cert: cert}, nil
	}
	return Joined{}, fmt.Errorf("100 servers are already named like %s; join with a different hostname", base)
}

// Renew signs a fresh certificate for a known, active server that proved
// itself with presentedSerial, the serial of the certificate it connected
// with. Each renewal must bring a new key, and only the current certificate
// may renew. One exception lets an agent whose renewal answer was lost
// retry: its previous certificate, with the key it already sent.
func (a *Authority) Renew(ctx context.Context, serverID, presentedSerial string, csr []byte) (*x509.Certificate, error) {
	var cert *x509.Certificate
	err := a.db.Update(ctx, func(tx *store.Tx) error {
		s, err := a.checkServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		cert, err = a.ca.SignServer(csr, serverID, a.now())
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBadRequest, err)
		}
		keyHash := pki.KeyHash(cert)
		var prev string
		switch {
		case presentedSerial != "" && presentedSerial == s.CertSerial:
			if subtle.ConstantTimeCompare(keyHash, s.CertKeyHash) == 1 {
				return fmt.Errorf("%w: a renewal must use a new key", ErrBadRequest)
			}
			prev = s.CertSerial
		case presentedSerial != "" && presentedSerial == s.PrevCertSerial && subtle.ConstantTimeCompare(keyHash, s.CertKeyHash) == 1:
			prev = s.PrevCertSerial // a retry of a renewal whose answer was lost
		default:
			return ErrStaleCertificate
		}
		if err := tx.UpdateServerCert(ctx, serverID, store.CertUpdate{
			Serial: pki.SerialString(cert), KeyHash: keyHash, NotAfter: cert.NotAfter, PrevSerial: prev,
		}); err != nil {
			return err
		}
		if w := a.take.Load(); w != nil && w.ID != "" && a.now().Before(w.Until) {
			if err := tx.PutSetting(ctx, settingTookPrefix+serverID, []byte(w.ID)); err != nil {
				return err
			}
		}
		return a.audit(ctx, tx, "server:"+serverID, store.SurfaceAutomatic, "server.renew", serverID, serverID, "certificate "+pki.SerialString(cert))
	})
	if errors.Is(err, ErrStaleCertificate) {
		// Outside the failed transaction, so the warning survives.
		_ = a.db.Update(ctx, func(tx *store.Tx) error {
			return a.audit(ctx, tx, "server:"+serverID, store.SurfaceAutomatic, "server.renew_rejected", serverID, serverID, "presented replaced certificate "+presentedSerial)
		})
		a.logger.Warn("refused to renew a replaced certificate; another machine may hold this server's key",
			slog.String("server", serverID), slog.String("serial", presentedSerial))
	}
	if err != nil {
		return nil, err
	}
	return cert, nil
}

// CheckServer returns a server if it may connect: it exists and isn't revoked.
func (a *Authority) CheckServer(ctx context.Context, serverID string) (store.Server, error) {
	var s store.Server
	err := a.db.View(ctx, func(tx *store.Tx) error {
		var err error
		s, err = a.checkServer(ctx, tx, serverID)
		return err
	})
	return s, err
}

// CheckConnection is CheckServer for a connection made with the
// certificate whose serial is given. Only the current certificate passes,
// or the one it replaced, which an agent still holds when a renewal's
// answer got lost. Anything older is ErrStaleCertificate: another machine
// may hold a copy of this server's old key.
func (a *Authority) CheckConnection(ctx context.Context, serverID, serial string) (store.Server, error) {
	s, err := a.CheckServer(ctx, serverID)
	if err != nil {
		return store.Server{}, err
	}
	if serial == "" || (serial != s.CertSerial && serial != s.PrevCertSerial) {
		return store.Server{}, ErrStaleCertificate
	}
	return s, nil
}

func (a *Authority) checkServer(ctx context.Context, tx *store.Tx, serverID string) (store.Server, error) {
	s, err := tx.GetServer(ctx, serverID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Server{}, ErrUnknownServer
	}
	if err != nil {
		return store.Server{}, err
	}
	if s.RevokedAt != nil {
		return store.Server{}, ErrRevoked
	}
	return s, nil
}

// Revoke removes a server's right to connect.
func (a *Authority) Revoke(ctx context.Context, serverID, actor string) error {
	return a.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.RevokeServer(ctx, serverID, a.now()); err != nil {
			return err
		}
		if err := tx.DeleteSetting(ctx, store.SettingPublicAddress(serverID)); err != nil {
			return err
		}
		if err := tx.DeleteSetting(ctx, store.SettingDomainProofs(serverID)); err != nil {
			return err
		}
		return a.audit(ctx, tx, actor, store.SurfaceOf(actor), "server.revoke", serverID, serverID, "")
	})
}

// audit records an event in the audit log, from surface, that acted on
// target: the server, for a server's own events. A server joins with
// dockwell join, from the CLI, and renews its certificate on its own.
func (a *Authority) audit(ctx context.Context, tx *store.Tx, actor, surface, action, subject, target, detail string) error {
	return tx.RecordEvent(ctx, store.Event{
		ID: id.New(id.Event), At: a.now(), Actor: actor, Action: action, Subject: subject, Detail: detail, Surface: surface, Target: target,
	})
}

// ServerName turns a hostname into a server name: lowercase letters, digits
// and hyphens, at most 63 characters, the first DNS label only.
func ServerName(hostname string) string {
	label, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(hostname)), ".")
	var b strings.Builder
	for _, r := range label {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}
	if len(name) > 56 { // room for a "-NN" suffix within 63
		name = strings.TrimRight(name[:56], "-")
	}
	if name == "" {
		return "server"
	}
	return name
}

// LongestServerName is the most characters a server's name has: a DNS label's.
const LongestServerName = 63

// ErrBadServerName is a name a server can't have; its message says why.
var ErrBadServerName = errors.New("not a server name")

// CheckServerName says whether name, made lowercase and trimmed, is one a server
// may have: what ServerName makes of a hostname, so a server renamed reads as one
// that joined does. It returns the name as it's kept.
func CheckServerName(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	switch {
	case name == "":
		return "", fmt.Errorf("%w: name the server, such as web-2", ErrBadServerName)
	case len(name) > LongestServerName:
		return "", fmt.Errorf("%w: %s is %d characters, and a server's name has at most %d. Shorten it", ErrBadServerName, name, len(name), LongestServerName)
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return "", fmt.Errorf("%w: %s has %q, and a server's name has only letters, digits and hyphens. Leave it out", ErrBadServerName, name, r)
		}
	}
	switch {
	case name[0] == '-' || name[len(name)-1] == '-':
		return "", fmt.Errorf("%w: %s starts or ends with a hyphen. Start and end it with a letter or a digit", ErrBadServerName, name)
	case strings.Contains(name, "--"):
		return "", fmt.Errorf("%w: %s has two hyphens in a row. Use one", ErrBadServerName, name)
	}
	return name, nil
}
