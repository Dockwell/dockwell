// SPDX-License-Identifier: AGPL-3.0-only

package link

import (
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestCustomLinkRefusals(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, want string
		alter      func(*resourcev1.Link)
	}{
		{"file marked plain", "absolute path", func(l *resourcev1.Link) { l.Sets[0].CustomSecret = false }},
		{"relative file", "absolute path", func(l *resourcev1.Link) { l.Sets[0].CustomFilePath = "run/key" }},
		{"unclean file", "absolute path", func(l *resourcev1.Link) { l.Sets[0].CustomFilePath = "/run/a/../key" }},
		{"nested file", "overlap", func(l *resourcev1.Link) {
			l.Sets = append(l.Sets, &resourcev1.LinkSet{CustomFilePath: "/run/key/sub", CustomField: "next", CustomSecret: true})
		}},
		{"template and field", "one field or a template", func(l *resourcev1.Link) {
			l.Sets = append(l.Sets, &resourcev1.LinkSet{CustomEnv: "URL", CustomTemplate: "{text}", CustomField: "text"})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			l := &resourcev1.Link{CustomApp: "app", Connection: "example", Sets: []*resourcev1.LinkSet{{
				CustomFilePath: "/run/key", CustomField: "key", CustomSecret: true,
			}}}
			test.alter(l)
			for _, s := range l.Sets {
				s.Name = CustomValue(CustomName(l.GetCustomApp(), l.GetConnection()), CustomDestination(s))
			}
			if err := validateToCustom(l); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("refusal: %v", err)
			}
		})
	}
}
