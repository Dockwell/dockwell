// SPDX-License-Identifier: AGPL-3.0-only

package catalog_test

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/compose"
)

// builtIn is a built-in entry by its ID.
func builtIn(t *testing.T, id string) *catalogv1.Entry {
	t.Helper()
	c, err := catalog.BuiltIn("")
	if err != nil {
		t.Fatal(err)
	}
	e, ok := c.Entry(id)
	if !ok {
		t.Fatalf("the catalog has no %s", id)
	}
	return e
}

// lookupBuiltIn finds a built-in entry, as a need's new one from the catalog would.
func lookupBuiltIn(t *testing.T) catalog.Lookup {
	t.Helper()
	c, err := catalog.BuiltIn("")
	if err != nil {
		t.Fatal(err)
	}
	return func(id string) (*catalogv1.Entry, string, bool) {
		e, ok := c.Entry(id)
		return e, "dockwell", ok
	}
}

// wordpressNeeds is the built-in WordPress as ADR 0084's example rewrites it: its
// database a need its own MariaDB meets, or a MySQL, by the names it sets.
func wordpressNeeds(t *testing.T) *catalogv1.Entry {
	t.Helper()
	// The built-in one is, since its release 5.
	e := proto.CloneOf(builtIn(t, "wordpress"))
	if len(e.GetNeeds()) != 1 || e.GetNeeds()[0].GetService() != "db" {
		t.Fatalf("the built-in WordPress has needs %v, not one its own MariaDB meets", e.GetNeeds())
	}
	return e
}

// fromAnotherStore is an app as a converted 1Panel entry would be: it brings no
// database, and reads one by the names its need sets.
func fromAnotherStore(t *testing.T) *catalogv1.Entry {
	t.Helper()
	e := proto.CloneOf(builtIn(t, "wordpress"))
	e.Id, e.Name, e.Databases, e.Inputs = "blog", "Blog", nil, []*catalogv1.Input{e.GetInputs()[0]} // PORT
	file, err := catalog.Without(e.GetCompose(), []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	e.Compose = strings.NewReplacer(
		"WORDPRESS_DB_HOST: ${DB_ADDRESS}", "WORDPRESS_DB_HOST: ${PANEL_DB_HOST}",
		"WORDPRESS_DB_USER: ${DB_USER}", "WORDPRESS_DB_USER: ${PANEL_DB_USER}",
		"WORDPRESS_DB_NAME: ${DB_NAME}", "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}",
		"WORDPRESS_DB_PASSWORD: ${MARIADB_PASSWORD}", "WORDPRESS_DB_PASSWORD: ${PANEL_DB_USER_PASSWORD}",
	).Replace(file)
	e.Compose = removeDependsOn(e.GetCompose())
	e.Needs = []*catalogv1.Need{{
		Name: "db", Label: "Database", Database: "blog",
		Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_MYSQL}, {Engine: catalogv1.Engine_ENGINE_MARIADB}},
		Sets: []*catalogv1.NeedSet{
			{Name: "PANEL_DB_HOST", Part: catalogv1.Part_PART_HOST},
			{Name: "PANEL_DB_NAME", Part: catalogv1.Part_PART_DATABASE},
			{Name: "PANEL_DB_USER", Part: catalogv1.Part_PART_USER},
			{Name: "PANEL_DB_USER_PASSWORD", Part: catalogv1.Part_PART_PASSWORD},
		},
	}}
	return e
}

// removeDependsOn takes WordPress's wait for its database out, as an entry that
// brings none waits for nothing.
func removeDependsOn(file string) string {
	var out []string
	skip := false
	for line := range strings.Lines(file) {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "depends_on:":
			skip = true
			continue
		case skip && (strings.HasPrefix(trimmed, "db:") || strings.HasPrefix(trimmed, "condition:")):
			continue
		}
		skip = false
		out = append(out, line)
	}
	return strings.Join(out, "")
}

// withEngineWord has an entry's need set the engine that meets it as DB_TYPE, in the
// app's words for MySQL and MariaDB.
func withEngineWord(e *catalogv1.Entry) *catalogv1.Entry {
	e.Needs[0].Sets = append(e.Needs[0].Sets, &catalogv1.NeedSet{Name: "DB_TYPE", Part: catalogv1.Part_PART_ENGINE, Words: []*catalogv1.NeedWord{
		{Engine: catalogv1.Engine_ENGINE_MYSQL, Word: "mysql"},
		{Engine: catalogv1.Engine_ENGINE_MARIADB, Word: "mariadb"},
	}})
	e.Compose = regexp.MustCompile(`(?m)^(\s+)WORDPRESS_DB_NAME: (.*)$`).ReplaceAllString(e.GetCompose(), "${1}WORDPRESS_DB_NAME: $2\n${1}WORDPRESS_DB_TYPE: $${DB_TYPE}")
	return e
}

func TestCheckTakesNeeds(t *testing.T) {
	for _, e := range []*catalogv1.Entry{wordpressNeeds(t), fromAnotherStore(t), withEngineWord(fromAnotherStore(t))} {
		if err := catalog.Check(e); err != nil {
			t.Errorf("%s: %v", e.GetId(), err)
		}
	}
}

func TestCheckRefusesANeed(t *testing.T) {
	for want, change := range map[string]func(*catalogv1.Entry){
		"label on one line": func(e *catalogv1.Entry) { e.Needs[0].Label = "" },
		"doesn't know":      func(e *catalogv1.Entry) { e.Needs[0].Accepts[0].Engine = catalogv1.Engine(99) },
		"twice":             func(e *catalogv1.Entry) { e.Needs[0].Accepts[1].Engine = catalogv1.Engine_ENGINE_MYSQL },
		"compare with":      func(e *catalogv1.Entry) { e.Needs[0].Accepts[0].Versions = "8 or later" },
		"names no engine":   func(e *catalogv1.Entry) { e.Needs[0].Accepts = nil },
		"is an input too": func(e *catalogv1.Entry) {
			e.Inputs = append(e.Inputs, &catalogv1.Input{Name: "DB_NAME", Label: "Database", Type: catalogv1.InputType_INPUT_TYPE_TEXT, DefaultValue: "x"})
		},
		"whole value of a service's environment": func(e *catalogv1.Entry) {
			e.Compose = strings.Replace(e.GetCompose(), "WORDPRESS_DB_HOST: ${DB_ADDRESS}", "WORDPRESS_DB_HOST: ${DB_ADDRESS}x", 1)
		},
		"only a URL takes":   func(e *catalogv1.Entry) { e.Needs[0].Sets[0].Template = "{host}" },
		"isn't one of":       func(e *catalogv1.Entry) { e.Databases = nil },
		"doesn't accept":     func(e *catalogv1.Entry) { e.Needs[0].Accepts = e.Needs[0].Accepts[:1] },
		"isn't one the need": func(e *catalogv1.Entry) { e.Needs[0].Accepts[1].Versions = "<12" },
		"doesn't read": func(e *catalogv1.Entry) {
			e.Compose = strings.Replace(e.GetCompose(), "MARIADB_USER: ${DB_USER}", "MARIADB_USER: wordpress", 1)
		},
		"set once":    func(e *catalogv1.Entry) { e.Needs[0].SetOnce = true; e.Needs[0].Sets = e.Needs[0].Sets[:3] },
		"doesn't use": func(e *catalogv1.Entry) { e.Needs[0].Sets[0].Name = "DB_ELSEWHERE" },
		"words for on and off": func(e *catalogv1.Entry) {
			e.Needs[0].Sets = append(e.Needs[0].Sets, &catalogv1.NeedSet{Name: "DB_TLS", Part: catalogv1.Part_PART_TLS})
			e.Compose = strings.Replace(e.GetCompose(), "WORDPRESS_DB_NAME: ${DB_NAME}", "WORDPRESS_DB_NAME: ${DB_NAME}\n      WORDPRESS_DB_TLS: ${DB_TLS}", 1)
		},
		"only a TLS part": func(e *catalogv1.Entry) {
			e.Needs[0].Sets[0].Tls = &catalogv1.NeedTls{On: "true", Off: "false"}
		},
		"has no word for MariaDB": func(e *catalogv1.Entry) {
			withEngineWord(e)
			e.Needs[0].Sets[4].Words = e.Needs[0].Sets[4].Words[:1]
		},
		"which it doesn't accept": func(e *catalogv1.Entry) {
			withEngineWord(e)
			e.Needs[0].Sets[4].Words[1].Engine = catalogv1.Engine_ENGINE_POSTGRESQL
		},
		"two words for MySQL": func(e *catalogv1.Entry) {
			withEngineWord(e)
			e.Needs[0].Sets[4].Words[1].Engine = catalogv1.Engine_ENGINE_MYSQL
		},
		"one word the app reads": func(e *catalogv1.Entry) {
			withEngineWord(e)
			e.Needs[0].Sets[4].Words[0].Word = "my sql"
		},
		"only an engine part, PART_MET, PART_PATH_STYLE and PART_SECURITY read": func(e *catalogv1.Entry) {
			e.Needs[0].Sets[0].Words = []*catalogv1.NeedWord{{Engine: catalogv1.Engine_ENGINE_MYSQL, Word: "mysql"}}
		},
		"user would be root":       func(e *catalogv1.Entry) { e.Needs[0].User = "root" },
		"user would be pg_monitor": func(e *catalogv1.Entry) { e.Needs[0].User = "pg_monitor" },
		"database would be mysql":  func(e *catalogv1.Entry) { e.Needs[0].Database, e.Needs[0].User = "mysql", "blog" },
		"user would be postgres":   func(e *catalogv1.Entry) { e.Needs[0].Name, e.Needs[0].Database, e.Needs[0].User = "postgres", "", "" },
	} {
		e := wordpressNeeds(t)
		change(e)
		err := catalog.Check(e)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
	// A need that brings no service of its own takes its name for the one it adds.
	e := fromAnotherStore(t)
	e.Needs[0].Name = "wordpress"
	if err := catalog.Check(e); err == nil || !strings.Contains(err.Error(), "has a service called wordpress") {
		t.Errorf("a clash with a service: got %v", err)
	}
}

// An engine part is the app's word for the engine that meets its need, whichever that
// is: what a new MySQL or a new MariaDB beside it sets, as a plain value of the app's.
func TestAnEngineWordIsTheEngineThatMeetsIt(t *testing.T) {
	e := withEngineWord(fromAnotherStore(t))
	for choice, want := range map[string]string{"new:mysql": "mysql", "new:mariadb": "mariadb"} {
		met, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), map[string]string{"db": choice}, nil)
		if err != nil {
			t.Fatalf("%s: %v", choice, err)
		}
		needed, err := catalog.Need(e, met)
		if err != nil {
			t.Fatalf("%s: %v", choice, err)
		}
		i := slices.IndexFunc(needed.Entry.GetInputs(), func(in *catalogv1.Input) bool { return in.GetName() == "DB_TYPE" })
		if i < 0 || needed.Entry.GetInputs()[i].GetDefaultValue() != want || catalog.Secret(needed.Entry.GetInputs()[i]) {
			t.Errorf("%s: DB_TYPE = %v, want a plain %q", choice, needed.Entry.GetInputs(), want)
		}
		if !slices.Contains(needed.Plain, "DB_TYPE") {
			t.Errorf("%s: DB_TYPE isn't among the names the need sets plainly, %v", choice, needed.Plain)
		}
		if l := needed.Links["db"]; !slices.ContainsFunc(l.GetSets(), func(s *resourcev1.LinkSet) bool {
			return s.GetName() == "DB_TYPE" && s.GetPart() == resourcev1.LinkPart_LINK_PART_ENGINE
		}) {
			t.Errorf("%s: the link doesn't set DB_TYPE as the engine: %v", choice, l)
		}
		readsAsInstalled(t, needed.Entry)
	}
}

// The entry's own service comes first, then each other engine the catalog brings,
// where its image makes a user who isn't its administrator.
func TestWays(t *testing.T) {
	ways := catalog.Ways(wordpressNeeds(t), lookupBuiltIn(t))["db"]
	var got []string
	for _, w := range ways {
		got = append(got, w.Choice())
	}
	if !slices.Equal(got, []string{"new:mariadb", "new:mysql"}) {
		t.Fatalf("ways %v", got)
	}
	if ways[0].From != nil || ways[1].From.GetId() != "mysql" {
		t.Fatalf("own first, then the catalog's mysql: %+v", ways)
	}
	// An entry that brings none starts from the catalog, in the need's order.
	got = nil
	for _, w := range catalog.Ways(fromAnotherStore(t), lookupBuiltIn(t))["db"] {
		got = append(got, w.Choice())
	}
	if !slices.Equal(got, []string{"new:mysql", "new:mariadb"}) {
		t.Fatalf("ways %v", got)
	}
	// MongoDB makes its first user its administrator, and Dockwell makes the app's
	// user on a new one from the catalog's mongo entry, as on PostgreSQL.
	e := fromAnotherStore(t)
	e.Needs[0].Accepts = []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_MONGODB}}
	got = nil
	for _, w := range catalog.Ways(e, lookupBuiltIn(t))["db"] {
		got = append(got, w.Choice())
	}
	if !slices.Equal(got, []string{"new:mongodb"}) {
		t.Fatalf("a MongoDB from the catalog: %v", got)
	}
	// ClickHouse has no entry, so a need for it alone has nothing to meet it.
	e.Needs[0].Accepts = []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_CLICKHOUSE}}
	if ways := catalog.Ways(e, lookupBuiltIn(t))["db"]; len(ways) != 0 {
		t.Fatalf("a ClickHouse from the catalog: %+v", ways)
	}
	if _, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, nil); err == nil || !strings.Contains(err.Error(), "nothing here can make a new one yet") {
		t.Fatalf("an unmet need: %v", err)
	}
}

func TestTheBuiltInValkeyIsOfferedForACacheNeed(t *testing.T) {
	app := &catalogv1.Entry{Needs: []*catalogv1.Need{{
		Name:    "cache",
		Label:   "Cache",
		Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_VALKEY}},
		Sets:    []*catalogv1.NeedSet{{Name: "CACHE_URL", Part: catalogv1.Part_PART_URL}},
	}}}
	ways := catalog.Ways(app, lookupBuiltIn(t))["cache"]
	if len(ways) != 1 || ways[0].Choice() != "new:valkey" || ways[0].From.GetId() != "valkey" {
		t.Fatalf("a need that accepts Valkey is offered %v, want the built-in Valkey", ways)
	}
}

func TestMeet(t *testing.T) {
	e := wordpressNeeds(t)
	ways := catalog.Ways(e, lookupBuiltIn(t))
	for asked, want := range map[string]string{"": "new:mariadb", "new": "new:mariadb", "new:mysql": "new:mysql"} {
		met, err := catalog.Meet(e, ways, map[string]string{"db": asked}, nil)
		if err != nil || met["db"].Choice() != want {
			t.Errorf("asked %q: %v, %v", asked, met["db"].Choice(), err)
		}
	}
	if _, err := catalog.Meet(e, ways, map[string]string{"db": "new:postgresql"}, nil); err == nil || !strings.Contains(err.Error(), "takes new:mariadb or new:mysql") {
		t.Errorf("an engine it doesn't take: %v", err)
	}
	if _, err := catalog.Meet(e, ways, map[string]string{"cache": "new"}, nil); err == nil || !strings.Contains(err.Error(), "has no need cache") {
		t.Errorf("a need it hasn't: %v", err)
	}
}

// A new MySQL in place of WordPress's own MariaDB: the catalog's service, under the
// need's name, publishing nothing, with its volume and its root password named for
// the need, and its image making the app's database and user from the need's names.
func TestNeedFromTheCatalog(t *testing.T) {
	e := wordpressNeeds(t)
	met, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), map[string]string{"db": "new:mysql"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	file := needed.Entry.GetCompose()
	for _, want := range []string{"image: mysql:8", "MYSQL_DATABASE: ${DB_NAME}", "MYSQL_USER: ${DB_USER}", "MYSQL_PASSWORD: ${MARIADB_PASSWORD}", "${DB_MYSQL_ROOT_PASSWORD}", "db-data:/var/lib/mysql", "depends_on"} {
		if !strings.Contains(file, want) {
			t.Errorf("its file has no %q:\n%s", want, file)
		}
	}
	for _, gone := range []string{"image: mariadb", "phpmyadmin", "ADMIN_PORT", "MARIADB_ROOT_PASSWORD"} {
		if strings.Contains(file, gone) {
			t.Errorf("its file still has %q:\n%s", gone, file)
		}
	}
	inputs := map[string]*catalogv1.Input{}
	for _, in := range needed.Entry.GetInputs() {
		inputs[in.GetName()] = in
	}
	if _, ok := inputs["MARIADB_ROOT_PASSWORD"]; ok {
		t.Error("the MariaDB it left out still asks for its root password")
	}
	if in := inputs["DB_MYSQL_ROOT_PASSWORD"]; in.GetGenerate() == 0 || !catalog.Secret(in) {
		t.Errorf("the new MySQL's root password: %v", in)
	}
	for name, want := range map[string]string{"DB_ADDRESS": "db:3306", "DB_NAME": "wordpress", "DB_USER": "wordpress"} {
		if got := inputs[name].GetDefaultValue(); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if in := inputs["MARIADB_PASSWORD"]; in.GetGenerate() != 32 || !catalog.Secret(in) {
		t.Errorf("the app's password: %v", in)
	}
	if !slices.Equal(needed.Plain, []string{"DB_ADDRESS", "DB_NAME", "DB_USER"}) {
		t.Errorf("plain %v", needed.Plain)
	}
	p := needed.Pinned["db"]
	if p.GetEntry() != "mysql" || p.GetService() != "db" || p.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_MYSQL || len(p.GetFile()) == 0 || p.GetCatalog() != "dockwell" {
		t.Errorf("pinned %v", p)
	}
	l := needed.Links["db"]
	if l.GetService() != "db" || l.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_MYSQL || l.GetDatabaseName() != "wordpress" || len(l.GetSets()) != 4 || len(l.GetAccepts()) != 2 {
		t.Errorf("link %v", l)
	}
	// It reads as an install reads it.
	readsAsInstalled(t, needed.Entry)
	// An upgrade reads the file it ran from its pin alone.
	again, err := catalog.MetFile(e.GetCompose(), needed.Pinned)
	if err != nil {
		t.Fatal(err)
	}
	if again != file {
		t.Errorf("MetFile gave another file:\n%s\nwant:\n%s", again, file)
	}
	// And meets it again as the pin says, with nothing asked.
	repeat, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, needed.Pinned)
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := catalog.Need(e, repeat)
	if err != nil {
		t.Fatal(err)
	}
	if upgraded.Entry.GetCompose() != file || !proto.Equal(upgraded.Pinned["db"], p) {
		t.Errorf("as the pin says, it reads otherwise:\n%s", upgraded.Entry.GetCompose())
	}
}

// Met by the entry's own service, the file is the entry's, and the pin says so.
func TestNeedByItsOwnService(t *testing.T) {
	e := wordpressNeeds(t)
	met, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	if needed.Entry.GetCompose() != e.GetCompose() {
		t.Error("its own service changed the file")
	}
	if p := needed.Pinned["db"]; p.GetEntry() != "" || len(p.GetFile()) != 0 || p.GetEngine() != resourcev1.LinkEngine_LINK_ENGINE_MARIADB {
		t.Errorf("pinned %v", p)
	}
	readsAsInstalled(t, needed.Entry)
}

// An entry that brings no database gets one under its need's name.
func TestNeedForAnEntryThatBringsNone(t *testing.T) {
	e := fromAnotherStore(t)
	met, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), map[string]string{"db": "new:mariadb"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	file := needed.Entry.GetCompose()
	for _, want := range []string{"image: mariadb:", "MARIADB_DATABASE: ${PANEL_DB_NAME}", "MARIADB_PASSWORD: ${PANEL_DB_USER_PASSWORD}"} {
		if !strings.Contains(file, want) {
			t.Errorf("its file has no %q:\n%s", want, file)
		}
	}
	var host string
	for _, in := range needed.Entry.GetInputs() {
		if in.GetName() == "PANEL_DB_HOST" {
			host = in.GetDefaultValue()
		}
	}
	if host != "db" {
		t.Errorf("PANEL_DB_HOST = %q, want db", host)
	}
	readsAsInstalled(t, needed.Entry)
}

// Its plain values become the environment's variables: what the file reads stands
// for each, as a secret's does, and Linked keeps the value.
func TestFilledLink(t *testing.T) {
	e := wordpressNeeds(t)
	met, _ := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, nil)
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	filled, err := catalog.Fill(needed.Entry, nil, catalog.Suggest(needed.Entry, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := filled.Link(needed.Plain); err != nil {
		t.Fatal(err)
	}
	if filled.Linked["DB_ADDRESS"] != "db:3306" || filled.Plain["DB_ADDRESS"] != "db:3306" {
		t.Errorf("linked %v, plain %v", filled.Linked, filled.Plain)
	}
	if stand := filled.LinkStands["DB_ADDRESS"]; stand == "" || filled.Variables["DB_ADDRESS"] != stand {
		t.Errorf("what stands for DB_ADDRESS: %q, %q", stand, filled.Variables["DB_ADDRESS"])
	}
}

// A reading of an entry with needs, to check it or list what it installs, values
// what its needs set as its default meets them.
func TestStanding(t *testing.T) {
	for _, e := range []*catalogv1.Entry{wordpressNeeds(t), fromAnotherStore(t)} {
		readsAsInstalled(t, catalog.Standing(e))
	}
	if e := builtIn(t, "postgres"); catalog.Standing(e) != e {
		t.Error("an entry with no needs changed")
	}
}

// readsAsInstalled fills an entry's inputs and reads its file, as an install would.
func readsAsInstalled(t *testing.T, e *catalogv1.Entry) {
	t.Helper()
	filled, err := catalog.Fill(e, nil, catalog.Suggest(e, nil, nil))
	if err != nil {
		t.Fatalf("%s's form: %v", e.GetId(), err)
	}
	if _, err := compose.Read(context.Background(), compose.Input{File: []byte(e.GetCompose()), Variables: filled.Variables}); err != nil {
		t.Fatalf("%s's file: %v", e.GetId(), err)
	}
}

// A part a need's engine has none of, as a user on Redis, is set empty, and the
// install reads.
func TestAPartTheEngineHasNoneOf(t *testing.T) {
	redis := builtIn(t, "redis")
	image := ""
	for line := range strings.Lines(redis.GetCompose()) {
		if strings.Contains(line, "image: redis:") {
			image = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "image:"))
		}
	}
	e := proto.CloneOf(redis)
	e.Id, e.Name, e.Inputs, e.Companions, e.Web = "queue", "Queue", nil, nil, nil
	e.Databases = []string{"redis"}
	e.Compose = "services:\n" +
		"  app:\n    image: " + image + "\n    environment:\n      CACHE_HOST: ${CACHE_HOST}\n      CACHE_USER: ${CACHE_USER}\n      CACHE_PASSWORD: ${CACHE_PASSWORD}\n" +
		"  redis:\n    image: " + image + "\n    command: [\"redis-server\", \"--requirepass\", \"${CACHE_PASSWORD}\"]\n"
	e.Needs = []*catalogv1.Need{{
		Name: "cache", Label: "Cache", Service: "redis",
		Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_REDIS}},
		Sets: []*catalogv1.NeedSet{
			{Name: "CACHE_HOST", Part: catalogv1.Part_PART_HOST},
			{Name: "CACHE_USER", Part: catalogv1.Part_PART_USER},
			{Name: "CACHE_PASSWORD", Part: catalogv1.Part_PART_PASSWORD},
		},
	}}
	if err := catalog.Check(e); err != nil {
		t.Fatal(err)
	}
	met, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	readsAsInstalled(t, needed.Entry)
	if l := needed.Links["cache"]; l.GetUser() != "" || l.GetDatabaseName() != "" || l.GetService() != "redis" {
		t.Errorf("a Redis link says %v", l)
	}
}

// An upgrade keeps each need met as it was, but not where the release no longer takes
// what runs: another engine, a version outside the release's, or the release's own
// service on another engine, whose data the one that runs keeps in a form it can't
// read.
func TestAnUpgradeRefusesAWayTheReleaseDoesntTake(t *testing.T) {
	e := wordpressNeeds(t)
	lookup := lookupBuiltIn(t)
	installed, err := catalog.Meet(e, catalog.Ways(e, lookup), map[string]string{"db": "new:mysql"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fromCatalog, err := catalog.Need(e, installed)
	if err != nil {
		t.Fatal(err)
	}
	own, err := catalog.Need(e, mustMeet(t, e, lookup))
	if err != nil {
		t.Fatal(err)
	}
	for want, c := range map[string]struct {
		pinned  map[string]*resourcev1.PinnedNeed
		release func(*catalogv1.Entry)
	}{
		"takes MySQL >=": {fromCatalog.Pinned, func(e *catalogv1.Entry) {
			e.Needs[0].Accepts = []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_MYSQL, Versions: ">=" + bumped(fromCatalog.Pinned["db"].GetVersion())}}
		}},
		"takes MariaDB": {fromCatalog.Pinned, func(e *catalogv1.Entry) {
			e.Needs[0].Accepts = e.Needs[0].Accepts[1:]
		}},
		"runs MySQL for its database, where the install runs MariaDB": {own.Pinned, func(e *catalogv1.Entry) {
			e.Compose = regexp.MustCompile(`image: mariadb:\S+`).ReplaceAllString(e.GetCompose(), "image: mysql:8.4.6")
		}},
	} {
		release := proto.CloneOf(e)
		c.release(release)
		_, err := catalog.Meet(release, catalog.Ways(release, lookup), nil, c.pinned)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "stays on its release") {
			t.Errorf("%s: %v", want, err)
		}
	}
	// What still takes it upgrades as it ran.
	if _, err := catalog.Meet(e, catalog.Ways(e, lookup), nil, fromCatalog.Pinned); err != nil {
		t.Errorf("the same release: %v", err)
	}
}

func mustMeet(t *testing.T, e *catalogv1.Entry, lookup catalog.Lookup) map[string]catalog.Way {
	t.Helper()
	met, err := catalog.Meet(e, catalog.Ways(e, lookup), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return met
}

// bumped is a version one major release past v.
func bumped(v string) string {
	major, _, _ := strings.Cut(v, ".")
	n, _ := strconv.Atoi(major)
	return strconv.Itoa(n+1) + ".0"
}

// An input of the app's own that a new one from the catalog would keep its own secret
// in is refused, not taken as that secret.
func TestANewOneDoesntTakeAnAppsInput(t *testing.T) {
	e := wordpressNeeds(t)
	e.Inputs = append(e.Inputs, &catalogv1.Input{Name: "DB_MYSQL_ROOT_PASSWORD", Label: "Admin password", Type: catalogv1.InputType_INPUT_TYPE_SECRET})
	e.Compose = strings.Replace(e.GetCompose(), "WORDPRESS_DB_NAME: ${DB_NAME}", "WORDPRESS_DB_NAME: ${DB_NAME}\n      WORDPRESS_ADMIN_PASSWORD: ${DB_MYSQL_ROOT_PASSWORD}", 1)
	lookup := lookupBuiltIn(t)
	met, err := catalog.Meet(e, catalog.Ways(e, lookup), map[string]string{"db": "new:mysql"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Need(e, met); err == nil || !strings.Contains(err.Error(), "has an input DB_MYSQL_ROOT_PASSWORD") {
		t.Errorf("an input the new MySQL's root password would take: %v", err)
	}
}

// What waited for the entry's own database waits for the new one once it's healthy,
// and the new one joins the networks the entry's own was on, or its readers are.
func TestANewOneIsWaitedForAndJoinsItsReadersNetworks(t *testing.T) {
	lookup := lookupBuiltIn(t)
	e := wordpressNeeds(t)
	e.Needs[0].Name = "database"
	e.Compose = strings.NewReplacer(
		"image: wordpress:", "networks: [backend]\n    image: wordpress:",
		"image: mariadb:", "networks:\n      backend:\n        aliases: [mysql]\n    image: mariadb:",
	).Replace(e.GetCompose()) + "networks:\n  backend: {}\n"
	if err := catalog.Check(e); err != nil {
		t.Fatal(err)
	}
	met, err := catalog.Meet(e, catalog.Ways(e, lookup), map[string]string{"database": "new:mysql"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	file := needed.Entry.GetCompose()
	if !strings.Contains(file, "depends_on:\n      database:\n        condition: service_healthy") ||
		!regexp.MustCompile(`(?s)\n  database:\n.*networks:\n      backend:\n        aliases: \[mysql\]\n`).MatchString(file) {
		t.Errorf("WordPress doesn't wait for the new one, or it isn't where the old one was:\n%s", file)
	}
	if strings.Contains(file, "\n      db:\n") {
		t.Errorf("WordPress still waits for its own database:\n%s", file)
	}

	// From another store, the new one joins each network a reader is on.
	other := fromAnotherStore(t)
	other.Compose = strings.Replace(other.GetCompose(), "image: wordpress:", "networks: [front, back]\n    image: wordpress:", 1) + "networks:\n  front: {}\n  back: {}\n"
	met, err = catalog.Meet(other, catalog.Ways(other, lookup), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err = catalog.Need(other, met)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?s)\n {2}db:\n.*networks:\n {6}- back\n {6}- front\n`).MatchString(needed.Entry.GetCompose()) {
		t.Errorf("the new one isn't on the blog's networks:\n%s", needed.Entry.GetCompose())
	}
}

// An install's pin keeps the names its needs set that hold no password, so a change
// that reads the file it ran, as a change of companions does, uses them as it ran,
// whatever a newer release names (the review of #577, its L4). A pin from before it
// kept them reads the entry's.
func TestThePinKeepsTheNamesANeedSets(t *testing.T) {
	e := wordpressNeeds(t)
	needed, err := catalog.Need(e, mustMeet(t, e, lookupBuiltIn(t)))
	if err != nil {
		t.Fatal(err)
	}
	if got := needed.Pinned["db"].GetPlain(); !slices.Equal(got, []string{"DB_ADDRESS", "DB_NAME", "DB_USER"}) {
		t.Fatalf("the pin keeps %v", got)
	}
	release := proto.CloneOf(e)
	release.Needs[0].Sets[0].Name = "DB_HOST_AND_PORT"
	if got := catalog.PinnedPlain(needed.Pinned, release); !slices.Equal(got, []string{"DB_ADDRESS", "DB_NAME", "DB_USER"}) {
		t.Errorf("with a release that renames one, the names are %v", got)
	}
	old := map[string]*resourcev1.PinnedNeed{"db": {Engine: resourcev1.LinkEngine_LINK_ENGINE_MARIADB}}
	if got := catalog.PinnedPlain(old, e); !slices.Equal(got, catalog.PlainNames(e)) {
		t.Errorf("a pin from before reads %v", got)
	}
}

// A Redis is offered to share only where a user of the app's own means something:
// it requires a password, is 6.2 or later, and the app sends a user name; otherwise
// it's listed with why. A MongoDB without access control likewise. A server's own
// users and databases are never an app's (ADR 0084).
func TestASharedRedisNeedsAPasswordAndAUserName(t *testing.T) {
	base := catalog.Candidate{
		ServiceID: "svc_1", Service: "cache", Project: "data", Environment: "production", EnvironmentID: "env_DATA",
		Engine: catalogv1.Engine_ENGINE_REDIS, Version: "7.4.1", Servers: []string{"srv_1"}, JoinsInPlace: true,
	}
	open := base
	open.Service, open.Unguarded = "open", true
	six := base
	six.Service, six.Version = "six", "6.0.20"
	entry := func(sets ...*catalogv1.NeedSet) *catalogv1.Entry {
		e := fromAnotherStore(t)
		indent := regexp.MustCompile(`\n( *)WORDPRESS_DB_NAME: \$\{PANEL_DB_NAME\}`).FindStringSubmatch(e.GetCompose())[1]
		var env strings.Builder
		for _, s := range sets {
			env.WriteString("\n" + indent + s.GetName() + ": ${" + s.GetName() + "}")
		}
		e.Compose = strings.Replace(e.GetCompose(), "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}", "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}"+env.String(), 1)
		e.Needs = append(e.Needs, &catalogv1.Need{Name: "cache", Label: "Cache", Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_REDIS}}, Sets: sets})
		return e
	}
	cacheWays := func(e *catalogv1.Entry) map[string]catalog.Way {
		out := map[string]catalog.Way{}
		for _, w := range catalog.WaysWith(e, lookupBuiltIn(t), []catalog.Candidate{base, open, six}, "srv_1")["cache"] {
			out[w.Choice()] = w
		}
		return out
	}
	user := cacheWays(entry(&catalogv1.NeedSet{Name: "REDIS_USER", Part: catalogv1.Part_PART_USER}, &catalogv1.NeedSet{Name: "REDIS_PASSWORD", Part: catalogv1.Part_PART_PASSWORD}))
	if user[base.Choice()].Why != "" || user[base.Choice()].DatabaseBlock != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_UNSPECIFIED ||
		!strings.Contains(user[open.Choice()].Why, "Asks no one for a password") || user[open.Choice()].DatabaseBlock != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_PASSWORD ||
		!strings.Contains(user[six.Choice()].Why, "6.2 or later") || user[six.Choice()].DatabaseBlock != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_REDIS_CHANNELS_UNSUPPORTED {
		t.Errorf("with a user name: %v", user)
	}
	alone := cacheWays(entry(&catalogv1.NeedSet{Name: "REDIS_PASSWORD", Part: catalogv1.Part_PART_PASSWORD}))
	if !strings.Contains(alone[base.Choice()].Why, "sends a password alone") ||
		alone[base.Choice()].DatabaseBlock != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_APP_SENDS_NO_USER {
		t.Errorf("with a password alone: %v", alone)
	}

	mongo := base
	mongo.Engine, mongo.Version, mongo.Unguarded = catalogv1.Engine_ENGINE_MONGODB, "8.0.4", true
	if _, user := catalog.SharedNames(&catalogv1.Need{Name: "cache", User: "default"}, "", base); user == "default" {
		t.Error("an app's user is a server's own default")
	}
	if db, _ := catalog.SharedNames(&catalogv1.Need{Name: "db", Database: "admin"}, "", mongo); db == "admin" {
		t.Error("an app's database is MongoDB's own admin")
	}
}

// A server Dockwell runs already is a way to meet a need where it can, listed after
// the new ones, the usable first; any other is listed with why, and never chosen.
// New stays the default.
func TestASharedServer(t *testing.T) {
	e := wordpressNeeds(t)
	good := catalog.Candidate{
		ServiceID: "svc_1", Service: "db", Project: "data", Environment: "production", EnvironmentID: "env_DATA",
		Engine: catalogv1.Engine_ENGINE_MARIADB, Version: "11.4.4", Servers: []string{"srv_1"}, JoinsInPlace: true,
		Databases: []string{"wordpress"}, Users: []string{"wordpress"},
	}
	old := good
	old.Service, old.ServiceID, old.Version = "old", "svc_2", "10.5.29"
	admin := good
	admin.Service, admin.ServiceID, admin.AdministeredBy = "nc-db", "svc_3", "Nextcloud"
	elsewhere := good
	elsewhere.Service, elsewhere.ServiceID, elsewhere.Servers = "far", "svc_4", []string{"srv_2"}
	offline := good
	offline.Service, offline.JoinsInPlace, offline.ServerNotConnected = "offline", false, true
	behind := good
	behind.Service, behind.JoinsInPlace = "behind", false
	pg := good
	pg.Service, pg.Engine = "pg", catalogv1.Engine_ENGINE_POSTGRESQL
	ways := catalog.WaysWith(e, lookupBuiltIn(t), []catalog.Candidate{old, admin, good, elsewhere, offline, behind, pg}, "srv_1")["db"]
	var got []string
	for _, w := range ways {
		got = append(got, w.Choice()+" "+w.Why)
	}
	want := []string{
		"new:mariadb ", "new:mysql ",
		"service:data/production/db ",
		"service:data/production/old Runs MariaDB 10.5.29; WordPress takes 10.6 or later",
		"service:data/production/nc-db Nextcloud signs in to it as its administrator",
		"service:data/production/far Runs on another server",
		"service:data/production/offline Its server isn't connected",
		"service:data/production/behind Its server's agent needs updating first",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ways\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	wantBlocks := map[string]dockwellv1.CatalogDatabaseBlock{
		old.Choice():       dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_INCOMPATIBLE_VERSION,
		admin.Choice():     dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_EXTERNAL_ADMINISTRATOR,
		elsewhere.Choice(): dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_OTHER_SERVER,
		offline.Choice():   dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_SERVER_NOT_CONNECTED,
		behind.Choice():    dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_AGENT_UPDATE_REQUIRED,
	}
	for _, w := range ways {
		if w.DatabaseBlock != wantBlocks[w.Choice()] {
			t.Errorf("%s has structured reason %v, want %v", w.Choice(), w.DatabaseBlock, wantBlocks[w.Choice()])
		}
		if w.Choice() == admin.Choice() && w.BlockingApp != admin.AdministeredBy {
			t.Errorf("%s has administrator %q, want %q", w.Choice(), w.BlockingApp, admin.AdministeredBy)
		}
	}
	met, err := catalog.Meet(e, catalog.WaysWith(e, lookupBuiltIn(t), []catalog.Candidate{good}, "srv_1"), nil, nil)
	if err != nil || met["db"].Shares() {
		t.Fatalf("with nothing asked, a server is shared: %v, %v", met["db"].Choice(), err)
	}
	if _, err := catalog.Meet(e, map[string][]catalog.Way{"db": ways}, map[string]string{"db": "service:data/production/nc-db"}, nil); err == nil || !strings.Contains(err.Error(), "signs in to it as its administrator") {
		t.Errorf("a greyed server chosen: %v", err)
	}
	met, err = catalog.Meet(e, map[string][]catalog.Way{"db": ways}, map[string]string{"db": "service:data/production/db"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := met["db"]
	w.Database, w.User = catalog.SharedNames(e.GetNeeds()[0], "blog", good)
	if w.Database != "blog" || w.User != "blog" {
		t.Errorf("on a server that has wordpress, the names are %s and %s, want the project's", w.Database, w.User)
	}
	w.Password = "BLOG_DATABASE_PASSWORD"
	needed, err := catalog.Need(e, map[string]catalog.Way{"db": w})
	if err != nil {
		t.Fatal(err)
	}
	file := needed.Entry.GetCompose()
	if strings.Contains(file, "image: mariadb") || strings.Contains(file, "depends_on") {
		t.Errorf("sharing a server, the file still runs its own or waits for it:\n%s", file)
	}
	defaults := map[string]string{}
	for _, in := range needed.Entry.GetInputs() {
		defaults[in.GetName()] = in.GetDefaultValue()
	}
	if defaults["DB_ADDRESS"] != "db:3306" || defaults["DB_NAME"] != "blog" || defaults["DB_USER"] != "blog" {
		t.Errorf("sharing a server, the app reads %v", defaults)
	}
	p := needed.Pinned["db"]
	if p.GetEnvironment() != "env_DATA" || p.GetMeets() != "db" || p.GetDatabase() != "blog" || p.GetPassword() != "BLOG_DATABASE_PASSWORD" || p.GetService() != "db" {
		t.Errorf("pinned %v", p)
	}
	if l := needed.Links["db"]; l.GetMeetsEnvironment() != "env_DATA" || l.GetService() != "db" || l.GetDatabaseName() != "blog" {
		t.Errorf("link %v", l)
	}
	if len(needed.Shared) != 1 {
		t.Errorf("shared %v", needed.Shared)
	}
	readsAsInstalled(t, needed.Entry)
	again, err := catalog.MetFile(e.GetCompose(), needed.Pinned)
	if err != nil || again != file {
		t.Errorf("MetFile reads otherwise: %v\n%s", err, again)
	}
}

// A new PostgreSQL from the catalog keeps the image's own user its administrator, with
// a password of the server's own, and the app's user, with its database, is one the
// plan makes, its password the need's secret (ADR 0084).
func TestANewPostgreSQLGetsAUserThePlanMakes(t *testing.T) {
	e := fromAnotherStore(t)
	e.Needs[0].Accepts = []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_POSTGRESQL, Versions: ">=13"}}
	ways := catalog.Ways(e, lookupBuiltIn(t))
	if got := ways["db"]; len(got) != 1 || got[0].Choice() != "new:postgresql" || got[0].From.GetId() != "postgres" {
		t.Fatalf("ways %+v", got)
	}
	met, err := catalog.Meet(e, ways, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	u := needed.Users["blog"]
	if len(needed.Users) != 1 || u.GetService() != "db" || u.GetPassword() != "PANEL_DB_USER_PASSWORD" || u.GetDatabaseName() != "" {
		t.Fatalf("users %v", needed.Users)
	}
	file := needed.Entry.GetCompose()
	// The app, which brought no database and waited for none, waits for this one.
	for _, want := range []string{"image: postgres:17", "POSTGRES_PASSWORD: ${DB_POSTGRES_PASSWORD}", "db-data:/var/lib/postgresql/data", "depends_on:\n      db:\n        condition: service_healthy"} {
		if !strings.Contains(file, want) {
			t.Errorf("the file has no %q:\n%s", want, file)
		}
	}
	for _, not := range []string{"POSTGRES_USER", "POSTGRES_DB", "adminer"} {
		if strings.Contains(file, not) {
			t.Errorf("the file has %q:\n%s", not, file)
		}
	}
	admin := slices.IndexFunc(needed.Entry.GetInputs(), func(in *catalogv1.Input) bool { return in.GetName() == "DB_POSTGRES_PASSWORD" })
	if admin < 0 || needed.Entry.GetInputs()[admin].GetGenerate() == 0 {
		t.Errorf("the administrator's password isn't one the install generates: %v", needed.Entry.GetInputs())
	}
	if l := needed.Links["db"]; l.GetUser() != "blog" || l.GetDatabaseName() != "blog" || l.GetService() != "db" {
		t.Errorf("link %v", l)
	}

	// An upgrade reads the service the install added from its pin, and makes the same user.
	pinned, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, needed.Pinned)
	if err != nil {
		t.Fatal(err)
	}
	again, err := catalog.Need(e, pinned)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(again.Users["blog"], u) {
		t.Errorf("an upgrade's user %v, the install's %v", again.Users["blog"], u)
	}
}

// A URL a need sets is a secret Dockwell writes from the need's parts, each encoded for
// where it stands: the engine's own form, or the entry's template. A part the need
// doesn't set gets a name of the app's environment of its own, named for the need.
func TestAURLIsWrittenFromItsParts(t *testing.T) {
	e := fromAnotherStore(t)
	indent := regexp.MustCompile(`\n( *)WORDPRESS_DB_NAME: \$\{PANEL_DB_NAME\}`).FindStringSubmatch(e.GetCompose())[1]
	e.Compose = strings.Replace(e.GetCompose(), "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}", "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}\n"+indent+"DATABASE_URL: ${DATABASE_URL}\n"+indent+"CACHE_URL: ${CACHE_URL}", 1)
	e.Needs[0].Accepts = []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_POSTGRESQL}}
	e.Needs[0].Sets = append(e.Needs[0].Sets,
		&catalogv1.NeedSet{Name: "DATABASE_URL", Part: catalogv1.Part_PART_URL},
		&catalogv1.NeedSet{Name: "CACHE_URL", Part: catalogv1.Part_PART_URL, Template: "postgresql://{user}:{password}@{address}/{database}?sslmode={tls}&application_name=$blog", Tls: &catalogv1.NeedTls{On: "require", Off: "disable"}},
	)
	if err := catalog.Check(e); err != nil {
		t.Fatal(err)
	}
	met, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	type name struct {
		name     string
		secret   bool
		encoding resourcev1.Encoding
	}
	read := func(tm *resourcev1.ValueTemplate) []name {
		var out []name
		for _, n := range tm.GetNames() {
			out = append(out, name{n.GetName(), n.GetSecret(), n.GetEncoding()})
		}
		return out
	}
	url := needed.Written["DATABASE_URL"]
	if url.GetText() != "postgres://${PANEL_DB_USER}:${PANEL_DB_USER_PASSWORD}@${PANEL_DB_HOST}:${DB_PORT}/${PANEL_DB_NAME}" {
		t.Errorf("DATABASE_URL is written as %q", url.GetText())
	}
	if got := read(url); !slices.Equal(got, []name{
		{"PANEL_DB_USER", false, resourcev1.Encoding_ENCODING_USERINFO},
		{"PANEL_DB_USER_PASSWORD", true, resourcev1.Encoding_ENCODING_USERINFO},
		{"PANEL_DB_HOST", false, resourcev1.Encoding_ENCODING_UNSPECIFIED},
		{"DB_PORT", false, resourcev1.Encoding_ENCODING_UNSPECIFIED},
		{"PANEL_DB_NAME", false, resourcev1.Encoding_ENCODING_PATH},
	}) {
		t.Errorf("DATABASE_URL names %v", got)
	}
	cache := needed.Written["CACHE_URL"]
	if cache.GetText() != "postgresql://${PANEL_DB_USER}:${PANEL_DB_USER_PASSWORD}@${PANEL_DB_HOST}:${DB_PORT}/${PANEL_DB_NAME}?sslmode=${DB_TLS}&application_name=$$blog" {
		t.Errorf("CACHE_URL is written as %q", cache.GetText())
	}
	if got := read(cache); got[len(got)-1] != (name{"DB_TLS", false, resourcev1.Encoding_ENCODING_QUERY}) {
		t.Errorf("CACHE_URL names %v", got)
	}
	// The parts it added are the environment's variables, as the need's own are.
	values := map[string]string{}
	for _, in := range needed.Entry.GetInputs() {
		values[in.GetName()] = in.GetDefaultValue()
	}
	if values["DB_PORT"] != "5432" || values["DB_TLS"] != "disable" || !slices.Contains(needed.Plain, "DB_PORT") || !slices.Contains(needed.Plain, "DB_TLS") {
		t.Errorf("inputs %v, plain %v", values, needed.Plain)
	}
	if slices.Contains(catalog.PlainNames(e), "DATABASE_URL") {
		t.Error("a URL reads as a plain name")
	}
}

// A need that takes Redis is met new by the catalog's Redis, whose password is its
// own, the administrator's, while the app signs in as an ACL user of its own the plan
// makes, named for the need, with the need's secret (ADR 0084). It publishes nothing,
// and keeps its data on a volume named for the need. An install from before, whose
// pinned Redis signs the app in with its one password, stays so, with no user.
func TestANewRedisGivesTheAppAUserOfItsOwn(t *testing.T) {
	e := fromAnotherStore(t)
	indent := regexp.MustCompile(`\n( *)WORDPRESS_DB_NAME: \$\{PANEL_DB_NAME\}`).FindStringSubmatch(e.GetCompose())[1]
	e.Compose = strings.Replace(e.GetCompose(), "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}", "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}\n"+indent+"REDIS_HOST: ${REDIS_HOST}\n"+indent+"REDIS_PASSWORD: ${REDIS_PASSWORD}\n"+indent+"REDIS_URL: ${REDIS_URL}", 1)
	e.Needs = append(e.Needs, &catalogv1.Need{
		Name: "cache", Label: "Cache",
		Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_REDIS, Versions: ">=6"}},
		Sets: []*catalogv1.NeedSet{
			{Name: "REDIS_HOST", Part: catalogv1.Part_PART_HOST},
			{Name: "REDIS_PASSWORD", Part: catalogv1.Part_PART_PASSWORD},
			{Name: "REDIS_URL", Part: catalogv1.Part_PART_URL},
		},
	})
	if err := catalog.Check(e); err != nil {
		t.Fatal(err)
	}
	ways := catalog.Ways(e, lookupBuiltIn(t))
	if got := ways["cache"]; len(got) != 1 || got[0].Choice() != "new:redis" {
		t.Fatalf("ways %+v", got)
	}
	met, err := catalog.Meet(e, ways, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	file := needed.Entry.GetCompose()
	for _, want := range []string{"image: redis:8", `"--requirepass", "${CACHE_REDIS_PASSWORD}"`, "REDISCLI_AUTH: ${CACHE_REDIS_PASSWORD}", "cache-data:/data"} {
		if !strings.Contains(file, want) {
			t.Errorf("the file has no %s:\n%s", want, file)
		}
	}
	if strings.Contains(file, `"${REDIS_PASSWORD}"`) || strings.Contains(file, "6379:6379") || strings.Contains(file, "${PORT}:6379") {
		t.Errorf("the Redis signs in with the app's password or publishes its port:\n%s", file)
	}
	if u := needed.Users["cache"]; len(needed.Users) != 1 || u.GetService() != "cache" || u.GetPassword() != "REDIS_PASSWORD" || u.GetDatabaseName() != "" {
		t.Errorf("users %v", needed.Users)
	}
	if url := needed.Written["REDIS_URL"].GetText(); url != "redis://${CACHE_USER}:${REDIS_PASSWORD}@${REDIS_HOST}:${CACHE_PORT}/${CACHE_DATABASE}" {
		t.Errorf("REDIS_URL is written as %q", url)
	}
	values := map[string]string{}
	for _, in := range needed.Entry.GetInputs() {
		values[in.GetName()] = in.GetDefaultValue()
	}
	if values["REDIS_HOST"] != "cache" || values["CACHE_USER"] != "cache" || values["CACHE_DATABASE"] != "0" {
		t.Errorf("inputs %v", values)
	}

	// An install from before, whose Redis signs the app in with its one password, as
	// its pin keeps it: no user, and none in the URL.
	before := strings.NewReplacer("${CACHE_REDIS_PASSWORD}", "${REDIS_PASSWORD}").Replace(string(needed.Pinned["cache"].GetFile()))
	pin := proto.CloneOf(needed.Pinned["cache"])
	pin.File = []byte(before)
	again, err := catalog.Meet(e, ways, nil, map[string]*resourcev1.PinnedNeed{"cache": pin})
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := catalog.Need(e, again)
	if err != nil {
		t.Fatal(err)
	}
	if len(upgraded.Users) != 0 {
		t.Errorf("an install from before gets users %v", upgraded.Users)
	}
	values = map[string]string{}
	for _, in := range upgraded.Entry.GetInputs() {
		values[in.GetName()] = in.GetDefaultValue()
	}
	if values["CACHE_USER"] != "" {
		t.Errorf("an install from before signs in as %q", values["CACHE_USER"])
	}
}

// An app that sends a Redis a password alone signs in as its default user, so a new
// Redis for it keeps its one password as the app's, and the plan makes it no user,
// which would leave the app refused. One that sends a user name, and sets a key
// prefix, gets a user that keeps to its keys (ADR 0084).
func TestANewRedisForAPasswordAloneIsTheAppsAlone(t *testing.T) {
	cache := func(sets ...*catalogv1.NeedSet) *catalogv1.Entry {
		e := fromAnotherStore(t)
		indent := regexp.MustCompile(`\n( *)WORDPRESS_DB_NAME: \$\{PANEL_DB_NAME\}`).FindStringSubmatch(e.GetCompose())[1]
		var env strings.Builder
		for _, s := range sets {
			env.WriteString("\n" + indent + s.GetName() + ": ${" + s.GetName() + "}")
		}
		e.Compose = strings.Replace(e.GetCompose(), "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}", "WORDPRESS_DB_NAME: ${PANEL_DB_NAME}"+env.String(), 1)
		e.Needs = append(e.Needs, &catalogv1.Need{
			Name: "cache", Label: "Cache", Accepts: []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_REDIS, Versions: ">=6"}}, Sets: sets,
		})
		if err := catalog.Check(e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	need := func(e *catalogv1.Entry) *catalog.Needed {
		met, err := catalog.Meet(e, catalog.Ways(e, lookupBuiltIn(t)), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		needed, err := catalog.Need(e, met)
		if err != nil {
			t.Fatal(err)
		}
		return needed
	}
	alone := need(cache(&catalogv1.NeedSet{Name: "REDIS_HOST", Part: catalogv1.Part_PART_HOST}, &catalogv1.NeedSet{Name: "REDIS_PASSWORD", Part: catalogv1.Part_PART_PASSWORD}))
	if len(alone.Users) != 0 {
		t.Errorf("an app that sends a password alone gets users %v", alone.Users)
	}
	if file := alone.Entry.GetCompose(); !strings.Contains(file, `"--requirepass", "${REDIS_PASSWORD}"`) {
		t.Errorf("the Redis doesn't take the app's password:\n%s", file)
	}

	kept := need(cache(
		&catalogv1.NeedSet{Name: "REDIS_HOST", Part: catalogv1.Part_PART_HOST},
		&catalogv1.NeedSet{Name: "REDIS_USER", Part: catalogv1.Part_PART_USER},
		&catalogv1.NeedSet{Name: "REDIS_PASSWORD", Part: catalogv1.Part_PART_PASSWORD},
		&catalogv1.NeedSet{Name: "REDIS_PREFIX", Part: catalogv1.Part_PART_KEY_PREFIX},
	))
	if u := kept.Users["cache"]; u.GetKeyPrefix() != "cache:" || u.GetService() != "cache" {
		t.Errorf("users %v", kept.Users)
	}
	values := map[string]string{}
	for _, in := range kept.Entry.GetInputs() {
		values[in.GetName()] = in.GetDefaultValue()
	}
	if values["REDIS_PREFIX"] != "cache:" || values["REDIS_USER"] != "cache" {
		t.Errorf("inputs %v", values)
	}
	if l := kept.Links["cache"]; l.GetUser() != "cache" {
		t.Errorf("the link says %v", l)
	}
}

// pgApp is an app whose own PostgreSQL makes its user, by the need named database.
const pgApp = `id: pgapp
name: PG app
summary: An app on its own PostgreSQL
category: productivity
version: "1.0"
release: 1
license: AGPL-3.0-only
appLicense: MIT
source:
  repository: https://github.com/Dockwell/dockwell
needs:
  - name: database
    label: Database
    service: db
    database: app
    user: app
    accepts:
      - engine: ENGINE_POSTGRESQL
    sets:
      - name: DB_HOST
        part: PART_HOST
      - name: DB_NAME
        part: PART_DATABASE
      - name: DB_USER
        part: PART_USER
      - name: DB_PASSWORD
        part: PART_PASSWORD
databases: [db]
compose: |
  services:
    app:
      image: ghcr.io/acme/app:1@sha256:748a18a54d3842d43bc156f0840d78029b8d349e0feca98c12b9c4ce3404a6b3
      environment:
        DB_HOST: ${DB_HOST}
        DB_NAME: ${DB_NAME}
        DB_USER: ${DB_USER}
        DB_PASSWORD: ${DB_PASSWORD}
    db:
      image: postgres:17.11@sha256:748a18a54d3842d43bc156f0840d78029b8d349e0feca98c12b9c4ce3404a6b3
      environment:
        POSTGRES_DB: ${DB_NAME}
        POSTGRES_USER: ${DB_USER}
        POSTGRES_PASSWORD: ${DB_PASSWORD}
      volumes:
        - db-data:/var/lib/postgresql/data
  volumes:
    db-data: {}
`

// An entry's own PostgreSQL, named apart from its need, keeps its name once pinned
// apart, and the user its image made stays the app's: an upgrade plans none, which
// the server would refuse as one Dockwell didn't make (ADR 0084).
func TestAnOwnPostgreSQLPinnedApartKeepsTheUserItsImageMade(t *testing.T) {
	e, err := catalog.Parse([]byte(pgApp))
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.Check(e); err != nil {
		t.Fatal(err)
	}
	lookup := lookupBuiltIn(t)
	installed, err := catalog.Need(e, mustMeet(t, e, lookup))
	if err != nil {
		t.Fatal(err)
	}
	if len(installed.Users) != 0 {
		t.Errorf("the app's own PostgreSQL gets users %v", installed.Users)
	}
	ran, err := catalog.MetFile(e.GetCompose(), installed.Pinned)
	if err != nil {
		t.Fatal(err)
	}
	apart, err := catalog.PinApart(ran, "db", installed.Pinned["database"], "17.11")
	if err != nil {
		t.Fatal(err)
	}
	met, err := catalog.Meet(e, catalog.Ways(e, lookup), nil, map[string]*resourcev1.PinnedNeed{"database": apart})
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := catalog.Need(e, met)
	if err != nil {
		t.Fatal(err)
	}
	if len(upgraded.Users) != 0 {
		t.Errorf("pinned apart, an upgrade plans users %v", upgraded.Users)
	}
	if got := upgraded.Links["database"].GetService(); got != "db" {
		t.Errorf("the app reaches its database as %q", got)
	}
}

// An entry's own database, pinned apart from its app as a person first shares it,
// stays as it ran through the app's upgrades: a release that moves its own database
// to another image leaves the shared one alone (ADR 0084).
func TestAnOwnServerPinnedApartStaysAsItRan(t *testing.T) {
	e := wordpressNeeds(t)
	lookup := lookupBuiltIn(t)
	installed, err := catalog.Need(e, mustMeet(t, e, lookup))
	if err != nil {
		t.Fatal(err)
	}
	ran, err := catalog.MetFile(e.GetCompose(), installed.Pinned)
	if err != nil {
		t.Fatal(err)
	}
	apart, err := catalog.PinApart(ran, "db", installed.Pinned["db"], "12.3.3")
	if err != nil {
		t.Fatal(err)
	}
	if apart.GetEntry() != "mariadb" || apart.GetService() != "db" || !strings.Contains(string(apart.GetFile()), "image: mariadb:12.3.3") || !strings.Contains(string(apart.GetFile()), "data:") {
		t.Fatalf("pinned apart as %v:\n%s", apart, apart.GetFile())
	}
	pinned := map[string]*resourcev1.PinnedNeed{"db": apart}
	release := proto.CloneOf(e)
	release.Compose = regexp.MustCompile(`image: mariadb:\S+`).ReplaceAllString(release.GetCompose(), "image: mariadb:12.4.1")
	met, err := catalog.Meet(release, catalog.Ways(release, lookup), nil, pinned)
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := catalog.Need(release, met)
	if err != nil {
		t.Fatal(err)
	}
	file := upgraded.Entry.GetCompose()
	if !strings.Contains(file, "image: mariadb:12.3.3") || strings.Contains(file, "mariadb:12.4.1") {
		t.Errorf("the app's upgrade moved the shared MariaDB:\n%s", file)
	}
	if got := upgraded.Links["db"].GetService(); got != "db" {
		t.Errorf("the app reaches its database as %q", got)
	}
}

// An entry's own database whose need is named apart from its service, as a need
// "database" met by the entry's service "db", is found as that need's, pinned apart
// under its own name, and stays as it ran through the app's upgrades, its readers
// still waiting for it by that name (ADR 0084).
func TestAnOwnServerOfANeedNamedApartIsPinnedApart(t *testing.T) {
	e := wordpressNeeds(t)
	e.Needs[0].Name = "database"
	lookup := lookupBuiltIn(t)
	installed, err := catalog.Need(e, mustMeet(t, e, lookup))
	if err != nil {
		t.Fatal(err)
	}
	pin := &resourcev1.CatalogPin{File: []byte(e.GetCompose()), Needs: installed.Pinned}
	need, ok := catalog.NeedOf(pin, "db", catalogv1.Engine_ENGINE_MARIADB)
	if !ok || need != "database" {
		t.Fatalf("the entry's own db meets the need %q, %t", need, ok)
	}
	if _, ok := catalog.NeedOf(pin, "db", catalogv1.Engine_ENGINE_POSTGRESQL); ok {
		t.Error("a need of another engine was found")
	}
	ran, err := catalog.MetFile(e.GetCompose(), installed.Pinned)
	if err != nil {
		t.Fatal(err)
	}
	apart, err := catalog.PinApart(ran, "db", installed.Pinned[need], "12.3.3")
	if err != nil {
		t.Fatal(err)
	}
	pinned := map[string]*resourcev1.PinnedNeed{need: apart}
	pin.Needs = pinned
	if again, ok := catalog.NeedOf(pin, "db", catalogv1.Engine_ENGINE_MARIADB); !ok || again != need {
		t.Errorf("once pinned apart, db meets %q, %t", again, ok)
	}
	if file, err := catalog.MetFile(e.GetCompose(), pinned); err != nil || !strings.Contains(file, "\n  db:\n") || strings.Contains(file, "\n  database:\n") {
		t.Errorf("the file the install runs, pinned apart, is %v:\n%s", err, file)
	}
	release := proto.CloneOf(e)
	release.Compose = regexp.MustCompile(`image: mariadb:\S+`).ReplaceAllString(release.GetCompose(), "image: mariadb:12.4.1")
	met, err := catalog.Meet(release, catalog.Ways(release, lookup), nil, pinned)
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := catalog.Need(release, met)
	if err != nil {
		t.Fatal(err)
	}
	file := upgraded.Entry.GetCompose()
	if !strings.Contains(file, "image: mariadb:12.3.3") || strings.Contains(file, "mariadb:12.4.1") || !strings.Contains(file, "\n  db:\n") || strings.Contains(file, "\n  database:\n") {
		t.Errorf("the app's upgrade moved or renamed the shared MariaDB:\n%s", file)
	}
	if got := upgraded.Links[need].GetService(); got != "db" {
		t.Errorf("the app reaches its database as %q", got)
	}
}

func TestAValkeyPinnedApartBeforeItsCatalogEntryIsFound(t *testing.T) {
	pin := &resourcev1.CatalogPin{Needs: map[string]*resourcev1.PinnedNeed{
		"cache": {
			Engine:  resourcev1.LinkEngine_LINK_ENGINE_VALKEY,
			Entry:   "",
			Service: "valkey",
			File:    []byte("services:\n  valkey:\n    image: valkey/valkey:8.1\n"),
		},
	}}
	if need, ok := catalog.NeedOf(pin, "valkey", catalogv1.Engine_ENGINE_VALKEY); !ok || need != "cache" {
		t.Errorf("the saved Valkey meets %q, %t, want cache", need, ok)
	}
	if need, ok := catalog.NeedOf(pin, "valkey", catalogv1.Engine_ENGINE_REDIS); ok {
		t.Errorf("the saved Valkey meets %q as Redis", need)
	}
}

// A PostgreSQL on another server than the app's is a way where its across check
// says the app's server reaches it, holding its private name, and greyed with the
// check's why where it can't (ADR 0134).
func TestASharedServerOnAnotherServer(t *testing.T) {
	e := fromAnotherStore(t)
	e.Needs[0].Accepts = []*catalogv1.NeedAccept{{Engine: catalogv1.Engine_ENGINE_POSTGRESQL}, {Engine: catalogv1.Engine_ENGINE_MARIADB}}
	reach := []*dockwellv1.CatalogNeedReach{{FromServerId: "srv_1", FromServer: "web-1", ToServerId: "srv_2", ToServer: "vps-2", RttMicros: 800}}
	pg := catalog.Candidate{
		ServiceID: "svc_1", Service: "shared-db", Project: "data", Environment: "production", EnvironmentID: "env_DATA",
		Engine: catalogv1.Engine_ENGINE_POSTGRESQL, Version: "17.2", Servers: []string{"srv_2"}, ServerNames: []string{"vps-2"}, JoinsInPlace: true,
		Across: func(app string, servers []string, _ string) catalog.Across {
			if app != "Blog" || len(servers) != 1 || servers[0] != "srv_1" {
				t.Errorf("checked %s from %v", app, servers)
			}
			return catalog.Across{Reach: reach, Address: "10.112.16.10", PrivateName: "shared-db.production.data.dockwell.internal"}
		},
	}
	blocked := pg
	blocked.Service, blocked.ServiceID = "down-db", "svc_2"
	blocked.Across = func(string, []string, string) catalog.Across {
		return catalog.Across{Block: dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_PRIVATE_PATH, Why: "web-1 has no working path to vps-2, so Blog can't reach down-db"}
	}
	maria := pg
	maria.Service, maria.ServiceID, maria.Engine, maria.Version = "maria", "svc_3", catalogv1.Engine_ENGINE_MARIADB, "11.4.4"
	ways := catalog.WaysWith(e, lookupBuiltIn(t), []catalog.Candidate{pg, blocked, maria}, "srv_1")["db"]
	byChoice := map[string]catalog.Way{}
	for _, w := range ways {
		byChoice[w.Choice()] = w
	}
	if w := byChoice[pg.Choice()]; w.Why != "" || w.PrivateName != "shared-db.production.data.dockwell.internal" || w.Pin != "10.112.16.10" || len(w.Reach) != 1 || w.Service() != w.PrivateName {
		t.Fatalf("a reachable PostgreSQL on another server: %+v", w)
	}
	if w := byChoice[blocked.Choice()]; w.DatabaseBlock != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_PRIVATE_PATH || w.Why != "web-1 has no working path to vps-2, so Blog can't reach down-db" {
		t.Fatalf("one with no working path: %+v", w)
	}
	if w := byChoice[maria.Choice()]; w.Why != "" || w.PrivateName == "" || len(w.Reach) != 1 {
		t.Fatalf("a reachable MariaDB on another server: %+v", w)
	}
	met, err := catalog.Meet(e, map[string][]catalog.Way{"db": ways}, map[string]string{"db": pg.Choice()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := met["db"]
	w.Database, w.User, w.Password = "blog", "blog", "BLOG_DATABASE_PASSWORD"
	needed, err := catalog.Need(e, map[string]catalog.Way{"db": w})
	if err != nil {
		t.Fatal(err)
	}
	if l := needed.Links["db"]; l.GetPrivateName() != "shared-db.production.data.dockwell.internal" || l.GetService() != "shared-db" || l.GetMeetsEnvironment() != "env_DATA" {
		t.Fatalf("the link: %v", l)
	}
	host := ""
	for _, in := range needed.Entry.GetInputs() {
		if in.GetName() == "PANEL_DB_HOST" {
			host = in.GetDefaultValue()
		}
	}
	if host != "shared-db.production.data.dockwell.internal" {
		t.Fatalf("the app's host is %q", host)
	}
}

func TestSliceTwoSharedDatabaseNeeds(t *testing.T) {
	for _, tc := range []struct {
		engine catalogv1.Engine
		port   uint32
		native uint32
	}{
		{catalogv1.Engine_ENGINE_MYSQL, 3306, 0},
		{catalogv1.Engine_ENGINE_MARIADB, 3306, 0},
		{catalogv1.Engine_ENGINE_MONGODB, 27017, 0},
		{catalogv1.Engine_ENGINE_CLICKHOUSE, 8123, 9000},
	} {
		t.Run(tc.engine.String(), func(t *testing.T) {
			entry := fromAnotherStore(t)
			need := entry.GetNeeds()[0]
			need.Accepts = []*catalogv1.NeedAccept{{Engine: tc.engine}}
			candidate := catalog.Candidate{
				Service: "shared", Project: "data", Environment: "production", EnvironmentID: "env_DATA",
				Engine: tc.engine, Port: tc.port, NativePort: tc.native, Servers: []string{"srv_2"}, JoinsInPlace: true,
				Across: func(string, []string, string) catalog.Across {
					return catalog.Across{Address: "10.112.16.10", PrivateName: "shared.production.data.dockwell.internal"}
				},
			}
			ways := catalog.WaysWith(entry, lookupBuiltIn(t), []catalog.Candidate{candidate}, "srv_1")
			met, err := catalog.Meet(entry, ways, map[string]string{need.GetName(): candidate.Choice()}, nil)
			if err != nil {
				t.Fatal(err)
			}
			w := met[need.GetName()]
			if w.Port != tc.port || w.NativePort != tc.native || w.Service() != "shared.production.data.dockwell.internal" {
				t.Fatalf("the chosen way: %+v", w)
			}
			w.Database, w.User, w.Password = "blog", "blog", "BLOG_DATABASE_PASSWORD"
			met[need.GetName()] = w
			needed, err := catalog.Need(entry, met)
			if err != nil {
				t.Fatal(err)
			}
			link := needed.Links[need.GetName()]
			if link.GetService() != candidate.Service || link.GetUser() != "blog" ||
				link.GetDedicatedUser() != (tc.engine == catalogv1.Engine_ENGINE_CLICKHOUSE) {
				t.Fatalf("the managed link: %v", link)
			}
			for _, dsn := range []string{"pgsql:host={host};dbname={database}", "mysql:host={host};dbname={database}", "Data Source={host};Initial Catalog={database}"} {
				need.Sets = []*catalogv1.NeedSet{{Name: "PANEL_DB_URL", Part: catalogv1.Part_PART_URL, Template: dsn}}
				if !catalog.HasManagedEndpoint(need) {
					t.Fatalf("the host placeholder in %q was not recognized", dsn)
				}
			}
			need.Sets = []*catalogv1.NeedSet{{Name: "PANEL_DB_URL", Part: catalogv1.Part_PART_URL, Template: "mysql://{user}:{password}@literal/{database}?label={host}"}}
			if catalog.HasManagedEndpoint(need) {
				t.Fatal("an unrelated host placeholder cannot stand in for the endpoint")
			}
		})
	}
}

func TestRemoteCacheNeedRequiresAPrefixAndOneManagedEndpoint(t *testing.T) {
	for _, engine := range []catalogv1.Engine{catalogv1.Engine_ENGINE_REDIS, catalogv1.Engine_ENGINE_VALKEY} {
		need := &catalogv1.Need{Name: "cache", Sets: []*catalogv1.NeedSet{
			{Name: "CACHE_URL", Part: catalogv1.Part_PART_URL, Template: "redis://{user}:{password}@{host}:{port}"},
		}}
		if got, why := catalog.RemoteDatabaseBlock(need, engine); got != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_CACHE_KEY_PREFIX || why == "" {
			t.Errorf("%s without a prefix: %v %q", engine, got, why)
		}
		need.Sets = append(need.Sets, &catalogv1.NeedSet{Name: "CACHE_PREFIX", Part: catalogv1.Part_PART_KEY_PREFIX})
		if got, why := catalog.RemoteDatabaseBlock(need, engine); got != 0 || why != "" {
			t.Errorf("%s with a prefix and a managed host: %v %q", engine, got, why)
		}
		need.Sets[0].Template = "redis+sentinel://{user}:{password}@{host}:{port}/service"
		if got, why := catalog.RemoteDatabaseBlock(need, engine); got != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_CACHE_TOPOLOGY || why == "" {
			t.Errorf("%s with Sentinel discovery: %v %q", engine, got, why)
		}
		need.Sets[0].Template = "rediss://{user}:{password}@literal:6379/0?client={host}"
		if got, why := catalog.RemoteDatabaseBlock(need, engine); got != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_LINK_ENDPOINT || why == "" {
			t.Errorf("%s without a managed host: %v %q", engine, got, why)
		}
	}
}
