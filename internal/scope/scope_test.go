// SPDX-License-Identifier: AGPL-3.0-only

package scope

import (
	"errors"
	"slices"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func defaults() Tree {
	return Tree{Projects: []Project{{ID: "prj_1", Name: "default", Environments: []Environment{{ID: "env_1", Name: "production", Project: "prj_1"}}}}}
}

func TestOneOfEachShowsNothingAndNeedsNoNames(t *testing.T) {
	tr := defaults()
	if s := tr.Shown(""); s != (Shown{}) {
		t.Errorf("Shown = %+v, want nothing", s)
	}
	for _, args := range [][2]string{{"", ""}, {"default", ""}, {"", "production"}, {"prj_1", "env_1"}, {"", "env_1"}} {
		p, e, err := tr.Resolve(args[0], args[1])
		if err != nil || p.ID != "prj_1" || e.ID != "env_1" {
			t.Errorf("Resolve(%q, %q) = %s, %s, %v", args[0], args[1], p.ID, e.ID, err)
		}
	}
}

func TestALevelShowsOnceItOffersAChoice(t *testing.T) {
	tr := defaults()
	tr.Projects[0].Environments = append(tr.Projects[0].Environments, Environment{ID: "env_2", Name: "staging", Project: "prj_1"})
	tr.Projects = append(tr.Projects, Project{ID: "prj_2", Name: "shop", Environments: []Environment{{ID: "env_3", Name: "production", Project: "prj_2"}}})

	if s := tr.Shown(""); !s.Project || !s.Environment || s.Organization {
		t.Errorf("across projects = %+v, want project and environment", s)
	}
	if s := tr.Shown("shop"); !s.Project || s.Environment {
		t.Errorf("in shop, which has one environment = %+v, want project only", s)
	}
	if s := tr.Shown("prj_1"); !s.Environment {
		t.Errorf("in default, which has two = %+v, want the environment", s)
	}

	var choose *ChoiceError
	if _, _, err := tr.Resolve("", "production"); !errors.As(err, &choose) || choose.Level != ProjectKind ||
		err.Error() != "this organization has 2 projects, default and shop, so say which one you mean" {
		t.Errorf("no project = %v", err)
	}
	if _, _, err := tr.Resolve("default", ""); !errors.As(err, &choose) || !slices.Equal(choose.Options, []string{"production", "staging"}) ||
		err.Error() != "project default has 2 environments, production and staging, so say which one you mean" {
		t.Errorf("no environment = %v", err)
	}
	if _, e, err := tr.Resolve("shop", ""); err != nil || e.ID != "env_3" {
		t.Errorf("shop has one environment, so it needs no name: %+v, %v", e, err)
	}
	if _, e, err := tr.Resolve("", "env_2"); err != nil || e.Name != "staging" {
		t.Errorf("an environment's ID needs no project: %+v, %v", e, err)
	}
	for _, args := range [][2]string{{"nope", ""}, {"default", "nope"}, {"shop", "env_2"}, {"", "env_9"}} {
		if _, _, err := tr.Resolve(args[0], args[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("Resolve(%q, %q) = %v, want ErrNotFound", args[0], args[1], err)
		}
	}
}

func TestNamesFitURLs(t *testing.T) {
	for name, ok := range map[string]bool{"staging": true, "eu-west-2": true, "p": true, "": false, "Staging": false, "2nd": false, "a b": false, "trailing-": false} {
		if err := (EnvironmentType{}).CheckName(name); (err == nil) != ok {
			t.Errorf("CheckName(%q) = %v", name, err)
		}
	}
}

// A backup is named by what it belongs to, as the panel names it (#1206 audit, C1).
func TestAnEnvironmentsOwnerIsItsProject(t *testing.T) {
	tree := Tree{Projects: []Project{
		{ID: "prj_d", Name: DefaultProject, Environments: []Environment{{ID: "env_d", Name: "production"}}},
		{ID: "prj_s", Name: "shop-data", Environments: []Environment{{ID: "env_s", Name: "production"}}},
		{ID: "prj_w", Name: "web", Environments: []Environment{{ID: "env_wp", Name: "production"}, {ID: "env_ws", Name: "staging"}}},
	}}
	for env, want := range map[string]string{"env_d": "", "env_s": "shop-data", "env_ws": "web / staging", "env_gone": ""} {
		if got := tree.Owner(env); got != want {
			t.Errorf("Owner(%s) = %q, want %q", env, got, want)
		}
	}
	// The default project's environments are named once it has more than one, so two
	// volumes called web-data never read the same (the re-check's N2).
	tree.Projects[0].Environments = append(tree.Projects[0].Environments, Environment{ID: "env_dst", Name: "staging"})
	for env, want := range map[string]string{"env_d": "production", "env_dst": "staging"} {
		if got := Owned(tree.Owner(env), "web-data"); got != want+" · web-data" {
			t.Errorf("with two environments in the default project, %s's web-data is %q", env, got)
		}
	}
	if got := Owned("shop-data", "data"); got != "shop-data · data" {
		t.Errorf("Owned = %q", got)
	}
	if got := Owned("", "data"); got != "data" {
		t.Errorf("with no owner, Owned = %q", got)
	}
}

func TestPreviewSleepAfterBounds(t *testing.T) {
	for idle, allowed := range map[string]bool{"": true, "off": true, "10m": true, "1h30m": true, "24h": true, "9m59s": false, "24h1s": false, "never": false} {
		env := &resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{SleepAfter: idle}}
		if err := (EnvironmentType{}).Validate(env); (err == nil) != allowed {
			t.Errorf("idle %q: %v", idle, err)
		}
	}
}

func TestPreviewMemoryBounds(t *testing.T) {
	for _, gib := range []uint32{0, 1, 32, 33, 1<<32 - 1} {
		env := &resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{MemoryGib: gib}}
		if err := (EnvironmentType{}).Validate(env); (err == nil) != (gib <= 32) {
			t.Fatalf("memory %d GiB: %v", gib, err)
		}
	}
}
