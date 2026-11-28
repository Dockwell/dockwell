// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func fileMount(target, alias string) *resourcev1.Mount {
	return &resourcev1.Mount{Target: target, Source: &resourcev1.Mount_SecretFile{
		SecretFile: &resourcev1.SecretFileMount{EnvironmentName: alias, Secret: "BACKING"},
	}}
}

func TestServiceSecretFileRefusals(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, want string
		alter      func(*resourcev1.Service)
	}{
		{"app environment", "already has an environment value", func(s *resourcev1.Service) {
			s.GetApp().Env = map[string]string{"KEY_FILE": "app"}
		}},
		{"variable", "already has an environment value", func(s *resourcev1.Service) {
			s.Variables = map[string]string{"KEY_FILE": ""}
		}},
		{"secret", "already has an environment value", func(s *resourcev1.Service) {
			s.Secrets = map[string]string{"KEY_FILE": ""}
		}},
		{"sibling alias", "already has an environment value", func(s *resourcev1.Service) {
			s.GetApp().Mounts = append(s.GetApp().Mounts, fileMount("/elsewhere", "KEY_FILE"))
		}},
		{"runtime port", "already has an environment value", func(s *resourcev1.Service) {
			s.Runtime = &resourcev1.Runtime{Language: "node", Folder: "/srv/app"}
			s.GetApp().Mounts[0].GetSecretFile().EnvironmentName = "PORT"
		}},
		{"nested target", "overlaps", func(s *resourcev1.Service) {
			s.GetApp().Mounts = append(s.GetApp().Mounts, fileMount("/run/secrets/key/nested", ""))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image: "example.com/app:1", Mounts: []*resourcev1.Mount{fileMount("/run/secrets/key", "KEY_FILE")},
			}}}
			test.alter(s)
			if err := (&Driver{}).Validate(s); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("refusal: %v", err)
			}
		})
	}
}
