// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/cli/apicli"
	"github.com/dockwell/dockwell/internal/cli/apicmd"
	"github.com/dockwell/dockwell/internal/store"
)

func TestComposeImportCLIStoredSummary(t *testing.T) {
	t.Parallel()
	b := newBench(t, store.SQLite)
	client := &apicli.Client{
		HTTP: apicli.NewHTTPClient(), URL: "http://" + b.f.api,
		Token: createToken(t, b.b, v1.TokenScope_TOKEN_SCOPE_READ_WRITE),
	}
	file := filepath.Join(t.TempDir(), "compose.yaml")
	if err := os.WriteFile(file, []byte("services:\n  web:\n    image: ghcr.io/acme/shop:1.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	defaultID := envProjectByName(t, b.f, "default")
	for _, c := range []struct {
		desc    string
		flags   []string
		summary string
		kind    v1.ChangeSummaryKind
	}{
		{"implicit default", nil, "Run a Compose file", changesummary.RunComposeFile},
		{"explicit default", []string{"--project", "default"}, "Run a Compose file", changesummary.RunComposeFile},
		{"default by ID", []string{"--project", defaultID}, "Run a Compose file", changesummary.RunComposeFile},
		{"explicit default and generic summary", []string{"--project", "default", "--summary", "Run a Compose file"}, "Run a Compose file", changesummary.RunComposeFile},
		{"explicit default and named summary", []string{"--project", "default", "--summary", "Run default from a Compose file"}, "Run default from a Compose file", changesummary.RunCompose},
		{"implicit default and custom summary", []string{"--summary", "Bring the shop online"}, "Bring the shop online", 0},
		{"explicit default and custom summary", []string{"--project", "default", "--summary", "Bring the shop online"}, "Bring the shop online", 0},
	} {
		t.Run(c.desc, func(t *testing.T) {
			var out bytes.Buffer
			commands, err := apicli.Commands(&apicli.Env{
				Out: &out, Err: io.Discard,
				Connect: func(context.Context, apicli.Settings) (*apicli.Client, error) { return client, nil },
			}, apicmd.Methods(), apicmd.Nouns(), nil)
			if err != nil {
				t.Fatal(err)
			}
			root := &cobra.Command{Use: "dockwell", SilenceUsage: true, SilenceErrors: true}
			root.AddGroup(&cobra.Group{ID: apicli.GroupID, Title: "API commands"})
			root.AddCommand(commands...)
			root.SetArgs(append([]string{"compose", "import", "--compose", "@" + file, "--plan-only", "--json"}, c.flags...))
			if err := root.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			var imported v1.ImportComposeResponse
			if err := protojson.Unmarshal(bytes.TrimSpace(out.Bytes()), &imported); err != nil {
				t.Fatalf("decoding CLI output: %v: %s", err, &out)
			}
			read, err := b.c.GetChange(t.Context(), connect.NewRequest(&v1.GetChangeRequest{Id: imported.GetChange().GetId()}))
			if err != nil {
				t.Fatal(err)
			}
			change := read.Msg.GetChange()
			if change.GetSummary() != c.summary {
				t.Errorf("stored summary = %q, want %q", change.GetSummary(), c.summary)
			}
			if change.GetSummaryMessage().GetKind() != c.kind {
				t.Errorf("stored summary kind = %v, want %v", change.GetSummaryMessage().GetKind(), c.kind)
			}
		})
	}
}
