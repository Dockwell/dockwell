// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"

	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/ingress"
)

// The ingress's access log (ADR 0141 slice 4a): written only while a drain on
// this server sends it, to a file Caddy rolls at 10 MiB, two kept, and turned on
// and off through the admin API, with no restart of the ingress.

const (
	// accessLogName is the access log's file, in Caddy's data directory.
	accessLogName = "dockwell-access.log"
	// accessLogger is the logger's name in Caddy's config; Caddy names a
	// server's access logs http.log.access.<name>.
	accessLogger = "dockwell_access"
	// accessLogsPath is Caddy's loggers.
	accessLogsPath = "/config/logging/logs"
)

// upstreamStep puts the upstream that served a request in its access log line,
// as Caddy's access log doesn't say it. It's evaluated after the response, so it
// says the upstream reverse_proxy chose.
var upstreamStep = handler{Handler: "log_append", Key: "upstream", Value: "{http.reverse_proxy.upstream.hostport}"}

// written is a route as Caddy is given it: routeJSON, with the upstream step
// before a proxy's own. Reading a route back takes it out first (withoutUpstream),
// so a route written before it was is no hand edit.
func written(r ingress.Route) route {
	rt := routeJSON(r)
	if n := len(rt.Handle); n > 0 && rt.Handle[n-1].Handler == "reverse_proxy" {
		rt.Handle = append(rt.Handle[:n-1:n-1], upstreamStep, rt.Handle[n-1])
	}
	return rt
}

// withoutUpstream takes the upstream step out of a route Caddy has, wherever it
// is, and reports whether it was there.
func withoutUpstream(raw json.RawMessage) (json.RawMessage, bool) {
	if !bytes.Contains(raw, []byte(`"log_append"`)) {
		return raw, false
	}
	var top map[string]json.RawMessage
	var r struct {
		Handle []json.RawMessage `json:"handle"`
	}
	if json.Unmarshal(raw, &top) != nil || json.Unmarshal(raw, &r) != nil {
		return raw, false
	}
	want, err := json.Marshal(upstreamStep)
	if err != nil {
		return raw, false
	}
	kept := r.Handle[:0:0]
	for _, h := range r.Handle {
		if !sameJSON(h, want) {
			kept = append(kept, h)
		}
	}
	if len(kept) == len(r.Handle) {
		return raw, false
	}
	rest, err := json.Marshal(kept)
	if err != nil {
		return raw, false
	}
	top["handle"] = rest
	out, err := json.Marshal(top)
	if err != nil {
		return raw, false
	}
	return out, true
}

// AccessLogFile is where the access log is, on the server's side of the mounts.
func (c *Caddy) AccessLogFile() string { return filepath.Join(c.dataDir(), accessLogName) }

// accessLoggerConfig is the access log's logger: the file, rolled, with only what
// a drain reads of a request, and a setup link's key and a sign-in's code and
// state taken out of its address, as the default logger takes them out.
func (c *Caddy) accessLoggerConfig() map[string]any {
	return map[string]any{
		"writer": map[string]any{
			"output": "file", "filename": filepath.Join(c.Runtime.Paths().Data, accessLogName),
			"roll_size_mb": drain.AccessLogRoll, "roll_keep": drain.AccessLogKeep, "roll_gzip": false,
		},
		"encoder": map[string]any{
			"format": "filter", "wrap": map[string]any{"format": "json"},
			"fields": map[string]any{
				"request>uri": map[string]any{"filter": "query", "actions": []any{
					map[string]any{"type": "delete", "parameter": "key"},
					map[string]any{"type": "delete", "parameter": "code"},
					map[string]any{"type": "delete", "parameter": "state"},
				}},
				"request>headers": map[string]any{"filter": "delete"},
				"request>tls":     map[string]any{"filter": "delete"},
				"resp_headers":    map[string]any{"filter": "delete"},
			},
		},
		"level":   "INFO",
		"include": []string{"http.log.access." + accessLogger},
	}
}

// AccessLog turns the access log on or off, if it isn't so already: its logger,
// the default logger's leaving its lines out, and each of Dockwell's servers
// logging to it. It reads and writes those parts of the config alone, each
// read within AccessConfigRead, never the routes: a config change Caddy makes
// with no restart, which leaves every route and their generation as they are.
func (c *Caddy) AccessLog(ctx context.Context, on bool) error {
	logger := accessLogsPath + "/" + accessLogger
	want, err := json.Marshal(c.accessLoggerConfig())
	if err != nil {
		return err
	}
	ours, err := json.Marshal(map[string]any{"default_logger_name": accessLogger})
	if err != nil {
		return err
	}
	if on {
		// The logger first, as a server's access log goes to the default
		// logger while the one it names isn't there.
		have, err := c.readPart(ctx, logger)
		if err != nil {
			return err
		}
		if !sameJSON(have, want) {
			if _, _, err := c.call(ctx, http.MethodPost, logger, want, nil); err != nil {
				return fmt.Errorf("can't turn on Caddy's access log: %w", err)
			}
		}
		// The default logger leaves its lines out: checked on its own every
		// time, so an enable that stopped between the two parts is finished.
		if err := c.excludeFromDefault(ctx); err != nil {
			return err
		}
	}
	for _, name := range []string{serverName, httpServerName} {
		server := serversPath + "/" + name
		have, err := c.readPart(ctx, server+"/logs")
		if err != nil {
			return err
		}
		mine := loggedTo(have)
		switch {
		case on && !mine:
			// A server that isn't there, as the plain one may not be, refuses.
			if _, _, err := c.call(ctx, http.MethodPost, server+"/logs", ours, nil); err != nil && name == serverName {
				return fmt.Errorf("can't turn on Caddy's access log: %w", err)
			}
		case !on && mine:
			if _, _, err := c.call(ctx, http.MethodDelete, server+"/logs", nil, nil); err != nil {
				return fmt.Errorf("can't turn off Caddy's access log: %w", err)
			}
		}
	}
	if on {
		return nil
	}
	// A default logger Dockwell wrote in place of Caddy's implicit one goes,
	// as it was; one of anyone else's making stays.
	def, err := c.readPart(ctx, accessLogsPath+"/default")
	if err != nil {
		return err
	}
	if def != nil && sameJSON(def, implicitDefault()) {
		if _, _, err := c.call(ctx, http.MethodDelete, accessLogsPath+"/default", nil, nil); err != nil {
			return fmt.Errorf("can't turn off Caddy's access log: %w", err)
		}
	}
	if have, err := c.readPart(ctx, logger); err != nil || have == nil {
		return err
	}
	if _, _, err := c.call(ctx, http.MethodDelete, logger, nil, nil); err != nil {
		return fmt.Errorf("can't turn off Caddy's access log: %w", err)
	}
	return nil
}

// excludedFromDefault is what the default logger leaves out: the access log's
// lines, which go to their own file.
const excludedFromDefault = "http.log.access." + accessLogger

// implicitDefault is a default logger as Caddy's implicit one is, when its
// config names none: to stderr, with Caddy's default encoder and level, but
// for the access log's lines.
func implicitDefault() json.RawMessage {
	b, _ := json.Marshal(map[string]any{"writer": map[string]any{"output": "stderr"}, "exclude": []string{excludedFromDefault}})
	return b
}

// excludeFromDefault has the default logger leave the access log's lines out,
// read whole within AccessConfigRead. With none in the config, Caddy logs
// through an implicit one, to stderr: one like it is written, that leaves them
// out. A refusal is returned, so the next check finishes the job.
func (c *Caddy) excludeFromDefault(ctx context.Context) error {
	def, err := c.readPart(ctx, accessLogsPath+"/default")
	if err != nil {
		return err
	}
	var body []byte
	path := accessLogsPath + "/default"
	if def == nil {
		body = implicitDefault()
	} else {
		var have struct {
			Exclude []string `json:"exclude"`
		}
		if err := json.Unmarshal(def, &have); err != nil {
			return fmt.Errorf("can't read Caddy's default logger: %w", err)
		}
		if slices.Contains(have.Exclude, excludedFromDefault) {
			return nil
		}
		// Appended to an exclude list there is, or a list of its own.
		path += "/exclude"
		body, _ = json.Marshal(excludedFromDefault)
		if have.Exclude == nil {
			body, _ = json.Marshal([]string{excludedFromDefault})
		}
	}
	if _, _, err := c.call(ctx, http.MethodPost, path, body, nil); err != nil {
		return fmt.Errorf("can't keep the access log's lines out of Caddy's default log, so requests would be logged twice: %w", err)
	}
	return nil
}

// readPart reads one part of Caddy's config, at most AccessConfigRead of it, or
// nil when it isn't there.
func (c *Caddy) readPart(ctx context.Context, path string) (json.RawMessage, error) {
	b, _, err := c.callAtMost(ctx, http.MethodGet, path, drain.AccessConfigRead)
	var ae *adminError
	switch {
	case errors.As(err, &ae) && ae.Status < 500:
		return nil, nil
	case err != nil:
		return nil, err
	}
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil, nil
	}
	return b, nil
}

// loggedTo reports a server's logs that log its requests to the access log.
func loggedTo(raw json.RawMessage) bool {
	var logs struct {
		Name string `json:"default_logger_name"`
	}
	return raw != nil && json.Unmarshal(raw, &logs) == nil && logs.Name == accessLogger
}
