// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"io"
	"net/http"
	"net/netip"

	"github.com/dockwell/dockwell/internal/agent/fleethttp"
	"github.com/dockwell/dockwell/internal/registry"
)

// listenFleetImage serves a built image to its replicas on the build port,
// one bodyless HTTP request per connection, as Docker's GET and HEAD of a
// read-only registry need. The listener, its workers and its buffers exist
// only for the duration of a planned transfer.
func listenFleetImage(ctx context.Context, host string, port int, admit func(netip.Addr) bool, handler http.Handler) (*fleethttp.Server, netip.AddrPort, error) {
	return fleethttp.Listen(ctx, host, port, fleethttp.Options{
		Admit:        admit,
		Connections:  maxFleetImageConnections,
		WriteTimeout: registry.PushTimeout,
	}, handler)
}

// serveFleetBlob serves a complete blob or one byte range. Docker can retry
// or resume a layer without reading the rest of the archive into memory.
func serveFleetBlob(w http.ResponseWriter, r *http.Request, data *io.SectionReader) {
	fleethttp.ServeRange(w, r, data)
}
