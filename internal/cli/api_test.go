// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/pflag"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/durationpb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth/authtest"
	"github.com/dockwell/dockwell/internal/cli/apicli"
	"github.com/dockwell/dockwell/internal/cli/apicmd"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// runIn runs the CLI with standard input and, when interactive, as if a
// person were at a terminal.
func runIn(t *testing.T, env map[string]string, input string, interactive bool, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Execute(t.Context(), args, IO{
		Out:         &out,
		Err:         &errOut,
		Getenv:      quiet(func(k string) string { return env[k] }),
		In:          strings.NewReader(input),
		Interactive: func() bool { return interactive },
	})
	return result{code: code, out: out.String(), err: errOut.String()}
}

// claimWithTokens claims the install from link with a software passkey, as
// the panel would, and makes a read-write and a read-only API token with
// the session, as Profile and security would. It returns the panel's
// loopback URL, on 127.0.0.1 as the CLI on the control server reaches it.
func claimWithTokens(t *testing.T, link string) (url, readWrite, readOnly string) {
	t.Helper()
	m := linkRE.FindStringSubmatch(link)
	base, token := m[1], m[3]
	port := strings.TrimPrefix(base, "http://localhost:")
	var d net.Dialer
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, "127.0.0.1:"+port)
	}}}
	c := dockwellv1connect.NewAuthServiceClient(client, base, connect.WithInterceptors(originHeader(base)))
	var begin *connect.Response[dockwellv1.BeginClaimResponse]
	deadline := time.Now().Add(5 * time.Second)
	for {
		begin, err = c.BeginClaim(t.Context(), connect.NewRequest(&dockwellv1.BeginClaimRequest{Token: token, Name: "Mira Chen", Email: "mira@acme.dev"}))
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("BeginClaim: %v", err)
	}
	passkeys := &authtest.Authenticator{}
	cred, _, err := passkeys.Create(begin.Msg.GetOptionsJson(), base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.FinishClaim(t.Context(), connect.NewRequest(&dockwellv1.FinishClaimRequest{
		CeremonyId: begin.Msg.GetCeremonyId(), Token: token, CredentialJson: cred,
	})); err != nil {
		t.Fatalf("FinishClaim: %v", err)
	}
	tokens := dockwellv1connect.NewTokenServiceClient(client, base, connect.WithInterceptors(originHeader(base)))
	create := func(name string, scope dockwellv1.TokenScope) string {
		// Making a token takes the passkey, just now.
		up, err := c.BeginStepUp(t.Context(), connect.NewRequest(&dockwellv1.BeginStepUpRequest{Action: dockwellv1.StepUpAction_STEP_UP_ACTION_CREATE_TOKEN}))
		if err != nil {
			t.Fatalf("BeginStepUp: %v", err)
		}
		answer, err := passkeys.Get(up.Msg.GetOptionsJson(), base, nil)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := c.FinishStepUp(t.Context(), connect.NewRequest(&dockwellv1.FinishStepUpRequest{CeremonyId: up.Msg.GetCeremonyId(), CredentialJson: answer}))
		if err != nil {
			t.Fatalf("FinishStepUp: %v", err)
		}
		res, err := tokens.CreateToken(t.Context(), connect.NewRequest(&dockwellv1.CreateTokenRequest{
			Name: name, Scope: scope, Expiration: &dockwellv1.CreateTokenRequest_Ttl{Ttl: durationpb.New(time.Hour)}, Proof: proof.Msg.GetProof(),
		}))
		if err != nil {
			t.Fatalf("CreateToken: %v", err)
		}
		return res.Msg.GetSecret()
	}
	return "http://127.0.0.1:" + port, create("CLI test", dockwellv1.TokenScope_TOKEN_SCOPE_READ_WRITE), create("CLI reader", dockwellv1.TokenScope_TOKEN_SCOPE_READ_ONLY)
}

var changeRE = regexp.MustCompile(`chg_[0-9A-Z]{26}`)

func TestTheCLIAgainstARealControlPlane(t *testing.T) {
	dir := t.TempDir()
	out, _ := startRunWithOutput(t, dir, "/claim#")
	url, secret, readOnly := claimWithTokens(t, linkRE.FindString(out.String()))
	env := map[string]string{
		apicli.EnvURL: url, apicli.EnvToken: secret,
		"XDG_CONFIG_HOME": t.TempDir(), envLogFormat: "json",
	}

	t.Run("list servers", func(t *testing.T) {
		r := run(t, env, "servers", "list")
		if r.code != exitOK {
			t.Fatalf("servers list = %d:\n%s%s", r.code, r.out, r.err)
		}
		for _, want := range []string{"Name", "Connection", "Last seen", "(control)", "srv_"} {
			if !strings.Contains(r.out, want) {
				t.Errorf("servers list doesn't show %q:\n%s", want, r.out)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		r := run(t, env, "servers", "list", "--json")
		var got struct {
			Servers []struct {
				ID            string `json:"id"`
				Name          string `json:"name"`
				ControlServer bool   `json:"controlServer"`
				Connection    string `json:"connection"`
			} `json:"servers"`
		}
		if err := json.Unmarshal([]byte(r.out), &got); err != nil || r.code != exitOK {
			t.Fatalf("servers list --json = %d, %v:\n%s%s", r.code, err, r.out, r.err)
		}
		if len(got.Servers) != 1 || !got.Servers[0].ControlServer || !strings.HasPrefix(got.Servers[0].ID, "srv_") || got.Servers[0].Connection == "" {
			t.Errorf("servers list --json = %+v, want the control server in the API's shape", got)
		}
	})

	t.Run("a catalog secret never comes from a flag's text", func(t *testing.T) {
		const token = "eyJ-a-tunnel-token"
		r := run(t, env, "catalog", "install", "cloudflared", "--values", "TUNNEL_TOKEN="+token, "--plan-only")
		if r.code == exitOK || !strings.Contains(r.err, "--values TUNNEL_TOKEN gives a secret") {
			t.Errorf("a secret on the command line = %d:\n%s%s", r.code, r.out, r.err)
		}
		if strings.Contains(r.out+r.err, token) {
			t.Errorf("the refusal repeats the secret:\n%s%s", r.out, r.err)
		}
		// Its name alone takes it from the environment, and what isn't a secret takes a
		// value as ever. So each reaches the control plane, which refuses the project
		// for a reason of its own, as with no Docker here a plan would only wait.
		fromEnv := maps.Clone(env)
		fromEnv["TUNNEL_TOKEN"] = token
		r = run(t, fromEnv, "catalog", "install", "cloudflared", "--values", "TUNNEL_TOKEN", "--project", "Not A Name", "--plan-only")
		if !strings.Contains(r.err, "Not A Name") {
			t.Errorf("the name alone didn't reach the control plane:\n%s", r.err)
		}
		r = run(t, env, "catalog", "install", "nginx-proxy-manager", "--values", "ADMIN_EMAIL=you@example.com", "--project", "Not A Name", "--plan-only")
		if !strings.Contains(r.err, "Not A Name") {
			t.Errorf("an email didn't reach the control plane:\n%s", r.err)
		}
		// A secret Dockwell would generate takes a person's own value the same way, and
		// the control plane checks it as the entry says, never repeating it.
		r = run(t, env, "catalog", "install", "postgres", "--values", "POSTGRES_PASSWORD=hunter2!", "--plan-only")
		if r.code == exitOK || !strings.Contains(r.err, "--values POSTGRES_PASSWORD gives a secret") {
			t.Errorf("a generated secret on the command line = %d:\n%s%s", r.code, r.out, r.err)
		}
		// A companion is a switch, as KEY=true.
		r = run(t, env, "catalog", "install", "postgres", "--companions", "adminer=true", "--project", "Not A Name", "--plan-only")
		if !strings.Contains(r.err, "Not A Name") {
			t.Errorf("a companion didn't reach the control plane:\n%s", r.err)
		}
		r = run(t, env, "catalog", "install", "postgres", "--companions", "pgweb=true", "--plan-only")
		if !strings.Contains(r.err, "PostgreSQL has no companion pgweb") {
			t.Errorf("a companion it hasn't:\n%s", r.err)
		}
		fromEnv["POSTGRES_PASSWORD"] = "short"
		r = run(t, fromEnv, "catalog", "install", "postgres", "--values", "POSTGRES_PASSWORD", "--plan-only")
		if !strings.Contains(r.err, "Database password takes at least 8 characters") || strings.Contains(r.out+r.err, "short") {
			t.Errorf("an own password from the environment didn't reach the control plane's check:\n%s%s", r.out, r.err)
		}
	})

	var created string
	t.Run("create a project, confirm and apply", func(t *testing.T) {
		r := runIn(t, env, "y\n", true, "projects", "create", "shop", "--display-name", "Shop")
		if r.code != exitOK {
			t.Fatalf("projects create = %d:\n%s%s", r.code, r.out, r.err)
		}
		for _, want := range []string{
			"Add the project shop", "Planned ", " by the API token CLI test from the CLI.",
			"+ project shop", "Create", "+ display_name", "Shop", "+ environment production", "2 to create · 0 to change · 0 to delete",
			"Applied chg_", "Undo it within 7 days",
		} {
			if !strings.Contains(r.out, want) {
				t.Errorf("projects create didn't print %q:\n%s", want, r.out)
			}
		}
		if !strings.Contains(r.err, "Apply this plan? (y/N)") {
			t.Errorf("projects create didn't ask before applying:\n%s", r.err)
		}
		created = changeRE.FindString(r.out)

		r = run(t, env, "changes", "get", created)
		if r.code != exitOK || !strings.Contains(r.out, "\nApplied ") || !strings.Contains(r.out, "from the CLI") {
			t.Errorf("changes get %s = %d:\n%s%s", created, r.code, r.out, r.err)
		}
		r = run(t, env, "projects", "create", "shop", "--yes")
		if r.code != exitUsage || !strings.Contains(r.err, "project shop already exists. Change it with dockwell projects update shop") {
			t.Errorf("creating shop again = %d %q", r.code, r.err)
		}
	})

	// shop is there too now, so each names its project.
	t.Run("a secret's value comes from standard input or a file, never a flag", func(t *testing.T) {
		r := runIn(t, env, "s3cret-from-stdin\n", false, "secrets", "create", "DB_PASSWORD", "--value-file", "-", "--project", "default", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "+ secret DB_PASSWORD") || !strings.Contains(r.out, "Applied chg_") {
			t.Fatalf("secrets create from standard input = %d:\n%s%s", r.code, r.out, r.err)
		}
		file := filepath.Join(t.TempDir(), "value")
		if err := os.WriteFile(file, []byte("s3cret-from-a-file\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r = run(t, env, "secrets", "update", "DB_PASSWORD", "--value-file", file, "--project", "default", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "~ secret DB_PASSWORD") {
			t.Fatalf("secrets update from a file = %d:\n%s%s", r.code, r.out, r.err)
		}
		// The CLI refuses a value no secret can hold, naming the limit a
		// secret has, before it proposes anything; one at the limit, with
		// the newline an editor adds, goes through.
		big := filepath.Join(t.TempDir(), "big")
		if err := os.WriteFile(big, []byte(strings.Repeat("x", variable.MaxValue+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		r = run(t, env, "secrets", "update", "DB_PASSWORD", "--value-file", big, "--project", "default", "--yes")
		if r.code == exitOK || !strings.Contains(r.err, "the value is over 64 KiB, so no secret can hold it") {
			t.Errorf("a value over the limit = %d %q, want it refused, naming 64 KiB", r.code, r.err)
		}
		if err := os.WriteFile(big, []byte(strings.Repeat("x", variable.MaxValue)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r = run(t, env, "secrets", "update", "DB_PASSWORD", "--value-file", big, "--project", "default", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "~ secret DB_PASSWORD") {
			t.Fatalf("a value at the limit = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "variables", "create", "LOG_LEVEL", "--value", "debug", "--project", "default", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "debug") {
			t.Fatalf("variables create = %d:\n%s%s", r.code, r.out, r.err)
		}
		list := run(t, env, "variables", "list", "--project", "default")
		if list.code != exitOK || !strings.Contains(list.out, "DB_PASSWORD") || !strings.Contains(list.out, "LOG_LEVEL") {
			t.Errorf("variables list = %d:\n%s%s", list.code, list.out, list.err)
		}
		// A plan with nothing in it is gone once the CLI has shown it, and --json says so.
		same := run(t, env, "variables", "update", "LOG_LEVEL", "--value", "debug", "--project", "default", "--plan-only", "--json")
		if same.code != exitOK || !strings.Contains(same.err, "Nothing to change") || !strings.Contains(same.out, `"CHANGE_STATE_DISCARDED"`) || strings.Contains(same.out, `"CHANGE_STATE_PLANNED"`) {
			t.Errorf("a plan that changes nothing, with --plan-only --json = %d:\n%s%s", same.code, same.out, same.err)
		}
		r = run(t, env, "secrets", "create", "OTHER", "--value", "s3cret-on-the-command-line", "--project", "default", "--yes")
		if r.code != exitUsage || !strings.Contains(r.err, "unknown flag: --value") {
			t.Errorf("a secret's value as a flag = %d %q, want it refused", r.code, r.err)
		}
		id := regexp.MustCompile(`sec_[0-9A-Z]{26}`).FindString(run(t, env, "variables", "list", "--project", "default", "--json").out)
		r = run(t, env, "secrets", "reveal", id, "--proof", "anything")
		if r.code == exitOK || !strings.Contains(r.err, "reveal a secret") {
			t.Errorf("secrets reveal with a token = %d %q, want it refused", r.code, r.err)
		}
		for _, text := range []string{r.out, r.err, list.out, list.err} {
			if strings.Contains(text, "s3cret") {
				t.Errorf("the CLI printed a secret's value:\n%s", text)
			}
		}

		// Making a variable a secret is one change, which deletes the one
		// and makes the other; the CLI proposes its edits, the secret's
		// from a file, so the value stays off the command line.
		if r = run(t, env, "variables", "create", "MAIL_TOKEN", "--value", "plain-for-now", "--project", "default", "--yes"); r.code != exitOK {
			t.Fatalf("variables create = %d:\n%s%s", r.code, r.out, r.err)
		}
		secretEdit := `{"resource":{"name":"MAIL_TOKEN"},"project":"default","spec":{"secret":{"value":"s3cret-mail-token"}}}`
		// Not as JSON on the command line, where shell history keeps it.
		r = run(t, env, "changes", "propose", "--summary", "Inline", "--edits", secretEdit, "--yes")
		if r.code != exitUsage || !strings.Contains(r.err, "--edits: the JSON sets a secret's value") ||
			!strings.Contains(r.err, "pass --edits @file, or pipe it in with --edits -") || strings.Contains(r.err, "s3cret") {
			t.Errorf("a secret in inline JSON = %d %q, want it refused", r.code, r.err)
		}
		// A container's environment is configuration, and may go inline,
		// as with --env KEY=VALUE. Without --yes and a terminal it stays
		// planned, so nothing runs where there is Docker to run it, and
		// where there isn't, the plan says that instead.
		r = run(t, env, "changes", "propose", "--summary", "Inline",
			"--edits", `{"resource":{"name":"web"},"spec":{"container":{"image":"nginx","env":{"TOKEN":"x"}}}}`)
		if strings.Contains(r.err, "the JSON sets") ||
			!strings.Contains(r.err, "is planned, but there's no terminal") && !strings.Contains(r.err, "can't run container web now") {
			t.Errorf("a container's environment in inline JSON = %d %q, want it read", r.code, r.err)
		}
		piped := `{"resource":{"name":"PIPED_TOKEN"},"project":"default","spec":{"secret":{"value":"s3cret-piped"}}}`
		r = runIn(t, env, piped, false, "changes", "propose", "--summary", "From standard input", "--edits", "-", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "+ secret PIPED_TOKEN") || strings.Contains(r.out+r.err, "s3cret") {
			t.Errorf("a secret's edit from standard input = %d:\n%s\n%s", r.code, r.out, r.err)
		}
		edit := filepath.Join(t.TempDir(), "secret.json")
		if err := os.WriteFile(edit, []byte(secretEdit), 0o600); err != nil {
			t.Fatal(err)
		}
		r = run(t, env, "changes", "propose", "--summary", "Make MAIL_TOKEN a secret",
			"--edits", `{"resource":{"kind":"variable","name":"MAIL_TOKEN"},"project":"default","delete":true}`, "--edits", "@"+edit, "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "- variable MAIL_TOKEN") || !strings.Contains(r.out, "+ secret MAIL_TOKEN") ||
			strings.Contains(r.out+r.err, "s3cret") {
			t.Errorf("making a variable a secret = %d:\n%s\n%s", r.code, r.out, r.err)
		}
	})

	t.Run("a project goes with its environment, undoes, and stays while it holds something", func(t *testing.T) {
		r := run(t, env, "projects", "create", "attic", "--yes")
		if r.code != exitOK {
			t.Fatalf("projects create = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "projects", "delete", "attic", "--yes")
		if r.code != exitOK {
			t.Fatalf("projects delete = %d:\n%s%s", r.code, r.out, r.err)
		}
		for _, want := range []string{"- project attic", "- environment production", "0 to create · 0 to change · 2 to delete", "Applied chg_"} {
			if !strings.Contains(r.out, want) {
				t.Errorf("projects delete didn't print %q:\n%s", want, r.out)
			}
		}
		// Undoing it brings back the project and its environment.
		r = run(t, env, "changes", "undo", changeRE.FindString(r.out), "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "2 to create") {
			t.Fatalf("undoing projects delete = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "variables", "create", "KEPT", "--project", "attic", "--value", "1", "--yes")
		if r.code != exitOK {
			t.Fatalf("variables create = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "projects", "delete", "attic", "--yes")
		if r.code == exitOK || !strings.Contains(r.err, "project attic still holds variable KEPT in production, so it stays. Delete it first, with dockwell variables delete KEPT --project attic, or in the same change, or take it with it: dockwell projects delete attic --with-contents") {
			t.Errorf("deleting a project that holds a variable = %d:\n%s%s", r.code, r.out, r.err)
		}
		// With what's in it, in one change whose plan lists each, which undo brings back (ADR 0074).
		r = run(t, env, "projects", "delete", "attic", "--with-contents", "--yes")
		if r.code != exitOK {
			t.Fatalf("projects delete --with-contents = %d:\n%s%s", r.code, r.out, r.err)
		}
		for _, want := range []string{"- variable KEPT", "- project attic", "- environment production", "3 to delete", "Applied chg_"} {
			if !strings.Contains(r.out, want) {
				t.Errorf("projects delete --with-contents didn't print %q:\n%s", want, r.out)
			}
		}
		r = run(t, env, "changes", "undo", changeRE.FindString(r.out), "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "3 to create") {
			t.Fatalf("undoing projects delete --with-contents = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "variables", "delete", "KEPT", "--project", "attic", "--yes")
		if r.code != exitOK {
			t.Fatalf("variables delete = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "projects", "delete", "attic", "--yes")
		if r.code != exitOK {
			t.Errorf("deleting the project once it holds nothing = %d:\n%s%s", r.code, r.out, r.err)
		}
		// Only a project's or an environment's delete takes it.
		if r = run(t, env, "variables", "delete", "X", "--with-contents"); r.code != exitUsage || !strings.Contains(r.err, "unknown flag: --with-contents") {
			t.Errorf("variables delete --with-contents = %d %q", r.code, r.err)
		}
	})

	t.Run("no means no", func(t *testing.T) {
		r := runIn(t, env, "n\n", true, "projects", "create", "blog")
		if r.code != exitError || !strings.Contains(r.err, "so Dockwell discarded it. Nothing changed") {
			t.Fatalf("answering no = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "projects", "create", "blog")
		if r.code != exitUsage || !strings.Contains(r.err, "no terminal to ask whether to apply it") || !strings.Contains(r.err, "--yes") {
			t.Errorf("with no terminal = %d %q", r.code, r.err)
		}
		r = run(t, env, "changes", "list")
		if r.code != exitOK || !strings.Contains(r.out, "Discarded") || !strings.Contains(r.out, "Planned") {
			t.Errorf("changes list = %d:\n%s%s", r.code, r.out, r.err)
		}
	})

	t.Run("undo", func(t *testing.T) {
		r := runIn(t, env, "y\n", true, "changes", "undo", created)
		if r.code != exitOK {
			t.Fatalf("changes undo = %d:\n%s%s", r.code, r.out, r.err)
		}
		for _, want := range []string{"It undoes " + created, "- project shop", "Delete", "0 to create · 0 to change · 2 to delete", "Applied chg_"} {
			if !strings.Contains(r.out, want) {
				t.Errorf("changes undo didn't print %q:\n%s", want, r.out)
			}
		}
		r = run(t, env, "changes", "undo", created, "--yes")
		if r.code != exitError || !strings.Contains(r.err, created) {
			t.Errorf("undoing twice = %d %q", r.code, r.err)
		}
	})

	t.Run("json through a whole change", func(t *testing.T) {
		r := run(t, env, "projects", "create", "shop", "--yes", "--json")
		if r.code != exitOK {
			t.Fatalf("projects create --json = %d:\n%s%s", r.code, r.out, r.err)
		}
		lines := strings.Split(strings.TrimSpace(r.out), "\n")
		var first struct {
			Change struct {
				ID    string `json:"id"`
				State string `json:"state"`
				Plan  struct {
					Summary struct {
						Create int `json:"create"`
					} `json:"summary"`
				} `json:"plan"`
			} `json:"change"`
		}
		if err := json.Unmarshal([]byte(lines[0]), &first); err != nil || first.Change.State != "CHANGE_STATE_PLANNED" || first.Change.Plan.Summary.Create != 2 {
			t.Errorf("the first line isn't the planned change, %v:\n%s", err, r.out)
		}
		last := lines[len(lines)-1]
		if !strings.Contains(last, `"CHANGE_STATE_APPLIED"`) {
			t.Errorf("the last line isn't the applied change:\n%s", r.out)
		}
		for _, l := range lines {
			if !json.Valid([]byte(l)) {
				t.Errorf("not a line of JSON: %s", l)
			}
		}

		// A plan left planned is one response, so it is indented.
		r = run(t, env, "projects", "create", "docs", "--plan-only", "--json")
		var planned struct {
			Change struct {
				ID string `json:"id"`
			} `json:"change"`
		}
		if err := json.Unmarshal([]byte(r.out), &planned); r.code != exitOK || err != nil || !strings.HasPrefix(r.out, "{\n  \"change\": {\n") {
			t.Errorf("projects create --plan-only --json = %d, %v, want one indented response:\n%s%s", r.code, err, r.out, r.err)
		}
		if r = run(t, env, "changes", "discard", planned.Change.ID); r.code != exitOK || !strings.Contains(r.out, "Discarded") {
			t.Errorf("changes discard %s = %d:\n%s%s", planned.Change.ID, r.code, r.out, r.err)
		}
	})

	t.Run("a choice once there are two projects", func(t *testing.T) {
		r := run(t, env, "environments", "create", "staging", "--yes")
		if r.code != exitUsage || !strings.Contains(r.err, "2 projects, default and shop") || !strings.Contains(r.err, "Pass --project with one of them") {
			t.Errorf("with no terminal = %d %q", r.code, r.err)
		}
		r = runIn(t, env, "3\nshop\ny\n", true, "environments", "create", "staging")
		if r.code != exitOK {
			t.Fatalf("environments create = %d:\n%s%s", r.code, r.out, r.err)
		}
		for _, want := range []string{"There are 2 projects. Which one?", "1  default", "2  shop", `"3" isn't one of them.`} {
			if !strings.Contains(r.err, want) {
				t.Errorf("the prompt didn't say %q:\n%s", want, r.err)
			}
		}
		if !strings.Contains(r.out, "+ environment staging") || !strings.Contains(r.out, "Applied chg_") {
			t.Errorf("environments create:\n%s", r.out)
		}
		r = run(t, env, "environments", "create", "qa", "--project", "default", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "Applied chg_") {
			t.Errorf("environments create --project = %d:\n%s%s", r.code, r.out, r.err)
		}
	})

	t.Run("a destructive plan needs a person", func(t *testing.T) {
		// A second server that joined, whose agent never connected: its
		// steps are planned from what it last reported, so a rule that
		// blocks SSH there is planned without a driver.
		r := run(t, env, "token", "create", "--data-dir", dir)
		ticket := regexp.MustCompile(`dockwell join (dwj1\.\S+)`).FindStringSubmatch(r.out)
		if ticket == nil {
			t.Fatalf("token create = %d:\n%s%s", r.code, r.out, r.err)
		}
		if r = run(t, env, "join", ticket[1], "--data-dir", t.TempDir(), "--name", "hz-2"); r.code != exitOK {
			t.Fatalf("join = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "firewall-rules", "create", "block-ssh", "--action", "deny", "--port", "22", "--yes")
		if r.code != exitUsage || !strings.Contains(r.err, "Pass --on with one of them") {
			t.Errorf("without --on, once there are two servers = %d %q", r.code, r.err)
		}
		r = run(t, env, "firewall-rules", "create", "block-ssh", "--action", "deny", "--port", "22", "--on", "hz-2", "--yes")
		if r.code != apicli.ExitNeedsPerson {
			t.Fatalf("firewall-rules create = %d:\n%s%s", r.code, r.out, r.err)
		}
		for _, want := range []string{
			"On hz-2, offline", "+ firewall.rule block-ssh", "May cut off remote access to hz-2, such as SSH.",
			"It destroys data, may cut off access, or lets two containers write to one place",
		} {
			if !strings.Contains(r.out, want) {
				t.Errorf("the plan doesn't say %q:\n%s", want, r.out)
			}
		}
		id := changeRE.FindString(r.out)
		// A firewall rule changes who reaches the server, and this one may cut off access too (#850's review, L2).
		if !strings.Contains(r.err, id+" changes who reaches a server and destroys data, may cut off access, or lets two containers write to one place, so it needs a person") || !strings.Contains(r.err, "http://localhost:") ||
			!strings.Contains(r.err, "/changes/"+id) {
			t.Errorf("the refusal = %q", r.err)
		}
		r = run(t, env, "changes", "apply", id, "--yes")
		if r.code != apicli.ExitNeedsPerson || !strings.Contains(r.err, "needs a person") {
			t.Errorf("changes apply = %d:\n%s%s", r.code, r.out, r.err)
		}
		// So does one that gives a container a server path.
		r = run(t, env, "containers", "create", "logs", "--image", "nginx:1.27", "--mounts", `{"hostPath":"/srv/logs","target":"/logs"}`, "--on", "hz-2", "--yes")
		if r.code != apicli.ExitNeedsPerson || !strings.Contains(r.out, "Gives it access to hz-2: the server path /srv/logs (read-write), written by nginx as its own user, who may be root. A person approves this.") ||
			!strings.Contains(r.err, "gives a container more access to its server, so it needs a person to approve it") ||
			!strings.Contains(r.err, "the CLI uses one even after dockwell login") {
			t.Errorf("containers create with a server path = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "api-tokens", "revoke", "tok_01JD6Z3R8M9QF2K7T4XW5BNC0V")
		if r.code != apicli.ExitNeedsPerson || !strings.Contains(r.err, "no API token may do") {
			t.Errorf("api-tokens revoke = %d %q", r.code, r.err)
		}
		r = run(t, env, "api-tokens", "list")
		if r.code != apicli.ExitNeedsPerson || !strings.Contains(r.err, "Open the panel at http://localhost:") {
			t.Errorf("api-tokens list = %d %q", r.code, r.err)
		}
	})

	t.Run("a read-only token", func(t *testing.T) {
		ro := map[string]string{apicli.EnvURL: url, apicli.EnvToken: readOnly, "XDG_CONFIG_HOME": t.TempDir()}
		if r := run(t, ro, "changes", "list"); r.code != exitOK {
			t.Errorf("changes list = %d %q", r.code, r.err)
		}
		r := run(t, ro, "projects", "create", "wiki", "--yes")
		if r.code != exitError || !strings.Contains(r.err, "your API token is read-only, so dockwell projects create can't make changes") {
			t.Errorf("projects create = %d %q", r.code, r.err)
		}
	})

	t.Run("login and logout", func(t *testing.T) {
		config := t.TempDir()
		none := map[string]string{"XDG_CONFIG_HOME": config, "HOME": t.TempDir(), envDataDir: t.TempDir()}
		r := runIn(t, none, secret+"\n", false, "login", url)
		if r.code != exitOK || !strings.Contains(r.out, "Signed in to "+url+" with dwt_") {
			t.Fatalf("login = %d:\n%s%s", r.code, r.out, r.err)
		}
		info, err := os.Stat(filepath.Join(config, "dockwell", "config.json"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("the config file = %v, %v; want mode 0600", info, err)
		}
		if r = run(t, none, "servers", "list"); r.code != exitOK {
			t.Errorf("servers list after login = %d %q", r.code, r.err)
		}
		r = runIn(t, none, "dwt_not-a-token\n", false, "login", url)
		if r.code != exitUsage || !strings.Contains(r.err, "isn't a whole API token") {
			t.Errorf("login with a bad token = %d %q", r.code, r.err)
		}
		r = runIn(t, none, secret+"\n", false, "login", "http://203.0.113.7:7600")
		if r.code != exitUsage || !strings.Contains(r.err, "unencrypted") {
			t.Errorf("login over plain HTTP = %d %q", r.code, r.err)
		}
		if r = run(t, none, "logout"); r.code != exitOK || !strings.Contains(r.out, "Forgot the API token for "+url) {
			t.Errorf("logout = %d:\n%s%s", r.code, r.out, r.err)
		}
		if r = run(t, none, "servers", "list"); r.code != exitError || !strings.Contains(r.err, "dockwell login") {
			t.Errorf("servers list after logout = %d %q", r.code, r.err)
		}
	})

	t.Run("local access on the control server", func(t *testing.T) {
		local := map[string]string{"XDG_CONFIG_HOME": t.TempDir(), envDataDir: dir, envLogFormat: "json", "USER": "root"}
		cached := filepath.Join(dir, "control", "local-token.json")
		// A destructive command needs a person, which local access can say
		// without making a token.
		r := run(t, local, "api-tokens", "revoke", "tok_01JD6Z3R8M9QF2K7T4XW5BNC0V")
		if r.code != apicli.ExitNeedsPerson || !strings.Contains(r.err, "no API token may do") || !strings.Contains(r.err, "Sign in to the panel at http://localhost:") {
			t.Errorf("api-tokens revoke with local access = %d %q", r.code, r.err)
		}
		if _, err := os.Stat(cached); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("local access made a token to refuse a destructive command: %v", err)
		}
		r = run(t, local, "servers", "list")
		if r.code != exitOK || !strings.Contains(r.out, "(control)") {
			t.Fatalf("servers list with local access = %d:\n%s%s", r.code, r.out, r.err)
		}
		info, err := os.Stat(cached)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("the local token's file = %v, %v; want mode 0600", info, err)
		}
		// A control plane that moved, as after a restart on another port, is
		// found again, with the same token.
		var before localToken
		raw, _ := os.ReadFile(cached)
		_ = json.Unmarshal(raw, &before)
		moved := before
		moved.URL = "http://127.0.0.1:1"
		raw, _ = json.Marshal(moved)
		if err := os.WriteFile(cached, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if r := run(t, local, "servers", "list"); r.code != exitOK {
			t.Errorf("servers list once the control plane moved = %d %q", r.code, r.err)
		}
		var after localToken
		raw, _ = os.ReadFile(cached)
		_ = json.Unmarshal(raw, &after)
		if after.ID != before.ID || after.URL != before.URL {
			t.Errorf("after a move the local token is %s at %s, want %s at %s", after.ID, after.URL, before.ID, before.URL)
		}
		r = run(t, local, "projects", "create", "wiki", "--yes")
		if r.code != exitError || !strings.Contains(r.err, "local access on this server is read-only") || !strings.Contains(r.err, "dockwell login --local") {
			t.Errorf("a change with local access = %d %q", r.code, r.err)
		}
		r = run(t, local, "login", "--local")
		if r.code != exitOK || !strings.Contains(r.out, "Local access on this server can make changes until") {
			t.Fatalf("login --local = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, local, "projects", "create", "wiki", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "Applied chg_") {
			t.Errorf("a change after login --local = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, env, "changes", "list")
		if !strings.Contains(r.out, "Local access on") || !strings.Contains(r.out, "read-write") {
			t.Error("the change doesn't name the local read-write token")
		}
		// One from before local access's tokens could read logs is replaced as it
		// reads them, and goes on doing what it did, for as long as it had.
		var writer localToken
		raw, _ = os.ReadFile(cached)
		if err := json.Unmarshal(raw, &writer); err != nil {
			t.Fatal(err)
		}
		state, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "control", "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		host, _ := os.Hostname()
		var name string
		if err := state.QueryRowContext(t.Context(), "SELECT name FROM api_tokens WHERE id = ?", writer.ID).Scan(&name); err != nil {
			t.Error(err)
		} else if name != "Local access on "+orPlaceholder(host, "the control server")+", read-write" {
			t.Error("the stored token name doesn't match the local read-write default")
		}
		_, err = state.ExecContext(t.Context(), `UPDATE api_tokens SET grants = '' WHERE id = ?`, writer.ID)
		if cerr := state.Close(); err != nil || cerr != nil {
			t.Fatalf("taking the grant away = %v, %v", err, cerr)
		}
		r = run(t, local, "logs", "sources", "web", "--project", "wiki")
		if strings.Contains(r.err, "can't read logs") {
			t.Errorf("reading logs with a token from before there were grants = %d %q", r.code, r.err)
		}
		var regranted localToken
		raw, _ = os.ReadFile(cached)
		if err := json.Unmarshal(raw, &regranted); err != nil {
			t.Fatal(err)
		}
		if regranted.ID == writer.ID || regranted.Scope != writer.Scope || !regranted.Expires.Equal(writer.Expires) {
			t.Errorf("replaced for want of a grant, %+v became %+v, and should do what it did, for as long", writer, regranted)
		}
		r = run(t, local, "projects", "create", "wikis", "--yes")
		if r.code != exitOK || !strings.Contains(r.out, "Applied chg_") {
			t.Errorf("a change after reading logs = %d:\n%s%s", r.code, r.out, r.err)
		}
		if r = run(t, local, "logout", "--local"); r.code != exitOK || !strings.Contains(r.out, "Revoked local access's token") {
			t.Errorf("logout --local = %d:\n%s%s", r.code, r.out, r.err)
		}
		r = run(t, local, "projects", "create", "docs", "--yes")
		if r.code != exitError || !strings.Contains(r.err, "read-only") {
			t.Errorf("a change after logout --local = %d %q", r.code, r.err)
		}
		r = run(t, map[string]string{"XDG_CONFIG_HOME": t.TempDir(), envDataDir: t.TempDir()}, "servers", "list")
		if r.code != exitError || !strings.Contains(r.err, "doesn't know which control plane to call") {
			t.Errorf("away from the control server = %d %q", r.code, r.err)
		}
	})
}

// TestEveryMethodHasACommand fails when a method of dockwell.v1 has no
// command, as when the schema changed and make generate didn't run.
func TestEveryMethodHasACommand(t *testing.T) {
	commands := map[string]*apicli.Method{}
	for _, m := range apicmd.Methods() {
		commands[m.Name] = m
	}
	var methods int
	protoregistry.GlobalFiles.RangeFilesByPackage("dockwell.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				md := sd.Methods().Get(j)
				methods++
				m, ok := commands[string(md.FullName())]
				switch {
				case !ok:
					t.Errorf("%s has no command. Run make generate", md.FullName())
				case m.Call == nil && !md.IsStreamingClient():
					t.Errorf("%s's command can't call it", md.FullName())
				}
				delete(commands, string(md.FullName()))
			}
		}
		return true
	})
	for name := range commands {
		t.Errorf("%s has a command but no method. Run make generate", name)
	}
	if methods == 0 {
		t.Fatal("no dockwell.v1 methods are registered")
	}
}

// An .env may hold secrets, so it reaches the CLI as a secret's value does: its
// flag names a file, and its text never goes on a command line.
func TestAnEnvFileNeverComesFromAFlagsText(t *testing.T) {
	root, err := newRootCmd(IO{Out: io.Discard, Err: io.Discard, Getenv: func(string) string { return "" }, In: strings.NewReader("")})
	if err != nil {
		t.Fatal(err)
	}
	cmd, _, err := root.Find([]string{"compose", "import"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Flags().Lookup("env") != nil || cmd.Flags().Lookup("env-file") == nil {
		t.Error("dockwell compose import should take --env-file, and no --env")
	}
	if cmd.Flags().Lookup("directory") == nil {
		t.Error("dockwell compose import should take --directory")
	}
}

// A secret's value reaches the CLI only from a file or standard input: its
// kind's commands have no flag that takes its text, and the one flag that
// takes JSON that may hold one refuses it inline. A new flag that may hold
// one fails here, to be looked at.
func TestASecretsValueNeverComesFromAFlagsText(t *testing.T) {
	root, err := newRootCmd(IO{Out: io.Discard, Err: io.Discard, Getenv: func(string) string { return "" }, In: strings.NewReader("")})
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"create", "update"} {
		cmd, _, err := root.Find([]string{"secrets", verb})
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Flags().Lookup("value") != nil || cmd.Flags().Lookup("value-file") == nil {
			t.Errorf("dockwell secrets %s should take --value-file, and no --value", verb)
		}
		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Value.Type() == "json" {
				t.Errorf("dockwell secrets %s --%s takes JSON, which may hold the value", verb, f.Name)
			}
		})
	}
	var held []string
	for _, m := range apicmd.Methods() {
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(m.Name))
		if err != nil {
			t.Fatal(err)
		}
		fields := desc.(protoreflect.MethodDescriptor).Input().Fields()
		for _, f := range m.Fields {
			fd := fields.ByName(protoreflect.Name(strings.SplitN(f.Path, ".", 2)[0]))
			if fd != nil && fd.Message() != nil && resource.MayHold(fd.Message(), variable.SecretType{}) {
				held = append(held, m.Noun+" "+m.Verb+" "+f.Path)
			}
		}
	}
	if want := []string{"changes propose edits"}; !slices.Equal(held, want) {
		t.Errorf("the flags whose JSON may hold a secret's value are %v, want %v, which refuses it inline", held, want)
	}
}

// A CIFS mount's password goes in a volume's options, so it stays off the command
// line as a secret's value does: a volume's --options takes an option that gives
// one from the environment alone, the one flag whose JSON may hold a volume
// refuses it inline, and --compose reads a file. A new flag that may hold one
// fails here, to be looked at.
func TestAVolumesPasswordNeverComesFromAFlagsText(t *testing.T) {
	root, err := newRootCmd(IO{Out: io.Discard, Err: io.Discard, Getenv: func(string) string { return "" }, In: strings.NewReader("")})
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"create", "update"} {
		cmd, _, err := root.Find([]string{"volumes", verb})
		if err != nil {
			t.Fatal(err)
		}
		f := cmd.Flags().Lookup("options")
		if f == nil || !strings.Contains(f.Usage, "A value that gives a password, as a CIFS mount's o does, comes from your environment") {
			t.Errorf("dockwell volumes %s --options doesn't say a password comes from the environment: %+v", verb, f)
		}
	}
	for _, verb := range []string{"import", "check"} {
		cmd, _, err := root.Find([]string{"compose", verb})
		if err != nil {
			t.Fatal(err)
		}
		if f := cmd.Flags().Lookup("compose"); f == nil || f.Value.Type() != "text" || !strings.Contains(f.Usage, "@file") {
			t.Errorf("dockwell compose %s --compose doesn't read a file: %+v", verb, f)
		}
	}
	var held []string
	for _, m := range apicmd.Methods() {
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(m.Name))
		if err != nil {
			t.Fatal(err)
		}
		fields := desc.(protoreflect.MethodDescriptor).Input().Fields()
		for _, f := range m.Fields {
			fd := fields.ByName(protoreflect.Name(strings.SplitN(f.Path, ".", 2)[0]))
			if fd != nil && fd.Message() != nil && resource.MayHold(fd.Message(), &volume.Driver{}) {
				held = append(held, m.Noun+" "+m.Verb+" "+f.Path)
			}
		}
	}
	if want := []string{"changes propose edits"}; !slices.Equal(held, want) {
		t.Errorf("the flags whose JSON may hold a volume are %v, want %v, which refuses a password inline", held, want)
	}
}

// TestCommandNamesDontCollide checks that no API command takes the name of
// one of this server's commands, or a name confusingly like one, such as
// tokens beside token.
func TestCommandNamesDontCollide(t *testing.T) {
	root, err := newRootCmd(IO{Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	var builtin, api []string
	for _, c := range root.Commands() {
		switch c.GroupID {
		case groupServer:
			builtin = append(builtin, c.Name())
		case apicli.GroupID:
			api = append(api, c.Name())
		}
	}
	for _, name := range api {
		for _, b := range builtin {
			if name == b || name == b+"s" || name+"s" == b {
				t.Errorf("the API command %s is too like dockwell %s. Name it apart with the (dockwell.v1.command) option", name, b)
			}
		}
	}
	seen := map[string]bool{}
	for _, c := range root.Commands() {
		if seen[c.Name()] {
			t.Errorf("two commands are named %s", c.Name())
		}
		seen[c.Name()] = true
	}
	if !slices.Contains(api, "servers") || !slices.Contains(api, "changes") || !slices.Contains(api, "drift") || !slices.Contains(api, "projects") {
		t.Errorf("the API commands are %v", api)
	}
}

// A noun's short help names what it does: each of its commands, as
// "Reveal, create, update or delete secrets", or when they are many those
// of one word, and how many more. A kind's commands that join a noun a
// service's methods have, as secrets does, are named too.
func TestNounHelpNamesEveryCommand(t *testing.T) {
	root, err := newRootCmd(IO{Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range root.Commands() {
		if c.GroupID != apicli.GroupID {
			continue
		}
		var verbs []string
		for _, sub := range c.Commands() {
			if !sub.Hidden && sub.Name() != "help" {
				verbs = append(verbs, sub.Name())
			}
		}
		more := regexp.MustCompile(`, and (\d+) more$`).FindStringSubmatch(c.Short)
		missing := 0
		for _, v := range verbs {
			if len(verbs) > 1 && !strings.Contains(strings.ToLower(c.Short), strings.ReplaceAll(v, "-", " ")) {
				missing++
			}
		}
		if missing > 0 && (len(more) < 2 || more[1] != strconv.Itoa(missing)) {
			t.Errorf("the help of dockwell %s, %q, names %d of its commands %v", c.Name(), c.Short, len(verbs)-missing, verbs)
		}
	}
	for noun, want := range map[string]string{
		"secrets":   "Reveal, create, update or delete secrets",
		"variables": "List, create, update or delete variables",
	} {
		c, _, err := root.Find([]string{noun})
		if err != nil || c.Short != want || !strings.Contains(c.Long, "dockwell "+noun+" create, update and delete each propose a change") {
			t.Errorf("the help of dockwell %s = %q, %v:\n%s\nwant %q, and to say what create, update and delete do", noun, c.Short, err, c.Long, want)
		}
	}
}
