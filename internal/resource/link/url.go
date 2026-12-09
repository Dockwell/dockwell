// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"regexp"
	"slices"
	"strings"
)

var urlValuePlaceholder = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)\}`)

// URLHostNames are the names a URL template writes where its host goes: after
// the scheme and any user, before the port or the path. A user, password or
// database name that happens to hold the service's name isn't one (the re-check's
// R3).
func URLHostNames(text string) []string {
	start := 0
	switch {
	case strings.Contains(text, "://"):
		start = strings.Index(text, "://") + 3
	case strings.Contains(text, "@tcp("):
		start = strings.LastIndex(text, "@tcp(") + len("@tcp(")
		end := strings.IndexByte(text[start:], ')')
		if end < 0 {
			return nil
		}
		return URLHostNames(text[start : start+end])
	case hostParam.MatchString(text):
		return hostParams(text, nil)
	case strings.ContainsAny(text, " \t\r\n="):
		return nil
	}
	// The authority runs to the path, query or fragment; a name is whole.
	type piece struct {
		name string // a ${NAME}, or "" for one character of text
		char byte
	}
	var authority []piece
	for i := start; i < len(text); {
		switch {
		case strings.HasPrefix(text[i:], "$$"):
			authority = append(authority, piece{char: '$'})
			i += 2
			continue
		case strings.HasPrefix(text[i:], "${"):
			end := strings.IndexByte(text[i:], '}')
			if end < 0 {
				i = len(text)
				continue
			}
			authority = append(authority, piece{name: text[i+2 : i+end]})
			i += end + 1
			continue
		case text[i] == '/' || text[i] == '?' || text[i] == '#':
			i = len(text)
			continue
		}
		authority = append(authority, piece{char: text[i]})
		i++
	}
	// The host is after the last @, and before a port's colon outside brackets.
	host := authority
	for i := len(authority) - 1; i >= 0; i-- {
		if authority[i].name == "" && authority[i].char == '@' {
			host = authority[i+1:]
			break
		}
	}
	var out []string
	bracket := false
	for _, p := range host {
		switch {
		case p.name != "":
			if !slices.Contains(out, p.name) {
				out = append(out, p.name)
			}
		case p.char == '[':
			bracket = true
		case p.char == ']':
			bracket = false
		case p.char == ':' && !bracket:
			return append(out, hostParams(text, out)...)
		}
	}
	return append(out, hostParams(text, out)...)
}

// hostParam is libpq's host or hostaddr, as a URL's parameter or a connection
// string's key, with its value up to the next & or space.
var hostParam = regexp.MustCompile(`(?i)(?:^|[?&;\s])(?:host|hostaddr|server)\s*=\s*(?:['"]([^'"]*)['"]|([^&;\s]*))`)

// hostParams are the names a host= or hostaddr= parameter writes, as
// postgresql:///app?host=${DB_HOST} does, but those in have.
func hostParams(text string, have []string) []string {
	var out []string
	for _, m := range hostParam.FindAllStringSubmatch(text, -1) {
		for _, n := range urlValuePlaceholder.FindAllStringSubmatch(m[1]+m[2], -1) {
			if !slices.Contains(have, n[1]) && !slices.Contains(out, n[1]) {
				out = append(out, n[1])
			}
		}
	}
	return out
}
