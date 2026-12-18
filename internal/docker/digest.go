// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ContainerDigest is what a reader of the logs of containers Dockwell didn't
// make keeps of one in Docker's list (ADR 0141 slice 4a): no label, only
// whether one is Dockwell's own and its Compose project.
type ContainerDigest struct {
	ID, Name, Image string
	// Own says a label of Dockwell's own is on it; Project, Service and
	// Number are its Compose labels, as a container taken on reads them.
	Own                      bool
	Project, Service, Number string
	// Taken says the server took it on (ADR 0031).
	Taken bool
}

// ErrObjectTooBig is one container in Docker's list past the bound its reader
// gave, so the list isn't read on.
var ErrObjectTooBig = errors.New("a container in Docker's list is past the bound its reader takes")

// EachContainerDigest reads Docker's list one container at a time, each within
// perObject bytes of the list, and gives each its digest alone: nothing of a
// container's labels is kept past it. A container past the bound ends the list
// with ErrObjectTooBig, so a reader reads none rather than some.
func (c *Client) EachContainerDigest(ctx context.Context, perObject int64, each func(ContainerDigest) error) error {
	q, err := listQuery(nil)
	if err != nil {
		return err
	}
	path, err := c.versioned(ctx, "/containers/json")
	if err != nil {
		return err
	}
	res, err := c.send(ctx, http.MethodGet, path, q, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	defer discard(res.Body)
	taken, err := c.Adopted.Taken()
	if err != nil {
		return err
	}
	body := &perObjectReader{r: io.LimitReader(res.Body, maxInventoryBytes), left: perObject}
	dec := json.NewDecoder(body)
	read := func(err error) error {
		if body.over {
			return ErrObjectTooBig
		}
		return fmt.Errorf("can't read Docker's list of containers: %w", err)
	}
	if _, err := dec.Token(); err != nil {
		return read(err)
	}
	for dec.More() {
		body.left = perObject
		var s struct {
			ID     string      `json:"Id"`
			Names  []string    `json:"Names"`
			Image  string      `json:"Image"`
			Labels labelDigest `json:"Labels"`
		}
		if err := dec.Decode(&s); err != nil {
			return read(err)
		}
		d := ContainerDigest{ID: s.ID, Image: s.Image, Own: s.Labels.own, Project: s.Labels.project, Service: s.Labels.service, Number: s.Labels.number}
		if len(s.Names) > 0 {
			d.Name = strings.TrimPrefix(s.Names[0], "/")
		}
		if t, ok := taken[s.ID]; ok {
			// As ListContainers reads it: what it is now.
			l := asTaken(map[string]string{LabelProject: d.Project, LabelService: d.Service, LabelNumber: d.Number}, t, d.Name)
			d.Taken, d.Own = true, true
			d.Project, d.Service, d.Number = l[LabelProject], l[LabelService], l[LabelNumber]
		}
		if err := each(d); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return read(err)
	}
	return nil
}

// perObjectReader refuses to read past left bytes since its reader last set it:
// one container's share of the list, with the decoder's read-ahead in it.
type perObjectReader struct {
	r    io.Reader
	left int64
	over bool
}

func (p *perObjectReader) Read(b []byte) (int, error) {
	if p.left <= 0 {
		p.over = true
		return 0, ErrObjectTooBig
	}
	if int64(len(b)) > p.left {
		b = b[:p.left]
	}
	n, err := p.r.Read(b)
	p.left -= int64(n)
	return n, err
}

// labelDigest keeps of a container's labels whether one is Dockwell's own and
// its Compose project, and nothing else.
type labelDigest struct {
	own                      bool
	project, service, number string
}

func (l *labelDigest) UnmarshalJSON(b []byte) error {
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if _, err := dec.Token(); err != nil {
		return err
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
