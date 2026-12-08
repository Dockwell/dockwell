// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
)

// EndpointEvent is a container joining or leaving a network, or going.
type EndpointEvent struct {
	// Action is "connect" or "disconnect" for a network, "die" or "destroy" for a
	// container.
	Action string
	// Container is the container's ID, and Network the network's, for "connect"
	// and "disconnect".
	Container, Network string
}

// EndpointEvents streams containers joining and leaving networks, and going, until
// ctx ends or Docker closes the stream, as when it restarts. opened is called once
// Docker has taken the request, so a caller that reads what's there after it misses
// nothing. It decodes no labels or other attributes but the container's ID.
func (c *Client) EndpointEvents(ctx context.Context, opened func(), changed func(EndpointEvent)) error {
	p, err := c.versioned(ctx, "/events")
	if err != nil {
		return err
	}
	q := url.Values{"filters": {`{"type":["network","container"],"event":["connect","disconnect","die","destroy"]}`}}
	res, err := c.send(ctx, http.MethodGet, p, q, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	opened()
	d := json.NewDecoder(res.Body)
	for {
		var event struct {
			Type, Action string
			Actor        struct {
				ID         string
				Attributes struct {
					Container string `json:"container"`
				}
			}
		}
		if err := d.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch {
		case event.Type == "network" && (event.Action == "connect" || event.Action == "disconnect"):
			changed(EndpointEvent{Action: event.Action, Container: event.Actor.Attributes.Container, Network: event.Actor.ID})
		case event.Type == "container" && (event.Action == "die" || event.Action == "destroy"):
			changed(EndpointEvent{Action: event.Action, Container: event.Actor.ID})
		}
	}
}
