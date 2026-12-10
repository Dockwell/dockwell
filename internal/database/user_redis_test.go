// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"cmp"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
)

// fakeRedis stands in for redis-cli on a Redis: it keeps the ACL users each command
// sets, by name, with their rules, as the server holds them until it restarts, and
// what it saved to its ACL file where it keeps one.
type fakeRedis struct {
	mu      sync.Mutex
	users   map[string]string
	aclfile string
	saved   int
	old     bool
	said    []string
	// version is what INFO says it runs, 8.2.0 unless set; nopass has its default
	// user ask no one for a password; noauth refuses everything, as a server whose
	// password changed does.
	version        string
	nopass, noauth bool
	// other is a user of its ACL file that asks no password; search, that it runs
	// the query engine.
	other, search bool
	// wide is a user made by hand that reaches every key, and handmade one that keeps
	// to a prefix, by its rules, and can do anything else.
	wide, handmade bool
	// away is how many more calls find nothing listening, as redis-cli says while a
	// Redis loads its modules after it starts, exiting awayCode; silent says nothing
	// at all instead.
	away, awayCode int
	silent         bool
}

func (f *fakeRedis) exec(x dockertest.Exec) int {
	b, _ := io.ReadAll(x.Stdin)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said = append(f.said, string(b))
	if f.away > 0 {
		f.away--
		if !f.silent {
			_, _ = io.WriteString(x.Stderr, "Could not connect to Redis at 127.0.0.1:6379: Connection refused\n")
		}
		return f.awayCode
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		fields := strings.Fields(line)
		switch {
		case f.noauth:
			_, _ = io.WriteString(x.Stdout, "NOAUTH Authentication required.\n")
		case len(fields) > 0 && fields[0] == "AUTH":
			_, _ = io.WriteString(x.Stdout, "OK\n")
		case line == "INFO server":
			_, _ = io.WriteString(x.Stdout, "# Server\nredis_version:"+cmp.Or(f.version, "8.2.0")+"\n")
		case len(fields) >= 2 && fields[0] == "ACL" && f.old:
			_, _ = io.WriteString(x.Stdout, "ERR unknown command 'ACL', with args beginning with: '"+fields[1]+"'\n")
		case len(fields) >= 3 && fields[0] == "ACL" && fields[1] == "SETUSER":
			f.users[fields[2]] = strings.Join(fields[3:], " ")
			_, _ = io.WriteString(x.Stdout, "OK\n")
		case line == "ACL LIST" && !f.old:
			def := "user default on sanitize-payload #0123 ~* &* +@all"
			if f.nopass {
				def = "user default on nopass sanitize-payload ~* &* +@all"
			}
			_, _ = io.WriteString(x.Stdout, def+"\n")
			if f.other {
				_, _ = io.WriteString(x.Stdout, "user reports on nopass ~reports:* +@read\n")
			}
			if f.wide {
				_, _ = io.WriteString(x.Stdout, "user ops on #0456 ~* &* +@all\n")
			}
			if f.handmade {
				_, _ = io.WriteString(x.Stdout, "user jobs on #0789 ~jobs:* &jobs:* +@all\n")
			}
			for _, name := range slices.Sorted(maps.Keys(f.users)) {
				_, _ = io.WriteString(x.Stdout, "user "+name+" "+strings.TrimPrefix(f.users[name], "reset ")+"\n")
			}
		case line == "MODULE LIST":
			if f.search {
				_, _ = io.WriteString(x.Stdout, "name\nsearch\nver\n80200\n")
			}
		case len(fields) == 3 && fields[0] == "ACL" && fields[1] == "GETUSER":
			if rules, ok := f.users[fields[2]]; ok {
				_, _ = io.WriteString(x.Stdout, "flags\non\npasswords\n"+rules+"\n")
			} else {
				_, _ = io.WriteString(x.Stdout, "\n")
			}
		case len(fields) == 3 && fields[0] == "ACL" && fields[1] == "DELUSER":
			delete(f.users, fields[2])
			_, _ = io.WriteString(x.Stdout, "1\n")
		case len(fields) == 2 && fields[0] == "ACL" && fields[1] == "SAVE":
			f.saved++
			_, _ = io.WriteString(x.Stdout, "OK\n")
		case line == "CONFIG GET aclfile":
			_, _ = io.WriteString(x.Stdout, "aclfile\n"+f.aclfile+"\n")
		}
	}
	return 0
}

func redisStand(t *testing.T) (*UserDriver, *fakeRedis, *docker.Client, string) {
	t.Helper()
	r := &fakeRedis{users: map[string]string{}}
	e := dockertest.New(t)
	e.AddLocalImage("redis:8.2", dockertest.Image{Config: docker.Config{Cmd: []string{"redis-server"}}, Exec: r.exec})
	client := e.Client()
	id, err := client.CreateContainer(t.Context(), "env_1-cache-1", &docker.CreateRequest{Config: docker.Config{
		Image: "redis:8.2", Labels: map[string]string{docker.LabelProject: docker.Project("env_1"), docker.LabelService: "cache", docker.LabelNumber: "1"},
		Env: []string{"REDIS_PASSWORD=the-administrators"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	return &UserDriver{Client: client, Dir: t.TempDir()}, r, client, id
}

func TestCachePasswordRevocationKeepsTheNewRulesBeforeKillingSessions(t *testing.T) {
	d, r, _, _ := redisStand(t)
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	user := &resourcev1.DatabaseUser{Service: "cache", Password: "SHOP_PASSWORD", Shared: true, KeyPrefix: "shop:"}
	apply := func(action resource.Action, password string) {
		t.Helper()
		ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: password})
		if err := d.Apply(ctx, resource.Step{Ref: ref, Action: action}, user); err != nil {
			t.Fatal(err)
		}
	}
	apply(resource.ActionCreate, "before")
	apply(resource.ActionUpdate, "ordinary-rotation")
	user.EndsSessions = true
	apply(resource.ActionUpdate, "after-compromise")
	user.EndsApart = true
	apply(resource.ActionUpdate, "after-compromise")
	r.mu.Lock()
	said := strings.Join(r.said, "\n")
	r.mu.Unlock()
	set, kill := strings.Index(said, "#"+redisHash("after-compromise")), strings.Index(said, "CLIENT KILL USER shop")
	if set < 0 || kill <= set || strings.Count(said, "CLIENT KILL USER") != 1 {
		t.Fatalf("rotation didn't update the rules before killing only the requested sessions: %s", said)
	}
	saved, ok, err := d.recorded(ref)
	if err != nil || !ok || saved.Hash != redisHash("after-compromise") || saved.KeyPrefix != "shop:" {
		t.Fatalf("restart record didn't keep the new password and prefix: %+v, %t, %v", saved, ok, err)
	}
}

// On Redis 6 and later, an app's own user is an ACL user signed in with its own
// password, given as its hash, that can't administer the server, and on a server
// other apps share, can't reach past its keys either; it's saved where the server
// keeps an ACL file, goes when deleted, and the agent puts it back on a server that
// started again without it. A Redis before 6 has no users to give (ADR 0084).
func TestARedisUserIsAnACLUserOfItsOwn(t *testing.T) {
	d, r, client, id := redisStand(t)
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	desired := &resourcev1.DatabaseUser{Service: "cache", Password: "SHOP_CACHE_PASSWORD"}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	apply := func(a resource.Action, u *resourcev1.DatabaseUser) {
		t.Helper()
		if err := d.Apply(ctx, resource.Step{Ref: ref, Action: a}, u); err != nil {
			t.Fatal(err)
		}
	}
	apply(resource.ActionCreate, desired)
	hash := redisHash("a-password-no-one-typed")
	if got := r.users["shop"]; got != "reset on #"+hash+" ~* resetchannels &* +@all -@admin" {
		t.Errorf("shop's rules on its own Redis are %q", got)
	}
	if all := strings.Join(r.said, ""); strings.Contains(all, "a-password-no-one-typed") {
		t.Errorf("the password went to the server as itself: %q", all)
	}
	if r.saved != 0 {
		t.Error("it saved to an ACL file the server doesn't keep")
	}
	if err := d.Verify(t.Context(), ref, desired); err != nil {
		t.Errorf("checked as %v", err)
	}

	// Shared, it may do only what an app does with its data, and nothing past its
	// keys, and it's saved where the server keeps a file.
	r.aclfile = "/data/users.acl"
	shared := &resourcev1.DatabaseUser{Service: "cache", Password: "SHOP_CACHE_PASSWORD", Shared: true}
	if got, err := d.Observe(t.Context(), ref); err != nil || got.(*resourcev1.DatabaseUser).GetShared() {
		t.Fatalf("read as %v, %v", got, err)
	}
	apply(resource.ActionUpdate, shared)
	if got := r.users["shop"]; got != "reset on #"+hash+" ~* resetchannels &* "+redisShared+" -function -script|flush -script|kill -pubsub|channels -pubsub|numsub -pubsub|shardchannels -pubsub|shardnumsub -client|tracking" || r.saved != 1 {
		t.Errorf("shared, shop's rules are %q, saved %d times", got, r.saved)
	}
	// With a key prefix, it keeps to its keys and channels.
	prefixed := &resourcev1.DatabaseUser{Service: "cache", Password: "SHOP_CACHE_PASSWORD", Shared: true, KeyPrefix: "shop:"}
	apply(resource.ActionUpdate, prefixed)
	if got := r.users["shop"]; !strings.Contains(got, " ~shop:* resetchannels &shop:* -@all ") {
		t.Errorf("with a prefix, shop's rules are %q", got)
	}
	if got, err := d.Observe(t.Context(), ref); err != nil || got.(*resourcev1.DatabaseUser).GetKeyPrefix() != "shop:" {
		t.Errorf("read as %v, %v", got, err)
	}
	apply(resource.ActionUpdate, shared)

	// A restart loses it; the agent gives it back, once, as it was.
	if err := client.StopContainer(t.Context(), id, time.Second); err != nil {
		t.Fatal(err)
	}
	r.users = map[string]string{}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	started := map[string]time.Time{}
	d.putRedisUsersBack(t.Context(), started)
	if got := r.users["shop"]; !strings.Contains(got, " -@admin -@dangerous -scan") || !strings.Contains(got, "#"+hash) {
		t.Errorf("after a restart, shop's rules are %q", got)
	}
	if len(started) != 1 {
		t.Errorf("it keeps %d servers' starts", len(started))
	}
	// One taken away by hand is what the agent left no longer, so its next look puts
	// it back, though the server didn't start again.
	delete(r.users, "shop")
	d.putRedisUsersBack(t.Context(), started)
	if _, back := r.users["shop"]; !back {
		t.Error("a user taken away by hand wasn't put back")
	}

	// Taking it away deletes no key, which the plan says.
	dec, err := d.Judge(t.Context(), ref, shared, nil, nil)
	if err != nil || dec.Destroys || dec.KeysLeft != "*" {
		t.Errorf("deleting it plans %+v, %v", dec, err)
	}
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionDelete}, nil); err != nil {
		t.Fatal(err)
	}
	if _, has := r.users["shop"]; has {
		t.Error("deleting it left the user")
	}
	// What a step dropped isn't put back, whatever the loop read before.
	if err := d.putRedisUserBack(t.Context(), mustContainer(t, client, id), Of(dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS), ref.String(), redisServer{Subcommands: true}, ""); err != nil {
		t.Fatal(err)
	}
	if _, has := r.users["shop"]; has {
		t.Error("a dropped user was put back")
	}

	r.old = true
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionCreate}, desired); err == nil || !strings.Contains(err.Error(), "keeps one password before 6") {
		t.Errorf("a Redis before 6 = %v", err)
	}
	r.old = false

	// A Redis that asks no one for a password, or one before 6.2, gets no user, at
	// plan time or after.
	for _, tc := range []struct {
		version       string
		nopass, other bool
		want          string
	}{
		{nopass: true, want: "asks no one for a password"},
		{other: true, want: "has a user reports that asks no password"},
		{version: "6.0.20", want: "Upgrade it to 6.2 or later"},
	} {
		r.version, r.nopass, r.other = tc.version, tc.nopass, tc.other
		if _, err := d.Judge(t.Context(), ref, nil, desired, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("planning on %+v = %v", tc, err)
		}
		if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionCreate}, desired); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("applying on %+v = %v", tc, err)
		}
		if _, has := r.users["shop"]; has {
			t.Errorf("%+v got a user", tc)
		}
	}
}

// A shared user's rules follow its server: on 6.2, which takes no rule for a
// subcommand, SCRIPT and PUBSUB go whole; where the query engine runs, so does it,
// as its indexes are no keys a pattern keeps an app out of.
func TestASharedRedisUsersRulesFollowItsServer(t *testing.T) {
	if got := redisRules("h", true, "shop:", redisServer{}); !strings.HasSuffix(got, " -scan -randomkey -script +script|load +script|exists -pubsub") || !strings.Contains(got, " ~shop:* resetchannels &shop:* ") {
		t.Errorf("on 6.2: %q", got)
	}
	got := redisRules("h", true, "shop:", redisServer{Subcommands: true, Search: true, Timeseries: true})
	for _, want := range []string{" -function ", " -script|flush ", " -pubsub|channels ", " -client|tracking ", " -scan ", " -randomkey ", " -@search ", " -ts.queryindex ", " -ts.mget ", " -ts.mrange "} {
		if !strings.Contains(got+" ", want) {
			t.Errorf("on 8 with search, %q lacks %q", got, want)
		}
	}
	if got := redisRules("h", false, "", redisServer{Search: true}); got != "reset on #h ~* resetchannels &* +@all -@admin" {
		t.Errorf("its own server's: %q", got)
	}
}

func mustContainer(t *testing.T, client *docker.Client, id string) *docker.Container {
	t.Helper()
	c, err := client.InspectContainer(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A server that refuses the agent, as one whose password changed does, is looked at
// again on the next round, not once and forgotten.
func TestARedisThatRefusesIsTriedAgain(t *testing.T) {
	d, r, _, _ := redisStand(t)
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionCreate}, &resourcev1.DatabaseUser{Service: "cache", Password: "P"}); err != nil {
		t.Fatal(err)
	}
	r.users, r.noauth = map[string]string{}, true
	started := map[string]time.Time{}
	d.putRedisUsersBack(t.Context(), started)
	if len(started) != 0 {
		t.Error("a server that refused counts as looked at")
	}
	r.noauth = false
	d.putRedisUsersBack(t.Context(), started)
	if _, back := r.users["shop"]; !back {
		t.Error("the user wasn't put back once the server let the agent in")
	}
}

// A Redis whose command line alone requires its password is signed in to with it,
// sent on stdin, never as an argument.
func TestARedisCommandLinePasswordGoesOnStdin(t *testing.T) {
	r := &fakeRedis{users: map[string]string{}}
	var cmds [][]string
	e := dockertest.New(t)
	e.AddLocalImage("redis:8.2", dockertest.Image{Config: docker.Config{Cmd: []string{"redis-server"}}, Exec: func(x dockertest.Exec) int {
		cmds = append(cmds, x.Cmd)
		return r.exec(x)
	}})
	client := e.Client()
	id, err := client.CreateContainer(t.Context(), "env_1-cache-1", &docker.CreateRequest{Config: docker.Config{
		Image: "redis:8.2", Cmd: []string{"redis-server", "--requirepass", `the "administrator's"`},
		Labels: map[string]string{docker.LabelProject: docker.Project("env_1"), docker.LabelService: "cache", docker.LabelNumber: "1"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	d := &UserDriver{Client: client, Dir: t.TempDir()}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	if err := d.Apply(ctx, resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}, Action: resource.ActionCreate}, &resourcev1.DatabaseUser{Service: "cache", Password: "P"}); err != nil {
		t.Fatal(err)
	}
	if first, _, _ := strings.Cut(r.said[0], "\n"); first != `AUTH "the \"administrator's\""` {
		t.Errorf("signed in with %q", first)
	}
	for _, c := range cmds {
		if strings.Contains(strings.Join(c, " "), "administrator") {
			t.Errorf("the password was an argument: %q", c)
		}
	}
	if _, ok := r.users["shop"]; !ok {
		t.Error("no user was made")
	}
}

// A user's rules are made again for what its server says now: once it runs the query
// engine, a shared user is held from it, on the agent's next look, without a restart.
// Where the plan said apps on the server keep to their own keys, making the user, or
// giving it its password anew, refuses a server where a user made by hand reaches
// every key by then, and one where a user asks no password (ADR 0084).
func TestARedisUsersRulesFollowItsServer(t *testing.T) {
	d, r, _, _ := redisStand(t)
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	shared := &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true, KeyPrefix: "shop:", KeepsApart: true}
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionCreate}, shared); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.users["shop"], "@search") {
		t.Fatalf("made without the query engine, shop's rules are %q", r.users["shop"])
	}
	started := map[string]time.Time{}
	d.putRedisUsersBack(t.Context(), started)
	r.search = true
	d.putRedisUsersBack(t.Context(), started)
	if !strings.HasSuffix(r.users["shop"], " -@search") {
		t.Errorf("once the server runs the query engine, shop's rules are %q", r.users["shop"])
	}

	r.wide = true
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionUpdate}, shared); err == nil || !strings.Contains(err.Error(), "ops is there now, which Dockwell didn't make") {
		t.Errorf("giving shop its password anew beside a user that reaches every key = %v", err)
	}
	// One made by hand that keeps to a prefix by its rules is no different: who made it
	// is all that counts, as its rules can't say it keeps to its keys.
	r.wide, r.handmade = false, true
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionUpdate}, shared); err == nil || !strings.Contains(err.Error(), "jobs is there now") {
		t.Errorf("giving shop its password anew beside a user made by hand = %v", err)
	}
	// One Dockwell made with a prefix is.
	r.handmade = false
	blog := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "blog"}
	if err := d.Apply(ctx, resource.Step{Ref: blog, Action: resource.ActionCreate}, &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true, KeyPrefix: "blog:"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionUpdate}, shared); err != nil {
		t.Errorf("giving shop its password anew beside blog, which Dockwell made = %v", err)
	}
	r.wide = true
	plain := &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true}
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionUpdate}, plain); err != nil {
		t.Errorf("where the plan said nothing of keeping apart = %v", err)
	}
	r.wide, r.nopass = false, true
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionUpdate}, plain); err == nil || !strings.Contains(err.Error(), "asks no one for a password") {
		t.Errorf("giving shop its password anew on a server that asks none = %v", err)
	}
}

// A user the agent made, and someone changed by hand since, isn't the agent's own
// any more: making another where the plan said its apps keep apart is refused, naming
// it, until the agent's next look sets its rules again, as it left them. One that
// keeps to no prefix, whose plan didn't say it ends what keeps them apart, as one
// planned before the others joined, is refused; one whose plan said so is made
// (ADR 0084).
func TestARedisUserChangedByHandIsntTheAgentsOwn(t *testing.T) {
	d, r, _, _ := redisStand(t)
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	makeUser := func(name string, u *resourcev1.DatabaseUser) error {
		return d.Apply(ctx, resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: name}, Action: resource.ActionCreate}, u)
	}
	if err := makeUser("blog", &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true, KeyPrefix: "blog:", KeepsApart: true}); err != nil {
		t.Fatal(err)
	}
	made := r.users["blog"]
	r.users["blog"] = strings.Replace(made, " -@all ", " +@all ", 1)
	news := &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true, KeyPrefix: "news:", KeepsApart: true}
	if err := makeUser("news", news); err == nil || !strings.Contains(err.Error(), "blog is there now, which Dockwell didn't make") {
		t.Errorf("making news beside blog, changed by hand = %v", err)
	}
	d.putRedisUsersBack(t.Context(), map[string]time.Time{})
	if r.users["blog"] != made {
		t.Errorf("the agent's look left blog as %q", r.users["blog"])
	}
	if err := makeUser("news", news); err != nil {
		t.Errorf("making news once blog was set again = %v", err)
	}

	plain := &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true}
	if err := makeUser("shop", plain); err == nil || !strings.Contains(err.Error(), "keep to their own keys since this was planned, as blog and news do") {
		t.Errorf("making shop with no prefix, unplanned = %v", err)
	}
	plain.EndsApart = true
	if err := makeUser("shop", plain); err != nil {
		t.Errorf("making shop with no prefix, as its plan said = %v", err)
	}
}

func TestPromotedUnscopedCacheReaderPreventsKeepingAppsApart(t *testing.T) {
	d, redis, client, cid := redisStand(t)
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "fixture-password"})
	reader := &resourcev1.DatabaseUser{Service: "cache", Password: "READER_PASSWORD", Shared: true, CacheReadOnly: true}
	redis.users["reader"] = redisReadOnlyRules(redisHash("fixture-reader"), "", redisServer{Subcommands: true})
	r := &ReplicaRuntime{Client: client, Users: d}
	placement := &resourcev1.PostgresReplica{Port: 6379}
	if err := r.recordReplicaACL(ctx, "env_1", cid, placement, "reader", reader); err != nil {
		t.Fatal(err)
	}
	step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}, Action: resource.ActionCreate}
	scoped := &resourcev1.DatabaseUser{Service: "cache", Password: "SHOP_PASSWORD", Shared: true, KeyPrefix: "shop:", KeepsApart: true}
	if err := d.Apply(ctx, step, scoped); err == nil || !strings.Contains(err.Error(), "reader is there now") {
		t.Fatalf("the promoted cache allowed a keeps-apart share beside its unscoped reader: %v", err)
	}
}

// A Redis that isn't listening yet, as one loading its modules just after it starts,
// is waited for: redis-cli says it can't connect, whatever it exits with, or says
// nothing at all. One that never listens fails as not taking connections, and one
// that answers without its version is still refused (#644's run 43619434500).
func TestARedisNotListeningYetIsWaitedFor(t *testing.T) {
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	makeUser := func(d *UserDriver) error {
		return d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionCreate}, &resourcev1.DatabaseUser{Service: "cache", Password: "P"})
	}
	type away struct {
		calls, code int
		silent      bool
	}
	for name, r := range map[string]away{
		"says it can't connect, exiting 0": {calls: 3},
		"says it can't connect, exiting 1": {calls: 3, code: 1},
		"says nothing":                     {calls: 3, silent: true},
	} {
		t.Run(name, func(t *testing.T) {
			d, fake, _, _ := redisStand(t)
			d.Wait, d.Every = time.Minute, time.Millisecond
			fake.away, fake.awayCode, fake.silent = r.calls, r.code, r.silent
			if err := makeUser(d); err != nil {
				t.Fatalf("making a user on a Redis that starts listening = %v", err)
			}
			if _, made := fake.users["shop"]; !made || fake.away != 0 {
				t.Errorf("made %v, with %d calls still away", fake.users, fake.away)
			}
		})
	}
	d, fake, _, _ := redisStand(t)
	d.Wait, d.Every = 50*time.Millisecond, time.Millisecond
	fake.away = 1 << 20
	if err := makeUser(d); !errors.Is(err, ErrStarting) {
		t.Errorf("making a user on a Redis that never listens = %v, want it not taking connections", err)
	}
	d, fake, _, _ = redisStand(t)
	fake.version = "unknown"
	if err := makeUser(d); err == nil || errors.Is(err, ErrStarting) || !strings.Contains(err.Error(), "didn't say its version") {
		t.Errorf("making a user on a Redis that answers without its version = %v", err)
	}
}

func TestFleetCacheStageExemptsOnlyReviewedACLPeers(t *testing.T) {
	for _, keepsApart := range []bool{true, false} {
		name := "unscoped user beside kept-apart peer"
		if keepsApart {
			name = "kept-apart user beside copied ACL"
		}
		t.Run(name, func(t *testing.T) {
			d, redis, _, _ := redisStand(t)
			ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "fixture-password"})
			step := func(name string) resource.Step {
				return resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: name}, Action: resource.ActionCreate}
			}
			u := &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true}
			if keepsApart {
				redis.handmade = true // The copied ACL has no local agent record yet.
				u.KeyPrefix, u.KeepsApart = "new:", true
			} else {
				peer := &resourcev1.DatabaseUser{Service: "cache", Password: "P", Shared: true, KeyPrefix: "jobs:", KeepsApart: true}
				if err := d.Apply(ctx, step("jobs"), peer); err != nil {
					t.Fatal(err)
				}
			}

			unreviewed := resource.WithFleetCacheStage(ctx, resource.FleetCacheStage{Users: []string{"new"}})
			if err := d.Apply(unreviewed, step("new"), u); err == nil || !strings.Contains(err.Error(), "jobs") {
				t.Fatalf("the unreviewed peer must still block the step: %v", err)
			}
			reviewed := resource.WithFleetCacheStage(ctx, resource.FleetCacheStage{Users: []string{"jobs", "new"}})
			if err := d.Apply(reviewed, step("new"), u); err != nil {
				t.Fatalf("the reviewed peer must not block the step: %v", err)
			}
			want := redisRules(redisHash("fixture-password"), true, u.GetKeyPrefix(), redisServer{Subcommands: true})
			if got := redis.users["new"]; got != want {
				t.Fatalf("the peer exemption changed the user's rules: %s", got)
			}
		})
	}
}
