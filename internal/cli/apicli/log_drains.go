// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"errors"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
)

func (rnr *runner) prepareLogDrain(cmd *cobra.Command, edit *v.Edit, verb, env string) error {
	ctx := cmd.Context()
	if err := rnr.connect(ctx); err != nil {
		return err
	}
	d := edit.GetSpec().GetDrain()
	if verb != "create" {
		c := rnr.client
		list, err := dockwellv1connect.NewDrainServiceClient(c.HTTP, c.URL, c.options()...).ListDrains(ctx, connect.NewRequest(&v.ListDrainsRequest{}))
		if err != nil {
			return rnr.explain(err)
		}
		var match *v.DrainInfo
		for _, row := range list.Msg.GetDrains() {
			if row.GetName() != edit.GetResource().GetName() && row.GetId() != edit.GetResource().GetName() {
				continue
			}
			scope := edit.GetResource().GetScope()
			if scope != "" && scope != row.GetScope() && (len(row.GetSpec().GetAllow()) == 0 || row.GetSpec().GetAllow()[0].GetProjectName() != scope) {
				continue
			}
			if match != nil {
				return usage(errors.New("more than one project has this drain. Choose a project with --project"))
			}
			match = row
		}
		if match == nil {
			return usage(errors.New("no log drain matches. Run dockwell drains list to check the name and project"))
		}
		edit.Resource.Name, edit.Resource.Scope, edit.BaseRevision = match.GetName(), match.GetScope(), match.GetRevision()
		current := match.GetSpec()
		if verb == "pause" || verb == "resume" {
			current.Paused = verb == "pause"
		} else {
			flags := cmd.Flags()
			if flags.Changed("send") {
				current.Sources = d.GetSources()
			}
			if flags.Changed("allow") {
				current.Allow = d.GetAllow()
			}
			if flags.Changed("connection") {
				current.Connection = d.GetConnection()
			}
			if flags.Changed("pace") {
				current.Pace = d.GetPace()
			}
			if flags.Changed("min-level") {
				current.MinLevel = d.GetMinLevel()
			}
			if flags.Changed("private-destination") {
				current.PrivateDestination = d.GetPrivateDestination()
			}
			if flags.Changed("paused") {
				current.Paused = d.GetPaused()
			}
			// A server's own sources: the servers they're read on, by a
			// selector or named, and the access log's options.
			if flags.Changed("server-selector") || flags.Changed("servers") {
				current.ServerSelector, current.Servers = d.GetServerSelector(), d.GetServers()
			}
			if flags.Changed("query-strings") {
				current.QueryStrings = d.GetQueryStrings()
			}
			if flags.Changed("client-addresses") {
				current.ClientAddresses = d.GetClientAddresses()
			}
		}
		d = current
		edit.Spec = &r.Spec{Kind: &r.Spec_Drain{Drain: d}}
	}
	if env == "" {
		return nil
	}
	d.Allow = nil
	req := &v.ListServicesRequest{Project: edit.GetResource().GetScope(), Environment: env, PageSize: 1000}
	for {
		res, err := rnr.client.Services().ListServices(ctx, connect.NewRequest(req))
		if err != nil {
			return rnr.explain(err)
		}
		for _, s := range res.Msg.GetServices() {
			d.Allow = append(d.Allow, &r.DrainAllow{Environment: s.GetResource().GetScope(), Service: s.GetId()})
		}
		req.PageToken = res.Msg.GetNextPageToken()
		if req.GetPageToken() == "" {
			return nil
		}
	}
}
