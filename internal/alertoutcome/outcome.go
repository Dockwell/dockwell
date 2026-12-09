// SPDX-License-Identifier: AGPL-3.0-only

// Package alertoutcome reads structured alert delivery results and their legacy strings.
package alertoutcome

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/netguard"
)

type (
	// Outcome is the delivery result carried by the API.
	Outcome = dockwellv1.AlertDeliveryOutcome
	// Code identifies the result of a delivery or attempt.
	Code = dockwellv1.AlertDeliveryOutcome_Code
	// Reason identifies a specific connection or address problem.
	Reason = dockwellv1.AlertDeliveryOutcome_Reason
)

// Codes used to write and read alert delivery outcomes.
const (
	Sent                    = dockwellv1.AlertDeliveryOutcome_CODE_SENT
	Pending                 = dockwellv1.AlertDeliveryOutcome_CODE_PENDING
	ResolvedBeforeSend      = dockwellv1.AlertDeliveryOutcome_CODE_RESOLVED_BEFORE_SEND
	ChannelRemoved          = dockwellv1.AlertDeliveryOutcome_CODE_CHANNEL_REMOVED
	Unreachable             = dockwellv1.AlertDeliveryOutcome_CODE_UNREACHABLE
	ReceiverRefused         = dockwellv1.AlertDeliveryOutcome_CODE_RECEIVER_REFUSED
	SignInRefused           = dockwellv1.AlertDeliveryOutcome_CODE_SIGN_IN_REFUSED
	TimedOut                = dockwellv1.AlertDeliveryOutcome_CODE_TIMED_OUT
	GaveUp                  = dockwellv1.AlertDeliveryOutcome_CODE_GAVE_UP
	RateLimited             = dockwellv1.AlertDeliveryOutcome_CODE_RATE_LIMITED
	AddressBlocked          = dockwellv1.AlertDeliveryOutcome_CODE_ADDRESS_BLOCKED
	TLSCertificateInvalid   = dockwellv1.AlertDeliveryOutcome_CODE_TLS_CERTIFICATE_INVALID
	StartTLSUnavailable     = dockwellv1.AlertDeliveryOutcome_CODE_STARTTLS_UNAVAILABLE
	SignInRequiresTLS       = dockwellv1.AlertDeliveryOutcome_CODE_SIGN_IN_REQUIRES_TLS
	SignInUnavailable       = dockwellv1.AlertDeliveryOutcome_CODE_SIGN_IN_UNAVAILABLE
	SignInMethodUnsupported = dockwellv1.AlertDeliveryOutcome_CODE_SIGN_IN_METHOD_UNSUPPORTED
	InvalidSender           = dockwellv1.AlertDeliveryOutcome_CODE_INVALID_SENDER
	RecipientsRefused       = dockwellv1.AlertDeliveryOutcome_CODE_RECIPIENTS_REFUSED
	SomeRecipientsRefused   = dockwellv1.AlertDeliveryOutcome_CODE_SOME_RECIPIENTS_REFUSED
	ConnectionMissing       = dockwellv1.AlertDeliveryOutcome_CODE_CONNECTION_MISSING
	ConnectionUnusable      = dockwellv1.AlertDeliveryOutcome_CODE_CONNECTION_UNUSABLE
	InvalidURL              = dockwellv1.AlertDeliveryOutcome_CODE_INVALID_URL
	UnsupportedChannel      = dockwellv1.AlertDeliveryOutcome_CODE_UNSUPPORTED_CHANNEL
	MessageUnwritable       = dockwellv1.AlertDeliveryOutcome_CODE_MESSAGE_UNWRITABLE
	ReceiverReply           = dockwellv1.AlertDeliveryOutcome_CODE_RECEIVER_REPLY
	ReplyTooLarge           = dockwellv1.AlertDeliveryOutcome_CODE_REPLY_TOO_LARGE
	Undelivered             = dockwellv1.AlertDeliveryOutcome_CODE_UNDELIVERED
)

// Reasons specific to resolving a channel or its mail connection.
const (
	ConnectionNotMail    = dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_NOT_MAIL
	MailTransport        = dockwellv1.AlertDeliveryOutcome_REASON_MAIL_TRANSPORT
	ConnectionShared     = dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_SHARED
	ConnectionUsedByApp  = dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_USED_BY_APP
	AppHoldsPassword     = dockwellv1.AlertDeliveryOutcome_REASON_APP_HOLDS_PASSWORD
	ConnectionUnreadable = dockwellv1.AlertDeliveryOutcome_REASON_CONNECTION_UNREADABLE
	ChannelUnreadable    = dockwellv1.AlertDeliveryOutcome_REASON_CHANNEL_UNREADABLE
	WaitRateLimit        = dockwellv1.AlertDeliveryOutcome_REASON_WAIT_RATE_LIMIT
	WaitChannelBusy      = dockwellv1.AlertDeliveryOutcome_REASON_WAIT_CHANNEL_BUSY
)

// BlockedAddress translates a netguard restriction into delivery data.
func BlockedAddress(reason netguard.RefusalReason) Reason {
	switch reason {
	case netguard.RefusalMetadata:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_METADATA
	case netguard.RefusalLinkLocal:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_LINK_LOCAL
	case netguard.RefusalMulticast:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_MULTICAST
	case netguard.RefusalUnspecified:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_UNSPECIFIED
	case netguard.RefusalBroadcast:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_BROADCAST
	case netguard.RefusalReserved:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_RESERVED
	case netguard.RefusalThisServer:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_THIS_SERVER
	case netguard.RefusalPrivate:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_PRIVATE
	case netguard.RefusalRequiresTLS:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_REQUIRES_TLS
	case netguard.RefusalFleetNetwork:
		return dockwellv1.AlertDeliveryOutcome_REASON_ADDRESS_FLEET_NETWORK
	default:
		return dockwellv1.AlertDeliveryOutcome_REASON_UNSPECIFIED
	}
}

var (
	signInRefused = regexp.MustCompile(`^the mail server refused sign-in(?: for connection ([^ ]+))? \((\d{3})\)(?:\.|…|$)`)
	legacyStatus  = regexp.MustCompile(`^([1-9]\d{2})(?: (.*))?$`)
)

// Legacy decodes pre-outcome records. Only lines with evidence of an HTTP or
// SMTP reply are attributed to the receiver.
func Legacy(said string, ok bool) *Outcome {
	if said == "" {
		if ok {
			return &Outcome{Code: Sent}
		}
		return nil
	}
	if strings.HasPrefix(said, "Dockwell gave up after ") {
		_, last, _ := strings.Cut(said, ": ")
		return &Outcome{Code: GaveUp, LastAttempt: legacyAttempt(last, false)}
	}
	return legacyAttempt(said, ok)
}

func legacyAttempt(said string, ok bool) *Outcome {
	switch said {
	case "":
		return nil
	case "it resolved before this went":
		return &Outcome{Code: ResolvedBeforeSend}
	case "the channel was removed":
		return &Outcome{Code: ChannelRemoved}
	case "it couldn't be reached", "connection refused", "no such host",
		"connection reset by peer", "connection aborted", "software caused connection abort",
		"network is unreachable", "network is down", "network dropped connection on reset",
		"no route to host", "host is down", "broken pipe", "EOF", "unexpected EOF",
		"connection reset by remote host", "use of closed network connection",
		"operation was canceled", "context canceled":
		return &Outcome{Code: Unreachable}
	case "no answer in time", "i/o timeout", "operation timed out", "context deadline exceeded":
		return &Outcome{Code: TimedOut}
	case "the answer is longer than Dockwell reads":
		return &Outcome{Code: ReplyTooLarge}
	case "the address is one Dockwell sends nothing to":
		return &Outcome{Code: AddressBlocked}
	case "its URL isn't one to send to":
		return &Outcome{Code: InvalidURL}
	case "this channel sends nowhere Dockwell knows of":
		return &Outcome{Code: UnsupportedChannel}
	case "Dockwell couldn't write the message":
		return &Outcome{Code: MessageUnwritable}
	case "the server doesn't offer STARTTLS, so Dockwell sent nothing. Use TLS, or a server that offers it":
		return &Outcome{Code: StartTLSUnavailable}
	case "Dockwell sends a password only over TLS, so it sent nothing":
		return &Outcome{Code: SignInRequiresTLS}
	case "who it comes from isn't an email address":
		return &Outcome{Code: InvalidSender}
	}
	if m := signInRefused.FindStringSubmatch(said); m != nil {
		status, _ := strconv.ParseUint(m[2], 10, 32)
		return &Outcome{Code: SignInRefused, Connection: m[1], Status: uint32(status)}
	}
	if _, rest, found := strings.Cut(said, " is "); found {
		why, _, full := strings.Cut(rest, ", so Dockwell sends nothing there")
		if full {
			return &Outcome{Code: AddressBlocked, Reason: BlockedAddress(netguard.RefusalReasonOf(why))}
		}
		if strings.HasSuffix(said, "…") {
			why, _, _ = strings.Cut(rest, ", so ")
			if reason := netguard.RefusalReasonOf(why); reason != netguard.RefusalUnknown {
				return &Outcome{Code: AddressBlocked, Reason: BlockedAddress(reason)}
			}
		}
	}
	switch {
	case strings.HasPrefix(said, "no such host: "), strings.HasPrefix(said, "lookup "),
		strings.HasPrefix(said, "read tcp"), strings.HasPrefix(said, "write tcp"),
		strings.HasPrefix(said, "dial tcp"), strings.HasPrefix(said, "tls: "),
		strings.HasPrefix(said, "remote error: tls: "), strings.HasPrefix(said, "connect: "),
		strings.HasPrefix(said, "read: "), strings.HasPrefix(said, "write: "),
		strings.HasPrefix(said, "recvfrom: "), strings.HasPrefix(said, "sendto: "):
		return &Outcome{Code: Unreachable}
	case strings.HasPrefix(said, "the mail server refused sign-in") && strings.HasSuffix(said, "…"):
		return &Outcome{Code: SignInRefused}
	case strings.Contains(said, "isn't an address to connect to: the address is one Dockwell sends nothing to"):
		return &Outcome{Code: AddressBlocked}
	case strings.HasPrefix(said, "its certificate isn't valid:"):
		return &Outcome{Code: TLSCertificateInvalid}
	case strings.HasPrefix(said, "the server doesn't offer to sign in"):
		name := ""
		if _, rest, found := strings.Cut(said, "Pick a mail connection other than "); found {
			name, _ = legacyConnection(rest, " ")
		}
		return &Outcome{Code: SignInUnavailable, Connection: name}
	case strings.HasPrefix(said, "the server doesn't offer PLAIN or LOGIN sign-in"),
		strings.HasPrefix(said, "the server signs in with "):
		return &Outcome{Code: SignInMethodUnsupported}
	case strings.HasPrefix(said, "the mail server for connection "):
		name, suffix := legacyConnection(strings.TrimPrefix(said, "the mail server for connection "), " ")
		if legacyPrefix(suffix, "doesn't offer PLAIN or LOGIN sign-in") || suffix == "…" {
			return &Outcome{Code: SignInMethodUnsupported, Connection: name}
		}
	case strings.HasPrefix(said, "alert channel can't send through connection "):
		name, _ := legacyConnection(strings.TrimPrefix(said, "alert channel can't send through connection "), ",")
		return &Outcome{Code: ConnectionMissing, Connection: name}
	case strings.HasPrefix(said, "Dockwell couldn't read mail connection "):
		name, _ := legacyConnection(strings.TrimPrefix(said, "Dockwell couldn't read mail connection "), " ")
		reason := ConnectionUnreadable
		if name == "" && !strings.HasSuffix(said, "…") {
			reason = ChannelUnreadable
		}
		return &Outcome{Code: ConnectionUnusable, Connection: name, Reason: reason}
	case said == "Dockwell couldn't read mail connection":
		return &Outcome{Code: ConnectionUnusable, Reason: ChannelUnreadable}
	case strings.HasPrefix(said, "connection "):
		name, suffix := legacyConnection(strings.TrimPrefix(said, "connection "), " ")
		for _, known := range []struct {
			prefix string
			reason Reason
		}{
			{"isn't a mail server", ConnectionNotMail},
			{"can't send alert email", MailTransport},
			{"is marked shared", ConnectionShared},
			{"is used by an app link", ConnectionUsedByApp},
		} {
			if legacyPrefix(suffix, known.prefix) {
				reason := known.reason
				if reason == MailTransport {
					if _, why, found := strings.Cut(suffix, ", as that's "); found {
						if blocked := netguard.RefusalReasonOf(why); blocked != netguard.RefusalUnknown {
							reason = BlockedAddress(blocked)
						}
					}
				}
				return &Outcome{Code: ConnectionUnusable, Connection: name, Reason: reason}
			}
		}
		if strings.HasSuffix(said, "…") {
			return &Outcome{Code: ConnectionUnusable, Connection: name}
		}
	case strings.HasPrefix(said, "an app holds the password of connection "):
		name, _ := legacyConnection(strings.TrimPrefix(said, "an app holds the password of connection "), ".")
		return &Outcome{Code: ConnectionUnusable, Connection: name, Reason: AppHoldsPassword}
	case strings.HasPrefix(said, "the server refused every address: "):
		return &Outcome{Code: RecipientsRefused, ReceiverDetail: strings.TrimPrefix(said, "the server refused every address: ")}
	case ok && strings.HasPrefix(said, "accepted by "):
		if _, refused, found := strings.Cut(said, "; it refused "); found {
			return &Outcome{Code: SomeRecipientsRefused, ReceiverDetail: refused}
		}
		return &Outcome{Code: Sent}
	}
	if m := legacyStatus.FindStringSubmatch(said); m != nil {
		status, _ := strconv.ParseUint(m[1], 10, 32)
		detail := m[2]
		standard := http.StatusText(int(status))
		if detail == standard {
			detail = ""
		} else if standard != "" {
			detail = strings.TrimPrefix(detail, standard+": ")
		}
		code := ReceiverRefused
		switch {
		case ok:
			code = Sent
		case status == 429:
			code = RateLimited
		}
		return &Outcome{Code: code, Status: uint32(status), ReceiverDetail: detail}
	}
	return Unclassified(said, ok)
}

// Unclassified words a historical delivery with an unattributed record.
func Unclassified(said string, ok bool) *Outcome {
	code := Undelivered
	if ok {
		code = Sent
	}
	return &Outcome{Code: code, RecordedDetail: said}
}

// legacyConnection ignores a name clipped before its delimiter.
func legacyConnection(remainder, delimiter string) (name, suffix string) {
	name, suffix, found := strings.Cut(remainder, delimiter)
	if !found && strings.HasSuffix(remainder, "…") {
		return "", "…"
	}
	return name, suffix
}

func legacyPrefix(said, prefix string) bool {
	if head, clipped := strings.CutSuffix(said, "…"); clipped && len(head) >= 3 {
		return strings.HasPrefix(head, prefix) || strings.HasPrefix(prefix, head)
	}
	return strings.HasPrefix(said, prefix)
}
