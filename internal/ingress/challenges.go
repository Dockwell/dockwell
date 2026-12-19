// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"errors"
	"time"
)

// Challenge is a public answer at a single host and token, independent of TLS.
type Challenge struct {
	Domain, Token, Answer string
	Expires               time.Time
	Remove                bool
}

// Challenger can serve individual HTTP-01 answers on port 80.
type Challenger interface {
	PutChallenge(context.Context, Challenge) error
}

// PutChallenge changes one token on the active ingress.
func (m *Manager) PutChallenge(ctx context.Context, challenge Challenge) error {
	if err := m.mu.lock(ctx); err != nil {
		return err
	}
	defer m.mu.unlock()
	proxy, ok := m.Proxy.(Challenger)
	if !ok {
		return errors.New("this ingress can't answer HTTP-01 challenges")
	}
	return proxy.PutChallenge(ctx, challenge)
}
