// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"os"
	"regexp"
	"slices"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/cli/apicli"
	"github.com/dockwell/dockwell/internal/cli/apicmd"
	"github.com/dockwell/dockwell/internal/scope"
)

// Every kind the CLI plans a change for is titled with a noun the panel says in its
// reader's language: "Add the database user shop_app" reads in Chinese too. A kind
// whose noun the panel's NOUNS lacks fails here (#1049's re-check, N3).
func TestThePanelWordsEveryNounTheCLITitlesAChangeWith(t *testing.T) {
	text, err := os.ReadFile("../../web/src/features/activity/summaries.ts")
	if err != nil {
		t.Fatal(err)
	}
	start := regexp.MustCompile(`(?s)const NOUNS[^{]*\{(.*?)\n\};`).FindSubmatch(text)
	if start == nil {
		t.Fatal("summaries.ts has no NOUNS")
	}
	var nouns []string
	for _, m := range regexp.MustCompile(`(?m)^\s*(?:"([^"]+)"|([a-z]+)):\s*msg\(`).FindAllSubmatch(start[1], -1) {
		nouns = append(nouns, string(m[1])+string(m[2]))
	}
	kinds := controlKinds("", nil).With(scope.Types()...)
	var missing []string
	for _, k := range apicmd.Kinds() {
		field := (&resourcev1.Spec{}).ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(k.Field))
		if field == nil || field.Message() == nil {
			t.Fatalf("the spec has no kind %s", k.Field)
		}
		kind, ok := kinds.KindOf((&resourcev1.Spec{}).ProtoReflect().NewField(field).Message().Interface())
		if !ok {
			continue
		}
		if noun := apicli.ChangeNoun(kind); !slices.Contains(nouns, noun) && !slices.Contains(missing, noun) {
			missing = append(missing, noun)
		}
	}
	if len(missing) > 0 {
		t.Errorf("add each to NOUNS in web/src/features/activity/summaries.ts: %q", missing)
	}
}
