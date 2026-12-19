// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ContainerDigest is all a log drain takes from one Docker summary.
// Name is the container's own name, without any link aliases.
type ContainerDigest struct {
	ID, Name, State          string
	Project, Service, Number string
	Own, Taken, Rebuilt      bool
}

// ErrObjectTooBig means a container summary exceeded the reader's reservation.
var ErrObjectTooBig = errors.New("a Docker container summary exceeds the drain limit")

// EachContainerDigest visits every container, stopped ones included. Only
// a complete array is evidence that a container is gone.
func (c *Client) EachContainerDigest(ctx context.Context, limit int64, each func(ContainerDigest) error) (int, error) {
	q, err := listQuery(nil)
	if err != nil {
		return 0, err
	}
	path, err := c.versioned(ctx, "/containers/json")
	if err != nil {
		return 0, err
	}
	res, err := c.send(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	taken, err := c.Adopted.taken()
	if err != nil {
		return 0, err
	}
	return readDigests(res.Body, limit, func(d ContainerDigest) error {
		if t, ok := taken[d.ID]; ok {
			d.Own, d.Taken = true, true
			d.Rebuilt = t.Released && t.Rebuilt
			if !t.Released {
				d.Project, d.Service, d.Number = t.Project, t.Service, "1"
			}
		}
		return each(d)
	})
}

// readDigests returns the number of oversized summaries skipped. A JSON
// decoder buffers an entire value before decoding it. Frame one object at
// a time instead, discarding bytes past the limit through its closing brace.
// A skipped object always makes the inventory incomplete for pruning.
func readDigests(r io.Reader, limit int64, each func(ContainerDigest) error) (int, error) {
	body := &io.LimitedReader{R: r, N: maxInventoryBytes}
	in := bufio.NewReader(body)
	next := func() (byte, error) {
		for {
			c, err := in.ReadByte()
			if err != nil || c != ' ' && c != '\n' && c != '\t' && c != '\r' {
				return c, err
			}
		}
	}
	invalid := errors.New("invalid Docker container list")
	if c, err := next(); err != nil || c != '[' || limit < 1 {
		return 0, invalid
	}
	buf := make([]byte, limit)
	skipped := 0
	c, err := next()
	if c != ']' {
		for {
			if err != nil || c != '{' {
				return skipped, invalid
			}
			buf[0] = '{'
			n, depth := 1, 1
			quoted, escaped := false, false
			for depth > 0 {
				c, err = in.ReadByte()
				if err != nil {
					return skipped, fmt.Errorf("incomplete Docker container summary: %w", err)
				}
				if n < len(buf) {
					buf[n] = c
				}
				n++
				switch {
				case escaped:
					escaped = false
				case quoted && c == '\\':
					escaped = true
				case c == '"':
					quoted = !quoted
				case !quoted && c == '{':
					depth++
				case !quoted && c == '}':
					depth--
				}
			}
			if n > len(buf) {
				skipped++
			} else if err := decodeDigest(buf[:n], each); err != nil {
				return skipped, err
			}
			c, err = next()
			if c == ']' {
				break
			}
			if err != nil || c != ',' {
				return skipped, invalid
			}
			c, err = next()
		}
	}
	if _, err := next(); !errors.Is(err, io.EOF) || body.N == 0 {
		return skipped, invalid
	}
	return skipped, nil
}

func decodeDigest(raw []byte, each func(ContainerDigest) error) error {
	var s struct {
		ID     string `json:"Id"`
		Names  digestName
		State  string
		Labels digestLabels
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if !IsFullID(s.ID) || len(s.Names) > 256 {
		return errors.New("invalid Docker container summary")
	}
	return each(ContainerDigest{ID: s.ID, Name: string(s.Names), State: s.State, Project: s.Labels.project, Service: s.Labels.service, Number: s.Labels.number, Own: s.Labels.own})
}

type digestName string

func (n *digestName) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return err
	}
	if tok != json.Delim('[') {
		return errors.New("invalid Docker container names")
	}
	for dec.More() {
		var name string
		if err := dec.Decode(&name); err != nil {
			return err
		}
		if *n == "" && plainSummaryName([]string{name}) != "" {
			*n = digestName(strings.TrimPrefix(name, "/"))
		}
	}
	return nil
}

type digestLabels struct {
	own                      bool
	project, service, number string
}

func (l *digestLabels) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil || tok == nil {
		return err
	}
	if tok != json.Delim('{') {
		return errors.New("invalid Docker container labels")
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := k.(string)
		var value string
		if err := dec.Decode(&value); err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(key, OwnPrefix):
			l.own = true
		case key == LabelProject:
			l.project = value
		case key == LabelService:
			l.service = value
		case key == LabelNumber:
			l.number = value
		}
	}
	return nil
}
