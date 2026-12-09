// SPDX-License-Identifier: AGPL-3.0-only

package scheduler_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/scheduler"
)

func srv(id string, memory, cpu float64, set ...string) scheduler.Server {
	s := scheduler.Server{ID: id, Name: id, Connected: true, Known: true, MemoryFree: memory, CPUFree: cpu, Architecture: "amd64", Labels: map[string]string{}}
	for _, l := range set {
		switch l {
		case "cordoned":
			s.Cordoned = true
		case "offline":
			s.Connected = false
		case "unknown":
			s.Known = false
		case "arm64":
			s.Architecture = "arm64"
		default:
			k, v, err := labels.Parse(l)
			if err != nil {
				panic(err)
			}
			s.Labels[k] = v
		}
	}
	return s
}

// webPool is the selector pool:web.
func webPool(t *testing.T) labels.Selector {
	t.Helper()
	out, err := labels.ParseSelector("pool:web")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// names are the servers chosen, in the order the scheduler ranked them: the best first.
func names(c []scheduler.Choice) []string {
	out := make([]string, len(c))
	for i := range c {
		out[i] = c[i].Name
	}
	return out
}

func reasons(c []scheduler.Choice) []string {
	out := make([]string, len(c))
	for i := range c {
		out[i] = c[i].Name + ": " + c[i].Reason
	}
	return out
}

func TestPlace(t *testing.T) {
	fleet := []scheduler.Server{
		srv("web-1", 0.20, 0.50, "pool:web"),
		srv("web-2", 0.41, 0.80, "pool:web"),
		srv("web-3", 0.60, 0.10, "pool:web"),
		srv("db-1", 0.90, 0.90, "pool:db"),
	}
	tests := []struct {
		name           string
		ask            scheduler.Ask
		fleet          []scheduler.Server
		keep, add, rem []string
		reasons        []string // of Add, then Remove
		refused        string
	}{
		{
			name: "auto spreads to the most free memory first",
			ask:  scheduler.Ask{Service: "api", Replicas: 2},
			add:  []string{"db-1", "web-3"},
			reasons: []string{
				"db-1: no replica of api yet, 90% memory free, 90% CPU free",
				"web-3: no replica of api yet, 60% memory free, 10% CPU free",
			},
		},
		{
			name: "a pool keeps to its servers",
			ask:  scheduler.Ask{Service: "api", Replicas: 2, Selector: webPool(t)},
			add:  []string{"web-3", "web-2"},
			reasons: []string{
				"web-3: no replica of api yet, in pool:web, 60% memory free, 10% CPU free",
				"web-2: no replica of api yet, in pool:web, 41% memory free, 80% CPU free",
			},
		},
		{
			name: "what runs stays where it may, and only the rest is placed",
			ask:  scheduler.Ask{Service: "api", Replicas: 3, Current: []string{"web-1"}},
			keep: []string{"web-1"},
			add:  []string{"db-1", "web-3"},
		},
		{
			name: "a cordoned server keeps its replica and takes no new one",
			ask:  scheduler.Ask{Service: "api", Replicas: 2, Current: []string{"web-1"}},
			fleet: []scheduler.Server{
				srv("web-1", 0.2, 0.5, "cordoned"),
				srv("web-2", 0.9, 0.9, "cordoned"),
				srv("web-3", 0.5, 0.5),
			},
			keep: []string{"web-1"},
			add:  []string{"web-3"},
		},
		{
			name: "scaling down takes the cordoned first, then the busiest",
			ask:  scheduler.Ask{Service: "api", Replicas: 1, Current: []string{"web-1", "web-2", "web-3"}},
			fleet: []scheduler.Server{
				srv("web-1", 0.2, 0.5),
				srv("web-2", 0.9, 0.9, "cordoned"),
				srv("web-3", 0.5, 0.5),
			},
			keep:    []string{"web-3"},
			rem:     []string{"web-1", "web-2"},
			reasons: []string{"web-1: fewer replicas asked, and it's the busiest: 20% memory free, 50% CPU free", "web-2: cordoned, so its replica goes first"},
		},
		{
			name: "a held replica stays as others go",
			ask:  scheduler.Ask{Service: "api", Replicas: 1, Current: []string{"web-1", "web-3"}, Held: map[string]string{"web-1": "example.com reaches it there"}},
			keep: []string{"web-1"},
			rem:  []string{"web-3"},
		},
		{
			name:    "a held replica can't go",
			ask:     scheduler.Ask{Service: "api", Replicas: 1, Current: []string{"web-1", "web-3"}, Held: map[string]string{"web-1": "a", "web-3": "b"}},
			refused: "api's replica on ",
		},
		{
			name:    "a selector that no longer matches moves it",
			ask:     scheduler.Ask{Service: "api", Replicas: 1, Current: []string{"db-1"}, Selector: webPool(t)},
			add:     []string{"web-3"},
			rem:     []string{"db-1"},
			reasons: []string{"web-3: no replica of api yet, in pool:web, 60% memory free, 10% CPU free", "db-1: not in pool:web"},
		},
		{
			name: "a drained server leaves, and isn't where it goes",
			ask:  scheduler.Ask{Service: "api", Replicas: 2, Current: []string{"web-2", "web-3"}, Leaving: []string{"web-3"}},
			keep: []string{"web-2"},
			add:  []string{"db-1"},
			rem:  []string{"web-3"},
		},
		{
			name: "offline, another architecture and an unknown load",
			ask:  scheduler.Ask{Service: "api", Replicas: 2, Architectures: []string{"amd64"}},
			fleet: []scheduler.Server{
				srv("a", 0.9, 0.9, "offline"),
				srv("b", 0.9, 0.9, "arm64"),
				srv("c", 0, 0, "unknown"),
				srv("d", 0.1, 0.1),
			},
			add:     []string{"d", "c"},
			reasons: []string{"d: no replica of api yet, 10% memory free, 10% CPU free", "c: no replica of api yet, its load isn't known yet"},
		},
		{
			name:    "more than the servers that may",
			ask:     scheduler.Ask{Service: "api", Replicas: 4, Selector: webPool(t)},
			fleet:   []scheduler.Server{srv("web-1", 1, 1, "pool:web"), srv("web-2", 1, 1, "pool:web", "cordoned"), srv("web-3", 1, 1, "pool:web", "offline"), srv("db-1", 1, 1)},
			refused: "api asks for 4 replicas, one on each server, and 1 server may take one, so it can't run 4 (db-1 is not in pool:web, web-2 is cordoned and web-3 is offline). Ask for 1, or add a server in pool:web",
		},
		{
			name:    "none may",
			ask:     scheduler.Ask{Service: "api", Replicas: 1},
			fleet:   []scheduler.Server{srv("web-1", 1, 1, "cordoned")},
			refused: "api asks for 1 replica, one on each server, and no server may take one, so it can't run 1 (web-1 is cordoned). Add a server, or uncordon web-1",
		},
		{
			name:    "a count out of range",
			ask:     scheduler.Ask{Service: "api", Replicas: 0},
			refused: "a service runs 1 to 250",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fleet
			if f == nil {
				f = fleet
			}
			res, err := scheduler.Place(tt.ask, f)
			if tt.refused != "" {
				var r *scheduler.Refusal
				if !errors.As(err, &r) || !strings.Contains(err.Error(), tt.refused) {
					t.Fatalf("Place = %v, want a refusal with %q", err, tt.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := names(res.Keep); !slices.Equal(got, nonNil(tt.keep)) {
				t.Errorf("keep %v, want %v", got, tt.keep)
			}
			if got := names(res.Add); !slices.Equal(got, nonNil(tt.add)) {
				t.Errorf("add %v, want %v", got, tt.add)
			}
			if got := names(res.Remove); !slices.Equal(got, nonNil(tt.rem)) {
				t.Errorf("remove %v, want %v", got, tt.rem)
			}
			if tt.reasons != nil {
				got := append(reasons(res.Add), reasons(res.Remove)...)
				if !slices.Equal(got, tt.reasons) {
					t.Errorf("reasons\n%q\nwant\n%q", got, tt.reasons)
				}
			}
			if n := len(res.Servers()); n != tt.ask.Replicas {
				t.Errorf("%d servers run it, want %d", n, tt.ask.Replicas)
			}
		})
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// A big server half full has more room than a small one mostly empty: free bytes
// rank first, and the reason says both.
func TestPlaceRanksByFreeBytes(t *testing.T) {
	small := srv("small", 0.51, 0.9)
	small.FreeBytes = 1 << 29 // 512 MiB of 1 GiB
	big := srv("big", 0.50, 0.1)
	big.FreeBytes = 32 << 30 // 32 GiB of 64 GiB
	res, err := scheduler.Place(scheduler.Ask{Service: "api", Replicas: 1}, []scheduler.Server{small, big})
	if err != nil {
		t.Fatal(err)
	}
	if got := reasons(res.Add); !slices.Equal(got, []string{"big: no replica of api yet, 32 GB memory free (50%), 10% CPU free"}) {
		t.Errorf("Place chose %q", got)
	}
}

func TestJudgeSaysWhyNot(t *testing.T) {
	ask := scheduler.Ask{Service: "api", Selector: webPool(t), Current: []string{"a"}, Leaving: []string{"d"}}
	got := scheduler.Judge(ask, []scheduler.Server{
		srv("a", 1, 1, "pool:web", "cordoned"),
		srv("b", 1, 1, "pool:web"),
		srv("c", 1, 1),
		srv("d", 1, 1, "pool:web"),
	})
	want := []struct {
		runs, eligible bool
		why            string
	}{{true, false, "cordoned"}, {false, true, ""}, {false, false, "not in pool:web"}, {false, false, "draining"}}
	for i, w := range want {
		if got[i].Runs != w.runs || got[i].Eligible != w.eligible || got[i].Why != w.why {
			t.Errorf("%s: runs %v eligible %v why %q, want %+v", got[i].Name, got[i].Runs, got[i].Eligible, got[i].Why, w)
		}
	}
}

func TestPools(t *testing.T) {
	got := scheduler.Pools([]scheduler.Server{srv("a", 1, 1, "pool:web"), srv("b", 1, 1, "pool:db"), srv("c", 1, 1, "pool:web"), srv("d", 1, 1)})
	if !slices.Equal(got, []string{"db", "web"}) {
		t.Errorf("Pools = %v", got)
	}
}

// Each reason comes with its code and args, so a panel can say it in its reader's language (#1049).
func TestReasonsHaveCodes(t *testing.T) {
	ask := scheduler.Ask{Service: "api", Replicas: 2, Current: []string{"a", "b", "c"}, Architectures: []string{"amd64"}}
	fleet := []scheduler.Server{
		srv("a", 0.5, 0.5),
		srv("b", 0.2, 0.3),
		srv("c", 0.6, 0.6, "arm64"),
		srv("d", 0.9, 0.9, "offline"),
	}
	res, err := scheduler.Place(ask, fleet)
	if err != nil {
		t.Fatal(err)
	}
	codes := func(c []scheduler.Choice) []string {
		out := make([]string, len(c))
		for i := range c {
			out[i] = c[i].Name + ":" + c[i].Code + ":" + strings.Join(c[i].Args, ",")
		}
		return out
	}
	if got, want := codes(res.Keep), []string{"a:runs_already:", "b:runs_already:"}; !slices.Equal(got, want) {
		t.Errorf("keep %v, want %v", got, want)
	}
	if got, want := codes(res.Remove), []string{"c:arch:arm64,api,amd64"}; !slices.Equal(got, want) {
		t.Errorf("remove %v, want %v", got, want)
	}
	v := scheduler.Judge(ask, fleet)
	if v[3].WhyCode != scheduler.CodeOffline || v[3].Why != "offline" {
		t.Errorf("d: %q %q, want offline", v[3].WhyCode, v[3].Why)
	}
	grow, err := scheduler.Place(scheduler.Ask{Service: "api", Replicas: 2, Current: []string{"a"}}, []scheduler.Server{srv("a", 0.5, 0.5), srv("b", 0.41, 0.8), srv("c", 0.1, 0.1, "unknown")})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := codes(grow.Add), []string{"b:new:api,,known,,41,80"}; !slices.Equal(got, want) {
		t.Errorf("add %v, want %v", got, want)
	}
	shrink, err := scheduler.Place(scheduler.Ask{Service: "api", Replicas: 1, Current: []string{"a", "b"}}, []scheduler.Server{srv("a", 0.5, 0.5), srv("b", 0.1, 0.2)})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := codes(shrink.Remove), []string{"b:fewer_busiest:,10,20"}; !slices.Equal(got, want) {
		t.Errorf("remove %v, want %v", got, want)
	}
}

// A server with no working private path to a database the service reads takes no
// replica of it, and says why; the database's own server may (ADR 0134).
func TestNoPrivatePathTakesNoReplica(t *testing.T) {
	ask := scheduler.Ask{Service: "blog", Replicas: 1, NoPath: map[string]string{"c": "vps-2"}}
	got := scheduler.Judge(ask, []scheduler.Server{srv("c", 1, 1), srv("vps-2", 0.1, 0.1)})
	if got[0].Eligible || got[0].Why != "no private path to vps-2" || got[0].WhyCode != scheduler.CodeNoPath || !slices.Equal(got[0].WhyArgs, []string{"vps-2"}) {
		t.Errorf("a server with no path: %+v", got[0])
	}
	if !got[1].Eligible {
		t.Errorf("the database's own server: %+v", got[1])
	}
	res, err := scheduler.Place(ask, []scheduler.Server{srv("c", 1, 1), srv("vps-2", 0.1, 0.1)})
	if err != nil || len(res.Add) != 1 || res.Add[0].Name != "vps-2" {
		t.Errorf("Place chose %+v, %v", res, err)
	}
}

// A reader kept beside its database says why, and each refusal gives its own fix,
// never more servers, which don't help (ADR 0134, the review's H4 and L5): a
// database only its own server reaches keeps the reader there, one whose address
// isn't known yet asks for a minute, and an agent that can't keep a port path asks
// for its update. The refusal says it's one of these, so a drain words its own.
func TestAReaderBesideItsDatabaseSaysWhyAndItsOwnFix(t *testing.T) {
	fleet := []scheduler.Server{srv("srv_A", 0.1, 0.1), srv("srv_B", 1, 1)}
	for _, c := range []struct {
		name   string
		beside scheduler.Beside
		why    string
		code   string
		fix    string
	}{
		{
			"engine",
			scheduler.Beside{Database: "db", Engine: "MySQL", Server: "srv_A"},
			"away from db, a MySQL in another environment, which only its own server reaches", scheduler.CodeBeside, "Keep web on srv_A",
		},
		{
			"unknown",
			scheduler.Beside{Database: "db", Server: "srv_A"},
			"away from db, whose address srv_A hasn't reported yet", scheduler.CodeBesideUnknown, "Try again in a minute, or open the private network to repair its paths",
		},
		{
			"old_agent",
			scheduler.Beside{Database: "db", Server: "srv_A", OldAgent: "srv_B"},
			"away from db, and the agent on srv_B can't keep a port path", scheduler.CodeOldAgent, "Update the agent on srv_B",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			ask := scheduler.Ask{Service: "web", Replicas: 2, Current: []string{"srv_A"}, Beside: map[string]scheduler.Beside{"srv_B": c.beside}}
			got := scheduler.Judge(ask, fleet)
			if got[1].Eligible || got[1].Why != c.why || got[1].WhyCode != c.code {
				t.Errorf("srv_B: %+v", got[1])
			}
			_, err := scheduler.Place(ask, fleet)
			var r *scheduler.Refusal
			if !errors.As(err, &r) || !r.Beside || r.NoPath || !strings.HasSuffix(r.Message, ". "+c.fix) {
				t.Errorf("the refusal: %v", err)
			}
		})
	}
}
