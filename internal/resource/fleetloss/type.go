// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetloss defines the install's pool-level loss recovery policy.
package fleetloss

import (
	"errors"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// Kind names the install's fleet recovery resource.
const Kind resource.Kind = "fleet.loss"

// Name is the single fleet loss policy's resource name.
const Name = "pools"

// MinBound is the smallest allowed loss window in seconds.
const MinBound = 120

// Type registers the pool-level recovery policy for review and revision.
type Type struct{}

// Kind returns the resource kind.
func (Type) Kind() resource.Kind { return Kind }

// IDPrefix prefixes policy resource IDs.
func (Type) IDPrefix() string { return "loss" }

// Level places the policy at install scope.
func (Type) Level() resource.Level { return resource.LevelOrganization }

// New allocates an empty policy for decoding.
func (Type) New() proto.Message { return &spec.FleetLossPolicy{} }

// CheckName accepts the singleton fleet policy name.
func (Type) CheckName(name string) error {
	if name != Name {
		return errors.New("the fleet has one set of loss policies, named pools")
	}
	return nil
}

// Validate checks the named pools and loss windows.
func (Type) Validate(m proto.Message) error {
	p, ok := m.(*spec.FleetLossPolicy)
	if !ok {
		return errors.New("expected loss policies for the fleet's pools")
	}
	for pool, bound := range p.GetPools() {
		if pool == "" || bound < MinBound {
			return errors.New("choose a pool and allow at least 2 min before replacing replicas")
		}
		if err := resource.CheckLabels(map[string]string{"pool": pool}); err != nil {
			return err
		}
	}
	return nil
}
