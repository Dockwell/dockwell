// SPDX-License-Identifier: AGPL-3.0-only

package alertoutcome

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestLegacyDeliveryOutcomes(t *testing.T) {
	for _, tt := range []struct {
		said string
		ok   bool
		want *Outcome
	}{
		{"it resolved before this went", false, &Outcome{Code: ResolvedBeforeSend}},
		{"the channel was removed", false, &Outcome{Code: ChannelRemoved}},
		{"connection refused", false, &Outcome{Code: Unreachable}},
		{"no such host: example.com", false, &Outcome{Code: Unreachable}},
		{"no answer in time", false, &Outcome{Code: TimedOut}},
		{"202 Accepted", true, &Outcome{Code: Sent, Status: 202}},
		{"403 Forbidden: invalid token", false, &Outcome{Code: ReceiverRefused, Status: 403, ReceiverDetail: "invalid token"}},
		{"454 4.7.0 TLS not available", false, &Outcome{Code: ReceiverRefused, Status: 454, ReceiverDetail: "4.7.0 TLS not available"}},
		{"429 Too Many Requests", false, &Outcome{Code: RateLimited, Status: 429}},
		{"alert channel can't send through connection alerts-mail, which isn't on this install", false, &Outcome{Code: ConnectionMissing, Connection: "alerts-mail"}},
		{"connection alerts-mail isn't a mail server", false, &Outcome{Code: ConnectionUnusable, Connection: "alerts-mail", Reason: ConnectionNotMail}},
		{"connection alerts-mail can't send alert email: the SMTP server isn't ready", false, &Outcome{Code: ConnectionUnusable, Connection: "alerts-mail", Reason: MailTransport}},
		{"connection " + strings.Repeat("x", 63) + " can't send alert email: the SMTP server can't be 169.254.169.254, as that's a link-local address, where a cloud keeps its met…", false, &Outcome{Code: ConnectionUnusable, Connection: strings.Repeat("x", 63), Reason: dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_METADATA}},
		{"connection alerts-mail is marked shared, because a connection alerts use serves no app", false, &Outcome{Code: ConnectionUnusable, Connection: "alerts-mail", Reason: ConnectionShared}},
		{"connection alerts-mail is used by an app link, so an alert channel can't send through it", false, &Outcome{Code: ConnectionUnusable, Connection: "alerts-mail", Reason: ConnectionUsedByApp}},
		{"an app holds the password of connection alerts-mail. Paste a password made for alerts alone", false, &Outcome{Code: ConnectionUnusable, Connection: "alerts-mail", Reason: AppHoldsPassword}},
		{"Dockwell couldn't read mail connection alerts-mail", false, &Outcome{Code: ConnectionUnusable, Connection: "alerts-mail", Reason: ConnectionUnreadable}},
		{"Dockwell couldn't read mail connection", false, &Outcome{Code: ConnectionUnusable, Reason: ChannelUnreadable}},
		{"the address is one Dockwell sends nothing to", false, &Outcome{Code: AddressBlocked}},
		{"169.254.169.254 is a link-local address, where a cloud keeps its metadata service, so Dockwell sends nothing there", false, &Outcome{Code: AddressBlocked, Reason: dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_METADATA}},
		{"127.0.0.1 is this server's own address, so Dockwell sends nothing there", false, &Outcome{Code: AddressBlocked, Reason: dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_THIS_SERVER}},
		{"connection reset by peer", false, &Outcome{Code: Unreachable}},
		{"dial tcp: no route to host", false, &Outcome{Code: Unreachable}},
		{"network is unreachable", false, &Outcome{Code: Unreachable}},
		{"EOF", false, &Outcome{Code: Unreachable}},
		{"context deadline exceeded", false, &Outcome{Code: TimedOut}},
		{"alert channel can't send through connection " + strings.Repeat("x", 156) + "…", false, &Outcome{Code: ConnectionMissing}},
		{"Dockwell gave up after 26 hours: connection " + strings.Repeat("x", 141) + " is used by …", false, &Outcome{Code: GaveUp, LastAttempt: &Outcome{Code: ConnectionUnusable, Connection: strings.Repeat("x", 141), Reason: ConnectionUsedByApp}}},
		{"the mail server refused sign-in for connection alerts-mail (535). Check its user and password", false, &Outcome{Code: SignInRefused, Connection: "alerts-mail", Status: 535}},
		{"the server signs in with CRAM-MD5, and Dockwell with PLAIN or LOGIN, so it sent nothing", false, &Outcome{Code: SignInMethodUnsupported}},
		{"the mail server for connection " + strings.Repeat("x", 156) + " doesn't offe…", false, &Outcome{Code: SignInMethodUnsupported, Connection: strings.Repeat("x", 156)}},
		{"accepted by smtp.example.com; it refused a@example.com (550 unavailable)", true, &Outcome{Code: SomeRecipientsRefused, ReceiverDetail: "a@example.com (550 unavailable)"}},
		{"Dockwell gave up after 1 d: 502 Bad Gateway", false, &Outcome{Code: GaveUp, LastAttempt: &Outcome{Code: ReceiverRefused, Status: 502}}},
		{"Something went wrong", false, &Outcome{Code: Undelivered, RecordedDetail: "Something went wrong"}},
		{"", false, nil},
	} {
		t.Run(tt.said, func(t *testing.T) {
			if got := Legacy(tt.said, tt.ok); !proto.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
