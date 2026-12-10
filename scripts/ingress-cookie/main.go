// SPDX-License-Identifier: AGPL-3.0-only

// ingress-cookie makes a session for the synthetic visitor in docker-e2e.
package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/agent/signin"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
)

func main() {
	log.SetFlags(0)
	if os.Getenv("DOCKWELL_TEST") != "1" || len(os.Args) != 4 {
		log.Fatal("usage: DOCKWELL_TEST=1 ingress-cookie <test data dir> <environment ID> <route name>")
	}
	dir := datadir.Dir{Root: os.Args[1]}
	ref := resource.Ref{Kind: "route", Scope: os.Args[2], Name: os.Args[3]}
	if err := printCookie(dir, ref); err != nil {
		log.Fatal(err)
	}
}

func printCookie(dir datadir.Dir, ref resource.Ref) error {
	id, err := enroll.Load(dir.Agent())
	if err != nil {
		return err
	}
	saved, err := desired.Open(dir.Agent(), id.ServerID, nil)
	if err != nil {
		return err
	}
	// The Docker project uses the lowercased environment ID.
	refs := saved.Refs()
	i := slices.IndexFunc(refs, func(candidate resource.Ref) bool {
		return candidate.Kind == ref.Kind && ingress.RouteID(candidate) == ingress.RouteID(ref)
	})
	if i < 0 {
		return errors.New("the agent has no record of the test route")
	}
	record, ok, err := saved.Read(refs[i])
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("the agent has no record of the test route")
	}
	spec := &resourcev1.Route{}
	if err := proto.Unmarshal(record.Spec, spec); err != nil {
		return err
	}
	policy := spec.GetAccess().GetSignIn()
	if policy == nil {
		return errors.New("the test route has no sign-in policy")
	}
	keep := &signin.Keep{Dir: filepath.Join(dir.Agent(), "signin-keys")}
	routeID := ingress.RouteID(ref)
	if err := keep.Restore(routeID, spec.GetDomain(), spec.GetPath(), policy); err != nil {
		return err
	}
	route, _ := keep.Route(routeID)
	now := time.Now()
	value, err := signin.SealSession(route.Key, signin.Session{
		Route: routeID, Email: "mira@example.com", Subject: "docker-e2e",
		Generation: route.Generation, Made: now, Ends: now.Add(time.Hour),
	})
	if err != nil {
		return err
	}
	name, _ := signin.Names(routeID)
	fmt.Printf("%s=%s\n", name, value)
	return nil
}
