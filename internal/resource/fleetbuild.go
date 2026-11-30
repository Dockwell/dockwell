// SPDX-License-Identifier: AGPL-3.0-only

package resource

import "errors"

// ErrBuildRegistryLogin reports an unavailable project build registry login.
var ErrBuildRegistryLogin = errors.New("the project's build registry login is unavailable or changed, so the image cannot be transferred. Check the login and review the deploy again")

// FleetBuild is the reviewed source and delivery of one app's built image.
type FleetBuild struct {
	Ref                                               Ref
	Server, Name, Reason                              string
	Image                                             string
	Build                                             *BuildPlan `json:",omitempty"`
	BuildLogins, BuildLoginVersions                   []string   `json:",omitempty"`
	RegistryReference, RegistryLogin, RegistryVersion string     `json:",omitempty"`
	// ImageID pins a retained historical image. Holders already have that image.
	ImageID          string             `json:",omitempty"`
	Holders          []FleetBuildTarget `json:",omitempty"`
	Targets          []FleetBuildTarget `json:",omitempty"`
	Publication      string             `json:"-"`
	RequireStateless bool               `json:",omitempty"`
}

// FleetBuildTarget is a reviewed destination server.
type FleetBuildTarget struct {
	Server, Name string
}

// FleetImage identifies a verified manifest and its temporary publication.
type FleetImage struct {
	Digest, Publication string
	Port                uint32
}

// BuildTransfer records delivery status for a server in an applying change.
type BuildTransfer struct {
	Server, Name, State, Digest string
}
