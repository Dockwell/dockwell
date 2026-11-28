// SPDX-License-Identifier: AGPL-3.0-only

package terminals

import (
	"context"
	"net/http"
	"time"

	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
)

type attachmentResponseKey struct{}

// GuardAttachment gives a revoked attachment a way to interrupt an HTTP write
// that is already blocked on its browser.
func GuardAttachment(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == dockwellv1connect.TerminalServiceAttachTerminalProcedure {
			r = r.WithContext(context.WithValue(r.Context(), attachmentResponseKey{}, http.NewResponseController(w)))
		}
		next.ServeHTTP(w, r)
	})
}

func interruptAttachment(ctx, access context.Context, cancel context.CancelFunc) func() {
	finished := make(chan struct{})
	stop := context.AfterFunc(access, func() {
		defer close(finished)
		cancel()
		if response, ok := ctx.Value(attachmentResponseKey{}).(*http.ResponseController); ok {
			_ = response.SetWriteDeadline(time.Now())
		}
	})
	return func() {
		// The response writer can't be used once the HTTP handler returns.
		if !stop() {
			<-finished
		}
	}
}
