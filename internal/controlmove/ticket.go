// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/pki"
)

// ticketPrefix versions the move ticket's format.
const ticketPrefix = "dwm1."

// SecretSize is the length of a move's secret, in bytes.
const SecretSize = 32

// ErrMalformedTicket is a move ticket that can't be read.
var ErrMalformedTicket = errors.New("this isn't a valid move ticket; copy the whole ticket from Move control server, starting with dwm1")

// EncodeTicket renders a move ticket as the string dockwell control receive takes.
func EncodeTicket(t *agentv1.ControlMoveTicket) string {
	b, err := proto.Marshal(t)
	if err != nil {
		panic(err) // a ControlMoveTicket always marshals
	}
	return ticketPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// DecodeTicket parses and checks a move ticket.
func DecodeTicket(s string) (*agentv1.ControlMoveTicket, error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(s), ticketPrefix)
	if !ok {
		return nil, ErrMalformedTicket
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, ErrMalformedTicket
	}
	t := &agentv1.ControlMoveTicket{}
	if err := proto.Unmarshal(b, t); err != nil {
		return nil, ErrMalformedTicket
	}
	if len(t.GetControlUrls()) == 0 {
		return nil, ErrMalformedTicket
	}
	for _, address := range append(t.GetControlUrls(), t.GetAddress()) {
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("%w (its address %q isn't an https URL)", ErrMalformedTicket, address)
		}
	}
	if !strings.HasPrefix(t.GetCaPin(), pki.PinPrefix) || t.GetMoveId() == "" || len(t.GetSecret()) != SecretSize || t.GetExpires() <= 0 {
		return nil, ErrMalformedTicket
	}
	return t, nil
}
