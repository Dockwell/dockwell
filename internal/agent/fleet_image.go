// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/artifact"
	"github.com/dockwell/dockwell/internal/agent/pageout"
	"github.com/dockwell/dockwell/internal/build"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/registry"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/resource/service"
)

const (
	imageRepository          = "/v2/dockwell/build"
	maxFleetImageConnections = 12
	maxFleetManifest         = 1 << 20
)

var (
	errFleetImage           = errors.New("the built image could not be verified. Check Docker and deploy again")
	errFleetTag             = errors.New("the app's build tag already points to a different image, so Docker kept it. Deploy a new revision to get a new build tag")
	errFleetPublicationGone = errors.New("the builder is no longer serving this image, so the transfer could not finish. Review and apply the change again to publish it")
	errFleetPath            = errors.New("the approved mesh peer is unreachable, so the image could not be transferred. Check the mesh on both servers and deploy again")
)

type fleetPublications struct {
	sync.Mutex
	id     string
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *fleetPublications) close(ctx context.Context, id string) error {
	p.Lock()
	if id != p.id || p.cancel == nil {
		p.Unlock()
		return nil
	}
	p.cancel()
	done := p.done
	p.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *calls) buildAddresses(peer string) (local, remote netip.Addr, fake, ok bool) {
	m, ok := c.cfg.Mesh.(interface {
		BuildAddresses(string) (netip.Addr, netip.Addr, bool, bool)
	})
	if !ok {
		return local, remote, false, false
	}
	return m.BuildAddresses(peer)
}

func (c *calls) openFleetImagePaths(ctx context.Context, peers []string, pull, fake bool) (func(), error) {
	if fake {
		return func() {}, nil
	}
	m, ok := c.cfg.Mesh.(interface {
		OpenBuildPaths(context.Context, []string, bool) (func() error, error)
	})
	if !ok {
		return nil, errFleetPath
	}
	closePath, err := m.OpenBuildPaths(ctx, peers, pull)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errFleetPath, err)
	}
	return func() {
		if err := closePath(); err != nil {
			c.logger.Warn("the mesh will retry closing the fleet image firewall rules", "error", err)
		}
	}, nil
}

func builtFor(ref resource.Ref, image string) bool {
	r, err := registry.Parse(image)
	return ref.Kind == service.Kind && ref.Scope != "" && ref.Name != "" && err == nil &&
		r.Registry == "dockwell.invalid" && strings.HasPrefix(r.Repository, "svc_") && r.Tag != "" && r.Digest == ""
}

func (c *calls) prepareFleetImage(ctx context.Context, ref resource.Ref, raw any, f *agentv1.FleetImagePrepare) (*agentv1.FleetImageResult, error) {
	svc, ok := raw.(*spec.Service)
	tag := svc.GetApp().GetImage()
	b, canBuild := c.cfg.Builds.(service.Builder)
	if !ok || c.cfg.Docker == nil || c.cfg.artifacts == nil || !builtFor(ref, tag) || len(f.GetPeers()) > mesh.MaxServers ||
		(f.GetRegistryReference() != "" && len(f.GetPeers()) != 0) || f.GetBuild() && (!canBuild || svc.GetBuild() == nil) {
		return nil, errFleetImage
	}
	if f.GetBuild() {
		if err := service.RunBuild(ctx, b, ref, svc); err != nil {
			return nil, err
		}
	}
	image, err := c.cfg.Docker.InspectImage(ctx, tag)
	if err != nil || !docker.IsImageID(image.ID) {
		return nil, errFleetImage
	}
	if expected := f.GetExpectedImageId(); expected != "" && image.ID != expected {
		return nil, errors.New("the builder's stored image differs from the reviewed image, so nothing was published. Review the rollback again")
	}
	if f.GetRequireStateless() && image.Config != nil && len(image.Config.Volumes) != 0 {
		return nil, errors.New("the built image declares a data volume, so the app cannot run on several servers. Remove the image volume or use one replica")
	}
	if f.GetRegistryReference() == "" && len(f.GetPeers()) == 0 {
		return &agentv1.FleetImageResult{Digest: image.ID}, nil
	}
	owner := "fleet:" + resource.DeployOf(ctx).Change
	resource.Progress(ctx, "Preparing verified image layers")
	info, d, err := c.prepareImagePush(ctx, owner, &v1.DockerImageExport{SourceKey: &v1.DockerImageSourceKey{ServerId: c.server, ImageId: image.ID}})
	if err != nil {
		return nil, err
	}
	if f.GetRegistryReference() != "" {
		defer func() { _, _ = c.cfg.artifacts.Abort(info.GetArtifactId(), owner) }()
		if err := c.publishFleetRegistry(ctx, ref, f, owner, info); err != nil {
			return nil, err
		}
		return &agentv1.FleetImageResult{Digest: d.GetManifestDigest()}, nil
	}
	return c.serveFleetImage(ctx, owner, info, d.GetManifestDigest(), f.GetPublication(), f.GetPeers())
}

func (c *calls) publishFleetRegistry(ctx context.Context, ref resource.Ref, f *agentv1.FleetImagePrepare, owner string, info *v1.DockerArtifactInfo) error {
	login, err := c.openLogin(ref, f.GetRegistryAuth())
	if err != nil {
		return err
	}
	target, err := registry.Parse(f.GetRegistryReference())
	if err != nil {
		return errFleetImage
	}
	client, _ := c.cfg.images.ready(ctx)
	if err := client.RequirePrivateBuildRepository(ctx, target); err != nil {
		return err
	}
	pub, err := client.PublisherFor(target, login, true)
	if err != nil {
		return pushFailure(err)
	}
	release, err := c.cfg.artifacts.TakePush(ctx, func() { resource.Progress(ctx, "Waiting for an image transfer slot") })
	if err != nil {
		return err
	}
	defer release()
	return c.cfg.artifacts.WithFleetPush(ctx, info.GetArtifactId(), owner, info.GetSha256(), func(d *artifact.Distribution) error {
		got, err := pub.ManifestDigest(ctx, target.Reference())
		switch {
		case err != nil:
			return pushFailure(err)
		case got == d.Digest:
			return nil
		case got != "":
			return pushFailure(registry.ErrPushConflict)
		}
		for _, blob := range d.Blobs {
			if err := pub.PutBlob(ctx, blob.Digest, blob.Size, blob.Reader); err != nil {
				return pushFailure(err)
			}
		}
		return pushFailure(pub.PutManifest(ctx, target.Reference(), d.Digest, bytes.NewReader(d.Manifest), int64(len(d.Manifest)), func() error { return nil }))
	})
}

func (c *calls) serveFleetImage(ctx context.Context, owner string, info *v1.DockerArtifactInfo, digest, publication string, tickets map[string]string) (*agentv1.FleetImageResult, error) {
	lease := info.GetArtifactId()
	if publication == "" {
		publication = lease
	}
	abort := func() { _, _ = c.cfg.artifacts.Abort(lease, owner) }
	var listen netip.Addr
	port := mesh.BuildPort
	peers := make([]string, 0, len(tickets))
	for server, ticket := range tickets {
		local, _, fake, ok := c.buildAddresses(server)
		if !ok || len(ticket) != 64 || listen.IsValid() && listen != local {
			abort()
			return nil, errFleetPath
		}
		listen = local
		peers = append(peers, server)
		if fake {
			port = 0
		}
	}
	p := &c.fleetPublications
	p.Lock()
	for p.cancel != nil {
		done := p.done
		p.Unlock()
		resource.Progress(ctx, "Waiting for the builder's current image transfer")
		select {
		case <-done:
		case <-ctx.Done():
			abort()
			return nil, ctx.Err()
		}
		p.Lock()
	}
	if err := ctx.Err(); err != nil {
		p.Unlock()
		abort()
		return nil, err
	}
	serveCtx, cancel := context.WithTimeout(c.ctx, registry.PushTimeout)
	done := make(chan struct{})
	p.id, p.cancel, p.done = publication, cancel, done
	p.Unlock()
	type read struct {
		port uint32
		err  error
	}
	ready := make(chan read, 1)
	// The registry, HTTP and archive code the publication runs stays resident
	// until it and any other transfer end, then goes back to the file (ADR 0109).
	release := pageout.Hold()
	go func() {
		defer func() {
			cancel()
			abort()
			p.Lock()
			p.id, p.cancel, p.done = "", nil, nil
			close(done)
			p.Unlock()
			release()
		}()
		signalled := false
		err := c.cfg.artifacts.WithFleetPush(serveCtx, lease, owner, info.GetSha256(), func(d *artifact.Distribution) error {
			if d.Digest != digest {
				return errFleetImage
			}
			admit := func(addr netip.Addr) bool { return c.fleetAddressAllowed(tickets, addr) }
			handler := c.fleetTicketHandler(tickets, distributionHandler(d))
			srv, addr, err := listenFleetImage(serveCtx, listen.String(), port, admit, handler)
			if err != nil {
				return fmt.Errorf("the builder cannot listen on private network port %d, so it cannot serve the image. Check that its mesh address is available and free the port: %w", port, err)
			}
			release, err := c.openFleetImagePaths(serveCtx, peers, false, port == 0)
			if err != nil {
				srv.Close()
				return err
			}
			defer release()
			defer srv.Close()
			signalled = true
			ready <- read{port: uint32(addr.Port())}
			<-serveCtx.Done()
			return nil
		})
		if !signalled {
			ready <- read{err: err}
		}
	}()
	select {
	case result := <-ready:
		if result.err != nil {
			return nil, result.err
		}
		if err := ctx.Err(); err != nil {
			cancel()
			return nil, err
		}
		return &agentv1.FleetImageResult{Digest: digest, Port: result.port, Publication: publication}, nil
	case <-ctx.Done():
		cancel()
		return nil, ctx.Err()
	}
}

// fleetAddressAllowed filters connections before they can take a read slot.
func (c *calls) fleetAddressAllowed(tickets map[string]string, addr netip.Addr) bool {
	for peer := range tickets {
		_, remote, _, ok := c.buildAddresses(peer)
		if ok && remote == addr {
			return true
		}
	}
	return false
}

// fleetTicketHandler checks both the live WireGuard address and the ticket
// issued to that peer for this publication on every request.
func (c *calls) fleetTicketHandler(tickets map[string]string, next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		addr, err := netip.ParseAddr(host)
		token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if err == nil && bearer && len(token) == 64 {
			for peer, ticket := range tickets {
				_, remote, _, ok := c.buildAddresses(peer)
				if ok && remote == addr && subtle.ConstantTimeCompare([]byte(token), []byte(ticket)) == 1 {
					next.ServeHTTP(w, r)
					return
				}
			}
		}
		http.NotFound(w, r)
	}
}

func distributionHandler(d *artifact.Distribution) http.HandlerFunc {
	blobs := make(map[string]artifact.Blob, len(d.Blobs))
	for _, b := range d.Blobs {
		blobs[b.Digest] = b
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
		switch {
		case r.URL.Path == "/v2/":
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == imageRepository+"/manifests/"+d.Digest:
			w.Header().Set("Content-Type", registry.OCIManifest)
			w.Header().Set("Docker-Content-Digest", d.Digest)
			w.Header().Set("Content-Length", strconv.Itoa(len(d.Manifest)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(d.Manifest)
			}
		case strings.HasPrefix(r.URL.Path, imageRepository+"/blobs/"):
			blob, ok := blobs[strings.TrimPrefix(r.URL.Path, imageRepository+"/blobs/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Docker-Content-Digest", blob.Digest)
			serveFleetBlob(w, r, blobReader(blob))
		default:
			http.NotFound(w, r)
		}
	}
}

func (c *calls) fleetImageControl(ctx context.Context, callID uint64, ask *agentv1.FleetImageCall) (*agentv1.FleetImageResult, error) {
	if id := ask.GetClose(); id != "" {
		return &agentv1.FleetImageResult{}, c.fleetPublications.close(ctx, id)
	}
	ref := resourcepb.FromRef(ask.GetResource())
	if !builtFor(ref, ask.GetImage()) || c.cfg.Docker == nil {
		return nil, errFleetImage
	}
	if ask.GetInspect() {
		image, err := c.cfg.Docker.InspectImage(ctx, ask.GetImage())
		switch {
		case docker.IsNotFound(err):
			return &agentv1.FleetImageResult{}, nil
		case err != nil:
			return nil, err
		case !docker.IsImageID(image.ID):
			return nil, errFleetImage
		default:
			return &agentv1.FleetImageResult{Digest: image.ID}, nil
		}
	}
	if !docker.IsImageID(ask.GetDigest()) || c.cfg.artifacts == nil {
		return nil, errFleetImage
	}
	progress := c.progress(callID)
	defer progress.stop()
	ctx = resource.WithActivities(ctx, progress.say)
	release, err := c.cfg.artifacts.TakePush(ctx, func() { resource.Progress(ctx, "Waiting for an image transfer slot") })
	if err != nil {
		return nil, err
	}
	defer release()
	if err := c.receiveFleetImage(ctx, ref, ask); err != nil {
		return nil, err
	}
	return &agentv1.FleetImageResult{Digest: ask.GetDigest()}, nil
}

func (c *calls) receiveFleetImage(ctx context.Context, ref resource.Ref, ask *agentv1.FleetImageCall) (err error) {
	// What the pull runs goes back to the file once it and any other transfer
	// end (ADR 0109).
	defer pageout.Hold()()
	var pullRef string
	var publicationGone atomic.Bool
	if registryRef := ask.GetRegistryReference(); registryRef != "" {
		r, err := registry.Parse(registryRef)
		if err != nil || len(ask.GetRegistryAuth()) == 0 {
			return errFleetImage
		}
		signedIn, err := c.signedIn(ctx, ref, ask.GetRegistryAuth())
		if err != nil {
			return err
		}
		ctx = signedIn(ctx)
		pullRef = r.Name() + "@" + ask.GetDigest()
	} else {
		closeProxy, address, auth, err := c.fleetPullProxy(ctx, ask, &publicationGone)
		if err != nil {
			return err
		}
		defer closeProxy()
		ctx = docker.WithRegistryAuth(ctx, address, auth.Header())
		pullRef = address + "/dockwell/build@" + ask.GetDigest()
		defer func() {
			// A successful load already has its immutable tag. With a failed
			// load, clear anything Docker kept under the temporary reference.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			remove := c.cfg.Docker.RemoveImage(cleanup, pullRef)
			if err == nil && remove != nil {
				err = fmt.Errorf("could not remove the temporary build image reference: %w", remove)
			}
		}()
	}
	// Transport interruption is restartable. Docker keeps complete layers and
	// verifies the manifest and layers before it exposes the digest.
	for attempt := 0; ; attempt++ {
		publicationGone.Store(false)
		err := c.cfg.Docker.PullImageBytes(ctx, pullRef, func(done, total int64) {
			resource.Progress(ctx, "Receiving image layers ("+docker.SizeOf(done, total)+")")
		})
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt == 1 {
			if publicationGone.Load() {
				return errFleetPublicationGone
			}
			return fmt.Errorf("could not verify or receive the built image. Check Docker and deploy again: %w", err)
		}
	}
	image, err := c.cfg.Docker.InspectImage(ctx, pullRef)
	if err != nil || !docker.IsImageID(image.ID) || !slices.Contains(image.RepoDigests, pullRef) {
		return errFleetImage
	}
	if expected := ask.GetExpectedImageId(); expected != "" && image.ID != expected {
		return errFleetImage
	}
	// Never replace a tag if it's already bound to different bytes.
	existing, err := c.cfg.Docker.InspectImage(ctx, ask.GetImage())
	switch {
	case err == nil && existing.ID != image.ID:
		return errFleetTag
	case err == nil:
	case docker.IsNotFound(err):
		if err := c.cfg.Docker.TagImage(ctx, image.ID, ask.GetImage()); err != nil {
			return err
		}
	default:
		return errFleetImage
	}
	build.PruneImages(ctx, c.cfg.Docker, c.logger, ask.GetImage(), build.KeepBuilt)
	return nil
}

func (c *calls) fleetPullProxy(ctx context.Context, ask *agentv1.FleetImageCall, publicationGone *atomic.Bool) (func(), string, registry.Auth, error) {
	source := ask.GetSourceServer()
	local, remote, fake, ok := c.buildAddresses(source)
	port := ask.GetPort()
	if !ok || len(ask.GetTicket()) != 64 || port == 0 || port > 65535 || !fake && port != mesh.BuildPort {
		return nil, "", registry.Auth{}, errFleetPath
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, "", registry.Auth{}, err
	}
	password := hex.EncodeToString(nonce[:])
	builder := netip.AddrPortFrom(remote, uint16(port))
	dial := netguard.FleetImageDialer(local, builder, func() bool {
		l, r, f, ok := c.buildAddresses(source)
		return ok && l == local && r == remote && f == fake
	})
	transport := &http.Transport{
		DialContext: dial, DisableCompression: true, DisableKeepAlives: true, MaxConnsPerHost: maxFleetImageConnections,
		ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 15 * time.Second,
	}
	handler := meshProxy(transport, builder.String(), ask.GetTicket(), ask.GetDigest(), password, publicationGone)
	release, err := c.openFleetImagePaths(ctx, []string{source}, true, fake)
	if err != nil {
		return nil, "", registry.Auth{}, err
	}
	server, address, err := listenFleetImage(ctx, "127.0.0.1", 0, nil, handler)
	if err != nil {
		release()
		return nil, "", registry.Auth{}, fmt.Errorf("the local build image bridge for Docker could not listen, so the image cannot be loaded. Check local TCP listeners and deploy again: %w", err)
	}
	// The listener closes every connection after its reply and waits for
	// active handlers. Idle upstream connections would serve no purpose.
	closeProxy := func() {
		server.Close()
		release()
	}
	return closeProxy, address.String(), registry.Auth{Registry: address.String(), Username: "dockwell", Password: password}, nil
}

func meshProxy(transport http.RoundTripper, peer, ticket, digest, password string, publicationGone *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		username, candidate, ok := r.BasicAuth()
		if !ok || username != "dockwell" || subtle.ConstantTimeCompare([]byte(candidate), []byte(password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Dockwell build transfer"`)
			w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		switch {
		case r.URL.Path == "/v2/":
			w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		case r.URL.Path == imageRepository+"/manifests/"+digest:
			forwardFleetManifest(w, r, transport, peer, ticket, digest, publicationGone)
			return
		case strings.HasPrefix(r.URL.Path, imageRepository+"/blobs/") && docker.IsImageID(strings.TrimPrefix(r.URL.Path, imageRepository+"/blobs/")):
		default:
			http.NotFound(w, r)
			return
		}
		forwardMeshImage(w, r, transport, peer, ticket, publicationGone)
	}
}

func blobReader(b artifact.Blob) *io.SectionReader {
	file, off, size := b.Reader.Outer()
	return io.NewSectionReader(file, off, size)
}

func forwardMeshImage(w http.ResponseWriter, r *http.Request, t http.RoundTripper, peer, ticket string, publicationGone *atomic.Bool) {
	//nolint:gosec // peer is an approved WireGuard address and the route is an allowlisted digest path.
	req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://"+peer+r.URL.Path, http.NoBody)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	req.Header.Set("Authorization", "Bearer "+ticket)
	req.Header.Set("Range", r.Header.Get("Range"))
	resp, err := t.RoundTrip(req)
	if err != nil {
		markFleetPublicationGone(publicationGone, err)
		http.Error(w, "the mesh image server is unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		http.Error(w, "the mesh image server redirected a layer request", http.StatusBadGateway)
		return
	}
	for _, h := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Docker-Content-Digest", "Docker-Distribution-Api-Version"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.CopyBuffer(w, resp.Body, make([]byte, 32<<10))
}

// forwardFleetManifest verifies the exact bytes and allowed descriptors before
// Docker sees the manifest. A HEAD follows the same checks as a GET.
func forwardFleetManifest(w http.ResponseWriter, r *http.Request, transport http.RoundTripper, peer, ticket, digest string, publicationGone *atomic.Bool) {
	//nolint:gosec // peer is an approved WireGuard address and the route is an allowlisted digest path.
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://"+peer+r.URL.Path, http.NoBody)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	req.Header.Set("Authorization", "Bearer "+ticket)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		markFleetPublicationGone(publicationGone, err)
		http.Error(w, "the mesh image server is unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		publicationGone.Store(true)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFleetManifest+1))
	if resp.StatusCode != http.StatusOK || err != nil || len(data) > maxFleetManifest || !validFleetManifest(data, digest) {
		http.Error(w, "the builder's manifest could not be verified for mesh delivery", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", registry.OCIManifest)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func markFleetPublicationGone(gone *atomic.Bool, err error) {
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) {
		gone.Store(true)
	}
}

func validFleetManifest(data []byte, digest string) bool {
	sum := sha256.Sum256(data)
	if "sha256:"+hex.EncodeToString(sum[:]) != digest {
		return false
	}
	type descriptor struct {
		MediaType string
		Digest    string
		Size      int64
		URLs      []string
	}
	var manifest struct {
		SchemaVersion int
		MediaType     string
		Config        descriptor
		Layers        []descriptor
		Manifests     json.RawMessage
		Subject       json.RawMessage
	}
	valid := func(d descriptor) bool {
		return len(d.URLs) == 0 && docker.IsImageID(d.Digest) && d.Size >= 0
	}
	if json.Unmarshal(data, &manifest) != nil || manifest.SchemaVersion != 2 ||
		manifest.MediaType != registry.OCIManifest || manifest.Manifests != nil || manifest.Subject != nil ||
		manifest.Layers == nil || manifest.Config.MediaType != "application/vnd.oci.image.config.v1+json" || !valid(manifest.Config) {
		return false
	}
	for _, layer := range manifest.Layers {
		if !valid(layer) {
			return false
		}
		switch layer.MediaType {
		case "application/vnd.oci.image.layer.v1.tar", "application/vnd.oci.image.layer.v1.tar+gzip":
		default:
			return false
		}
	}
	return true
}
