// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/revision"
)

func TestANewValkeyMeetsACacheNeed(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("1", 64)
	valkey := &catalogv1.Entry{
		Id: "valkey", Name: "Valkey", Version: "9.2.1",
		Compose: `services:
  valkey:
    image: valkey/valkey:9.2.1` + digest + `
    command: ["valkey-server", "--requirepass", "${VALKEY_PASSWORD}"]
    environment:
      REDISCLI_AUTH: ${VALKEY_PASSWORD}
`,
		Inputs: []*catalogv1.Input{{Name: "VALKEY_PASSWORD", Type: catalogv1.InputType_INPUT_TYPE_SECRET, Generate: 32}},
	}
	redis := &catalogv1.Entry{
		Id: "redis", Name: "Redis", Version: "8.10.3",
		Compose: "services:\n  redis:\n    image: redis:8.10.3" + digest + "\n",
	}
	cache := &catalogv1.Need{
		Name: "cache", Label: "Cache",
		Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_VALKEY}},
		Sets: []*catalogv1.NeedSet{
			{Name: "CACHE_HOST", Part: catalogv1.Part_PART_HOST},
			{Name: "CACHE_PASSWORD", Part: catalogv1.Part_PART_PASSWORD},
			{Name: "CACHE_URL", Part: catalogv1.Part_PART_URL},
		},
	}
	app := &catalogv1.Entry{
		Id: "app", Name: "App", Version: "1.0",
		Compose: "services:\n  app:\n    image: example/app:1.0" + digest + "\n",
		Needs:   []*catalogv1.Need{cache},
	}
	s := sourced{catalog: (&catalog.Catalog{}).With([]*catalogv1.Entry{redis, valkey, app}), origins: map[string]origin{}}
	choices := func(e *catalogv1.Entry) []string {
		var out []string
		for _, option := range needOptions(e, catalog.Ways(e, s.lookup())) {
			out = append(out, option.GetChoice())
		}
		return out
	}
	if got := choices(app); !slices.Equal(got, []string{"new:valkey"}) {
		t.Errorf("a need that accepts Valkey offers %v", got)
	}
	both := proto.CloneOf(app)
	both.Needs[0].Accepts = append([]*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_REDIS}}, both.Needs[0].Accepts...)
	if got := choices(both); !slices.Equal(got, []string{"new:redis", "new:valkey"}) {
		t.Errorf("a need that accepts Redis and Valkey offers %v", got)
	}

	h := &Handler{}
	needed, _, err := h.meetNeeds(t.Context(), s, both, nil, map[string]string{"cache": "new:valkey"}, nil, nil, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if file := string(needed.Pinned["cache"].GetFile()); !strings.Contains(file, "valkey/valkey:9.2.1"+digest) ||
		!strings.Contains(file, "${CACHE_VALKEY_PASSWORD}") || strings.Contains(file, "${CACHE_PASSWORD}") {
		t.Errorf("the pinned Valkey does not keep its own administrator secret:\n%s", file)
	}
	edits, err := h.userEdits(t.Context(), "", needed)
	if err != nil {
		t.Fatal(err)
	}
	if len(edits) != 1 {
		t.Fatalf("the plan makes %d users, want 1", len(edits))
	}
	ref, user := edits[0].GetResource(), edits[0].GetSpec().GetDatabaseUser()
	if ref.GetKind() != string(database.UserKind) || ref.GetName() != "cache" ||
		user.GetService() != "cache" || user.GetPassword() != "CACHE_PASSWORD" || user.GetDatabaseName() != "" {
		t.Errorf("the plan does not give the app its own ACL user: %v, %v", ref, user)
	}
	if url := needed.Written["CACHE_URL"].GetText(); !strings.HasPrefix(url, "redis://${CACHE_USER}:${CACHE_PASSWORD}@") {
		t.Errorf("the app's URL does not sign in as its ACL user: %s", url)
	}

	// An app that only sends a password needs a dedicated server, as on Redis.
	cache.Sets = cache.Sets[:2]
	alone, _, err := h.meetNeeds(t.Context(), s, app, nil, nil, nil, nil, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if file := string(alone.Pinned["cache"].GetFile()); len(alone.Users) != 0 ||
		!strings.Contains(file, "--requirepass") || !strings.Contains(file, "${CACHE_PASSWORD}") || strings.Contains(file, "${CACHE_VALKEY_PASSWORD}") {
		t.Errorf("a password-only app cannot sign in to its Valkey with its own password:\n%s\nusers: %v", file, alone.Users)
	}
}

// A new one from a catalog whose entry names its image by tag, as a store's does, is
// pinned by digest before the install keeps its service in its pin, as the app's own
// images are, and the plan says so (the review of #577, its L3).
func TestANewOneIsPinnedByDigest(t *testing.T) {
	builtIn, err := catalog.Load("")
	if err != nil {
		t.Fatal(err)
	}
	mysql, ok := builtIn.Entry("mysql")
	if !ok {
		t.Fatal("the catalog has no mysql")
	}
	mysql = proto.CloneOf(mysql)
	mysql.Compose = regexp.MustCompile(`image: (mysql:[0-9.]+)@sha256:[0-9a-f]{64}`).ReplaceAllString(mysql.GetCompose(), "image: $1")
	app := &catalogv1.Entry{
		Id: "app", Name: "App", Version: "1.0",
		Compose: "services:\n  app:\n    image: ghcr.io/acme/app:1@sha256:" + strings.Repeat("1", 64) + "\n    environment:\n      DB_HOST: ${DB_HOST}\n      DB_PASSWORD: ${DB_PASSWORD}\n",
		Needs: []*catalogv1.Need{{
			Name: "db", Label: "Database",
			Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_MYSQL}},
			Sets: []*catalogv1.NeedSet{
				{Name: "DB_HOST", Part: catalogv1.Part_PART_HOST},
				{Name: "DB_PASSWORD", Part: catalogv1.Part_PART_PASSWORD},
			},
		}},
	}
	s := sourced{catalog: (&catalog.Catalog{}).With([]*catalogv1.Entry{mysql, app}), origins: map[string]origin{}}
	asked := &digestsAsked{answer: goodDigest}
	h := (&Handler{}).PinWith(asked)
	needed, notes, err := h.meetNeeds(t.Context(), s, app, nil, nil, nil, nil, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if file := string(needed.Pinned["db"].GetFile()); !strings.Contains(file, "@"+goodDigest("")) {
		t.Errorf("the pin keeps the new MySQL by tag:\n%s", file)
	}
	if !slices.ContainsFunc(notes, func(n revision.Note) bool { return n.Reason == "catalog_pins_images" }) {
		t.Errorf("the plan doesn't say what it pinned: %v", notes)
	}
}
