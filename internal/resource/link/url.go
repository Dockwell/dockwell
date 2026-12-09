// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"regexp"
	"slices"
	"strings"
)

var (
	urlValuePlaceholder = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)\}`)
	urlScheme           = regexp.MustCompile(`(?i)^(?:jdbc:)?[a-z][a-z0-9+.-]*://`)
	pdoScheme           = regexp.MustCompile(`(?i)^(?:pgsql|mysql):`)
)

// URLHostNames are the names a URL template writes where its host goes: after
// the scheme and any user, before the port or the path. A user, password or
// database name that happens to hold the service's name isn't one (the re-check's
// R3).
func URLHostNames(text string) []string {
	text = strings.TrimSpace(text)
	start := len(urlScheme.FindString(text))
	scheme := strings.ToLower(text[:start])
	switch {
	case start != 0:
	case strings.Contains(text, "@tcp("):
		start = strings.LastIndex(text, "@tcp(") + len("@tcp(")
		end := strings.IndexByte(text[start:], ')')
		if end < 0 {
			return nil
		}
		return URLHostNames(text[start : start+end])
	case pdoScheme.MatchString(text) || strings.Contains(text, "="):
		// StackExchange.Redis puts the endpoint before its comma-separated
		// options. Once options start, none of their values can supply a host.
		if endpoint, options, ok := strings.Cut(text, ","); ok &&
			!strings.ContainsAny(endpoint, "= \t\r\n;/") && strings.Contains(options, "=") {
			return URLHostNames(endpoint)
		}
		var names []string
		for _, host := range connectionHosts(text) {
			for _, match := range urlValuePlaceholder.FindAllStringSubmatch(host, -1) {
				if !slices.Contains(names, match[1]) {
					names = append(names, match[1])
				}
			}
		}
		return names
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
	bracket, port := false, false
	for _, p := range host {
		switch {
		case p.char == ',' && !bracket:
			port = false
		case port:
			continue
		case p.name != "":
			if !slices.Contains(out, p.name) {
				out = append(out, p.name)
			}
		case p.char == '[':
			bracket = true
		case p.char == ']':
			bracket = false
		case p.char == ':' && !bracket:
			port = true
		}
	}
	if scheme == "postgres://" || scheme == "postgresql://" {
		// libpq also accepts its host in an explicit query parameter.
		beforeFragment, _, _ := strings.Cut(text, "#")
		_, query, _ := strings.Cut(beforeFragment, "?")
		for _, param := range strings.Split(query, "&") {
			key, value, _ := strings.Cut(param, "=")
			if key == "host" || key == "hostaddr" {
				for _, match := range urlValuePlaceholder.FindAllStringSubmatch(value, -1) {
					if !slices.Contains(out, match[1]) {
						out = append(out, match[1])
					}
				}
			}
		}
	}
	return out
}

// The DSN matchers consume quoted values whole so their contents can't supply
// another key. PDO MySQL also allows spaces within an unquoted value.
const (
	connectionKey = `([a-z][a-z0-9_]*(?:[ \t]+[a-z][a-z0-9_]*)*)[ \t]*=[ \t]*`
	quotedValue   = `'((?:[^'\\]|\\.)*)'|"((?:[^"\\]|\\.)*)"`
)

var (
	connectionParam = regexp.MustCompile(`(?i)(?:^|[;\s])` + connectionKey + `(?:` + quotedValue + `|([^;\s]*))`)
	mysqlPDOParam   = regexp.MustCompile(`(?i)(?:^|;)[ \t]*` + connectionKey + `(?:` + quotedValue + `|([^;]*))`)
)

func connectionHosts(text string) []string {
	text = strings.TrimSpace(text)
	prefix := pdoScheme.FindString(text)
	text = text[len(prefix):]
	param := connectionParam
	if strings.EqualFold(prefix, "mysql:") {
		param = mysqlPDOParam
	}
	var hosts []string
	for _, parts := range param.FindAllStringSubmatch(text, -1) {
		switch strings.ToLower(strings.Join(strings.Fields(parts[1]), " ")) {
		case "host", "hostaddr", "server", "data source":
			hosts = append(hosts, parts[2]+parts[3]+strings.TrimSpace(parts[4]))
		}
	}
	return hosts
}

// ConnectionHost returns a single explicit host in a PDO, libpq, or
// Connector/NET connection string.
func ConnectionHost(text string) string {
	if urlScheme.MatchString(strings.TrimSpace(text)) {
		return ""
	}
	hosts := connectionHosts(text)
	if len(hosts) != 1 || strings.ContainsAny(hosts[0], "${}/,") {
		return ""
	}
	return hosts[0]
}
