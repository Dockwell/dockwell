// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"connectrpc.com/connect"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

// NeedServerNote is a plan note's reason for where a need met new runs, beside an
// app placed on several servers (ADR 0134). Its names are the database's service,
// its server, the app, the app's other servers, and why: "picked", or "load" with
// the server's free memory in bytes ("" where unknown), free memory and free CPU
// in percent, or "unknown" where no server's load is known yet, with "fewest"
// where the server runs the fewest services, or "name" where they run as many.
const NeedServerNote = "catalog_need_server"

// FirstOf is where the scheduler gives a new replica of a service first, among
// the servers named, with why (revision.Engine.FirstOf).
type FirstOf func(ctx context.Context, service string, architectures, among []string) (revision.FirstChoice, error)

// FirstOfWith has an install that meets a need new beside an app on several
// servers run its database where first answers (ADR 0134). Nil runs it on the first
// server named.
func (h *Handler) FirstOfWith(first FirstOf) { h.firstOf = first }

// newNeedsOn says where each database an install makes beside an app placed on
// several servers runs (ADR 0134): on the server picked for its need, or else the
// one the scheduler ranks first, by its service's name in the file, with a note
// for each that says why. The app's other servers reach it by its private name,
// which the plan gives its link (revision.withLinksApart). On one server, nothing
// moves.
func (h *Handler) newNeedsOn(ctx context.Context, entry *catalogv1.Entry, needed *catalog.Needed, picked map[string]string, servers []string) (map[string][]string, []revision.Note, error) {
	news := map[string]string{} // need → its service in the file
	for _, name := range slices.Sorted(maps.Keys(needed.Links)) {
		l := needed.Links[name]
		if l.GetMeetsEnvironment() == "" && l.GetService() != "" && l.GetConnection() == "" {
			news[name] = l.GetService()
		}
	}
	names := map[string]string{}
	if len(picked) > 0 || len(servers) > 1 && len(news) > 0 {
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			all, err := tx.ListServers(ctx)
			for i := range all {
				names[all[i].ID] = all[i].Name
			}
			return err
		}); err != nil {
			return nil, nil, h.internal(ctx, err)
		}
	}
	name := func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		return id
	}
	for _, need := range slices.Sorted(maps.Keys(picked)) {
		if _, ok := news[need]; !ok {
			return nil, nil, authapi.ReasonError(connect.CodeInvalidArgument,
				fmt.Errorf("%s's need %s isn't met by a database the install makes, so it runs where that database does. Leave it out of need_servers", entry.GetName(), need), "invalid")
		}
		if !slices.Contains(servers, picked[need]) {
			return nil, nil, authapi.ReasonError(connect.CodeInvalidArgument,
				fmt.Errorf("%s's need %s is to run on %s, which %s isn't placed on. Pick one of the servers it runs on", entry.GetName(), need, name(picked[need]), entry.GetName()), "invalid")
		}
	}
	if len(servers) < 2 || len(news) == 0 {
		return nil, nil, nil
	}
	placed := map[string][]string{}
	var notes []revision.Note
	for _, need := range slices.Sorted(maps.Keys(news)) {
		svc := news[need]
		if _, done := placed[svc]; done {
			continue
		}
		on, why, args := picked[need], "picked", []string(nil)
		if on == "" {
			c, err := h.rank(ctx, svc, entry.GetArchitectures(), servers)
			if err != nil {
				return nil, nil, err
			}
			on = c.Server
			why, args = "unknown", []string{"name"}
			switch {
			case len(c.Args) >= 6 && c.Args[2] == "known":
				why, args = "load", c.Args[3:6]
			case c.FewestServices:
				args = []string{"fewest"}
			}
		}
		placed[svc] = []string{on}
		others := slices.DeleteFunc(slices.Clone(servers), func(s string) bool { return s == on })
		otherNames := make([]string, 0, len(others))
		for _, s := range others {
			otherNames = append(otherNames, name(s))
		}
		app, where := entry.GetName(), human.List(otherNames)
		message := needServerWords(svc, name(on), app, where, why, args)
		notes = append(notes, revision.Note{
			Reason: NeedServerNote, Message: message,
			Names: append([]string{svc, name(on), app, where, why}, args...),
		})
	}
	return placed, notes, nil
}

// rank is the server the scheduler gives a new replica of service first, among
// servers, or the first of them where this control plane has no scheduler.
func (h *Handler) rank(ctx context.Context, service string, architectures, servers []string) (revision.FirstChoice, error) {
	if h.firstOf == nil {
		return revision.FirstChoice{Choice: scheduler.Choice{Server: servers[0]}}, nil
	}
	c, err := h.firstOf(ctx, service, architectures, servers)
	if errors.Is(err, revision.ErrInvalid) {
		return c, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s can't run on any of the servers the app is placed on: %w", service, err), "no_server")
	}
	if err != nil {
		return c, h.internal(ctx, err)
	}
	return c, nil
}

// loadWords say a server's load from the scheduler's args: its free memory in
// bytes, or "", then free memory and free CPU in percent.
func loadWords(args []string) string {
	memory, cpu := args[1]+"%", args[2]+"%"
	if bytes, err := strconv.ParseInt(args[0], 10, 64); err == nil && bytes > 0 {
		return fmt.Sprintf("%s (%s), and %s CPU free", human.Size(bytes), memory, cpu)
	}
	return fmt.Sprintf("%s, and %s CPU free", memory, cpu)
}

// needServerWords say where a need met new runs, and why, as NeedServerNote's
// message: why is "picked", "load" with its args, or "unknown" with "fewest" or
// "name".
func needServerWords(svc, on, app, others, why string, args []string) string {
	var message string
	switch {
	case why == "load":
		message = fmt.Sprintf("%s runs on %s alone: the most free memory of %s's servers, %s", svc, on, app, loadWords(args))
	case why == "unknown" && len(args) > 0 && args[0] == "fewest":
		message = fmt.Sprintf("%s runs on %s alone: no server of %s's has said its load yet, so it takes the one running the fewest services", svc, on, app)
	case why == "unknown":
		message = fmt.Sprintf("%s runs on %s alone: no server of %s's has said its load yet, so it takes the first by name", svc, on, app)
	default:
		message = fmt.Sprintf("%s runs on %s alone, as picked", svc, on)
	}
	return message + fmt.Sprintf(". %s on %s reaches it by its private name", app, others)
}
