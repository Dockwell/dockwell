// SPDX-License-Identifier: AGPL-3.0-only

// Package syslog writes RFC 5424 records framed by octet counting, as RFC 5425
// sends them over TLS, straight into a drain's reserved batch (ADR 0141
// section 7).
package syslog

import (
	"strconv"
	"time"
	"unicode/utf8"
)

// MaxMessage is the most octets a record holds, its header and structured
// data included: the size RFC 5425 says every receiver takes. A longer line
// is cut to fit.
const MaxMessage = 8192

// MaxFrame is a record with its octet count and the space after it.
const MaxFrame = MaxMessage + 5

// Enterprise is the private enterprise number of Dockwell's structured data:
// 32473, the one RFC 5612 keeps for examples, until Dockwell has its own (ADR
// 0141's open question).
const Enterprise = "32473"

// severity is RFC 5424's severity for a level.
func severity(level string) int {
	switch level {
	case "trace", "debug":
		return 7
	case "warn":
		return 4
	case "error":
		return 3
	case "fatal":
		return 2
	}
	return 6
}

// facility is user-level messages.
const facility = 1

// Record is what one line says, as RFC 5424 has it.
type Record struct {
	// At is in Unix nanoseconds.
	At                         int64
	Level, Host, App, Source   string
	Project, Environment, Name string
	Replica, UID, Check        string
	// Token is a provider's own structured data element, such as Better
	// Stack's logtail@11993 with source_token, sent first when set.
	TokenElement, TokenParam, Token string
}

// Append writes one framed record: "<length> <PRI>1 TIMESTAMP HOSTNAME
// APP-NAME - MSGID [SD] MSG". It cuts the message so the record is at most
// MaxMessage octets, on a character boundary, and says whether it did.
func Append(dst []byte, r *Record, text string) ([]byte, bool) {
	mark := len(dst)
	// Room for the length, written once the record is: at most four digits.
	dst = append(dst, 0, 0, 0, 0, 0)
	body := len(dst)
	dst = append(dst, '<')
	dst = strconv.AppendInt(dst, int64(facility*8+severity(r.Level)), 10)
	dst = append(dst, '>', '1', ' ')
	dst = time.Unix(0, r.At).UTC().AppendFormat(dst, "2006-01-02T15:04:05.000000Z07:00")
	dst = append(dst, ' ')
	dst = name(dst, r.Host, 255)
	dst = append(dst, ' ')
	dst = name(dst, r.App, 48)
	dst = append(dst, ' ', '-', ' ')
	dst = name(dst, r.Source, 32)
	dst = append(dst, ' ')
	// A token goes only with both its names: without them the element would
	// be `[ ="…"]`, which RFC 5424 refuses.
	if r.Token != "" && r.TokenElement != "" && r.TokenParam != "" {
		dst = append(dst, '[')
		dst = append(dst, r.TokenElement...)
		dst = append(dst, ' ')
		dst = param(dst, r.TokenParam, r.Token)
		dst = append(dst, ']')
	}
	dst = append(dst, "[dockwell@"+Enterprise...)
	for _, p := range [...][2]string{{"project", r.Project}, {"environment", r.Environment}, {"replica", r.Replica}, {"uid", r.UID}, {"check", r.Check}} {
		if p[1] != "" {
			dst = append(dst, ' ')
			dst = param(dst, p[0], p[1])
		}
	}
	dst = append(dst, ']')
	cut := false
	if text != "" {
		dst = append(dst, ' ')
		room := MaxMessage - (len(dst) - body)
		if len(text) > room {
			text, cut = text[:max(room, 0)], true
			for text != "" {
				if c, size := utf8.DecodeLastRuneInString(text); c != utf8.RuneError || size != 1 {
					break
				}
				text = text[:len(text)-1]
			}
		}
		dst = append(dst, text...)
	}
	if len(dst)-body > MaxMessage {
		// Only a header longer than a record, which the connection's checks
		// and the cuts above keep from happening.
		return dst[:mark], true
	}
	n := strconv.AppendInt(dst[mark:mark], int64(len(dst)-body), 10)
	n = append(n, ' ')
	copy(dst[mark+len(n):], dst[body:])
	return dst[:len(dst)-(body-mark-len(n))], cut
}

// Size bounds what Append writes for a record and its text: its header and
// structured data as Append caps them, each value escaped at most twice its
// length, and the text, never past MaxFrame.
func Size(r *Record, text string) int {
	n := 96 + min(len(r.Host), 255) + min(len(r.App), 48) + min(len(r.Source), 32) + len(r.TokenElement) + len(r.TokenParam)
	for _, v := range [...]string{r.Token, r.Project, r.Environment, r.Replica, r.UID, r.Check} {
		n += 16 + 2*min(len(v), 256)
	}
	return min(n+len(text), MaxFrame)
}

// name writes a header field: printable US-ASCII, at most n octets, "-" when
// empty. Anything else becomes an underscore.
func name(dst []byte, s string, n int) []byte {
	if s == "" {
		return append(dst, '-')
	}
	for i := range min(len(s), n) {
		c := s[i]
		if c < 33 || c > 126 {
			c = '_'
		}
		dst = append(dst, c)
	}
	return dst
}

// param writes name="value", escaping the quote, backslash and closing
// bracket as RFC 5424 asks, at most 256 octets of the value.
func param(dst []byte, key, value string) []byte {
	dst = append(dst, key...)
	dst = append(dst, '=', '"')
	for i := range min(len(value), 256) {
		c := value[i]
		if c == '"' || c == '\\' || c == ']' {
			dst = append(dst, '\\')
		}
		dst = append(dst, c)
	}
	return append(dst, '"')
}
