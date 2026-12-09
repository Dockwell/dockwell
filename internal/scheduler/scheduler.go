// SPDX-License-Identifier: AGPL-3.0-only

// Package scheduler decides which servers run a service's replicas, and says why
// for each (docs/adr/0118-a-small-scheduler-replicas-pools-cordon-and-drain.md).
// It's deliberately small, as the PRD's risks ask: spread, pools by label and
// pins, with no preemption and nothing it does on its own. A replica stays where
// it runs while its server may keep it; the rest go, one on each server, to those
// with the most free memory and CPU first. It reads nothing and keeps nothing:
// the revision engine gives it the fleet as it stands and the service as asked,
// and plans what it decides.
package scheduler

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/labels"
)

// MaxReplicas is the most replicas a service asks for, as a fleet is 2 to 250
// servers and each takes one at most.
const MaxReplicas = 250

// PoolKey is the label that names a server's pool: pool:web puts it in web.
const PoolKey = "pool"

// Server is one server of the fleet, as the scheduler reads it.
type Server struct {
	ID, Name string
	Labels   map[string]string
	// Cordoned takes no new replica; what runs there stays.
	Cordoned bool
	// Connected says its agent is connected now, so a step can reach it.
	Connected bool
	// Load is known: FreeBytes, MemoryFree and CPUFree say it, from its latest
	// sample.
	Known bool
	// FreeBytes is its memory free, in bytes, which ranks it: a big server half
	// full has more room than a small one mostly empty.
	FreeBytes uint64
	// MemoryFree and CPUFree are shares from 0 to 1.
	MemoryFree, CPUFree float64
	// Architecture is what its inventory says, such as "amd64", or empty.
	Architecture string
	// Services counts the services Dockwell runs there, as a last tie-break.
	Services int
}

// Ask is a service's placement as a change asks for it.
type Ask struct {
	// Service names it, in the reasons.
	Service string
	// Replicas is how many, one on each server.
	Replicas int
	// Selector is which servers may take one; empty is any.
	Selector labels.Selector
	// Current are the servers it runs on now, by ID.
	Current []string
	// Architectures are those it runs on; empty is any.
	Architectures []string
	// Leaving are servers it must leave, such as those a change drains: none of
	// them keeps or takes a replica.
	Leaving []string
	// Held are servers whose replica stays, if any of the current must go, such as
	// one a domain reaches it through until fleet ingress. Each says why.
	Held map[string]string
	// NoPath are servers with no working private path to a database the service
	// reads, each with that database's server, by name: none takes a replica, as
	// it couldn't reach it (ADR 0134). The database's own server may, as a reader
	// there joins the link network.
	NoPath map[string]string
	// Beside are servers that can't take a replica as it would be away from a
	// database it reads that only its own server reaches (ADR 0134): one in
	// another environment of an engine the private network doesn't carry yet, or
	// one whose address on its server isn't known yet.
	Beside map[string]Beside
}

// Beside is a database a replica must stay beside, on Server, by name: by its
// engine where Engine is set; by an agent, OldAgent by name, that can't keep a
// path to it; else as its server hasn't reported its address yet.
type Beside struct {
	Database, Engine, Server, OldAgent, Action string
	SameEnvironment, ReaderCheck, Cache        bool
}

// words are why a server away from b can't take a replica, as words after "is".
func (b Beside) words() (string, string, []string) {
	switch {
	case b.Cache:
		return fmt.Sprintf("away from %s, whose cache link can't be placed here", b.Database),
			CodeBeside, []string{b.Database, "", "cache"}
	case b.Engine != "" && b.SameEnvironment:
		return fmt.Sprintf("away from %s, a %s that needs a different connection across servers", b.Database, b.Engine),
			CodeBeside, []string{b.Database, b.Engine, "same_environment"}
	case b.Engine != "":
		return fmt.Sprintf("away from %s, a %s in another environment, which only its own server reaches", b.Database, b.Engine),
			CodeBeside, []string{b.Database, b.Engine}
	case b.OldAgent != "" && b.ReaderCheck:
		return fmt.Sprintf("away from %s, and the agent on %s can't check whether the app reaches it", b.Database, b.OldAgent),
			CodeOldAgent, []string{b.Database, b.OldAgent, "reader_check"}
	case b.OldAgent != "":
		return fmt.Sprintf("away from %s, and the agent on %s can't keep a port path", b.Database, b.OldAgent),
			CodeOldAgent, []string{b.Database, b.OldAgent}
	}
	return fmt.Sprintf("away from %s, whose address %s hasn't reported yet", b.Database, b.Server),
		CodeBesideUnknown, []string{b.Database, b.Server}
}

// Choice is a server the scheduler decided on, with why.
type Choice struct {
	Server, Name string
	Reason       string
	// Code and Args are Reason in parts, for a reader's own language: Code says
	// which reason (Code* below) and Args fill it in, in the order its constant
	// says. Empty where only Reason says it.
	Code string
	Args []string
}

// The reasons the scheduler gives, each as a code a panel words itself (#1049),
// with the Args each takes.
const (
	CodeDraining      = "draining"       // none
	CodeNotIn         = "not_in"         // the selector
	CodeCordoned      = "cordoned"       // none
	CodeArchUnknown   = "arch_unknown"   // none
	CodeArch          = "arch"           // its architecture, the service, then each architecture it runs on
	CodeOffline       = "offline"        // none
	CodeFewer         = "fewer"          // none
	CodeCordonedFirst = "cordoned_first" // none
	CodeFewerBusiest  = "fewer_busiest"  // its load: free bytes ("" when not known), free memory %, free CPU %
	CodeRunsAlready   = "runs_already"   // none
	CodeRunsCordoned  = "runs_cordoned"  // none
	CodeNew           = "new"            // the service, the selector or "", "known" or "", then its load
	CodeRuns          = "runs"           // none
	CodeMayTake       = "may_take"       // none
	CodeNoPath        = "no_path"        // the database's server
	CodeBeside        = "beside"         // the database, its engine
	CodeBesideUnknown = "beside_unknown" // the database, its server
	CodeOldAgent      = "old_agent"      // the database, the server whose agent can't keep a path
)

// Result is where a service's replicas go.
type Result struct {
	// Keep are the current servers that go on running one, Add those that start
	// one, and Remove those that stop theirs.
	Keep, Add, Remove []Choice
}

// Servers are the servers that run a replica once it's applied, sorted by ID.
func (r Result) Servers() []string {
	out := make([]string, 0, len(r.Keep)+len(r.Add))
	for _, c := range r.Keep {
		out = append(out, c.Server)
	}
	for _, c := range r.Add {
		out = append(out, c.Server)
	}
	slices.Sort(out)
	return out
}

// Changes reports whether any server gains or loses a replica.
func (r Result) Changes() bool { return len(r.Add) > 0 || len(r.Remove) > 0 }

// Verdict is one server, as the scheduler reads it for a service.
type Verdict struct {
	Server
	// Runs says it runs a replica now.
	Runs bool
	// Eligible says it may take a new replica; Why says why not, when it may not,
	// and WhyCode and WhyArgs say the same in parts, as Choice's Code and Args do.
	Eligible bool
	Why      string
	WhyCode  string
	WhyArgs  []string
	// Keeps says it runs a replica it may keep, as a cordoned server does.
	Keeps bool
}

// Refusal is a count the servers that may take one can't hold, or a replica
// that can't go, said as fact, consequence and fix. NoPath says a server was left
// out for having no private path to a database the service reads, whose fix is
// the private network's, not more servers (ADR 0134).
type Refusal struct {
	Message string
	NoPath  bool
	// Beside says a server was left out as it would be away from a database only
	// its own server reaches, whose fix is neither more servers nor the private
	// network (ADR 0134).
	Beside bool
}

func (r *Refusal) Error() string { return r.Message }

// Judge reads each server of the fleet for ask: whether it runs a replica, and
// whether it may take one, and why not. It keeps the fleet's order.
func Judge(ask Ask, fleet []Server) []Verdict {
	out := make([]Verdict, 0, len(fleet))
	for _, s := range fleet {
		v := Verdict{Server: s, Runs: slices.Contains(ask.Current, s.ID)}
		v.Why, v.WhyCode, v.WhyArgs = whyNotCoded(ask, s)
		v.Eligible = v.Why == ""
		v.Keeps = v.Runs && whyGoes(ask, s) == ""
		out = append(out, v)
	}
	return out
}

// whyNot is why server s may not take a new replica for ask, or "".
func whyNot(ask Ask, s Server) string {
	why, _, _ := whyNotCoded(ask, s)
	return why
}

// whyNotCoded is whyNot, with its code and args.
func whyNotCoded(ask Ask, s Server) (string, string, []string) {
	switch {
	case slices.Contains(ask.Leaving, s.ID):
		return "draining", CodeDraining, nil
	case !ask.Selector.Matches(s.Labels):
		return "not in " + ask.Selector.String(), CodeNotIn, []string{ask.Selector.String()}
	case s.Cordoned:
		return "cordoned", CodeCordoned, nil
	case !archFits(ask.Architectures, s.Architecture):
		if s.Architecture == "" {
			return "hasn't said its architecture yet", CodeArchUnknown, nil
		}
		return fmt.Sprintf("%s, and %s runs on %s alone", s.Architecture, ask.Service, strings.Join(ask.Architectures, " or ")),
			CodeArch, append([]string{s.Architecture, ask.Service}, ask.Architectures...)
	case !s.Connected:
		return "offline", CodeOffline, nil
	case ask.NoPath[s.ID] != "":
		return "no private path to " + ask.NoPath[s.ID], CodeNoPath, []string{ask.NoPath[s.ID]}
	case ask.Beside[s.ID].Database != "":
		return ask.Beside[s.ID].words()
	}
	return "", "", nil
}

// whyGoes is why a server that runs a replica can't keep it, or "": a cordon
// keeps what runs, and so does a server that's offline for now.
func whyGoes(ask Ask, s Server) string {
	why, _, _ := whyGoesCoded(ask, s)
	return why
}

// whyGoesCoded is whyGoes, with its code and args.
func whyGoesCoded(ask Ask, s Server) (string, string, []string) {
	switch {
	case slices.Contains(ask.Leaving, s.ID):
		return "draining", CodeDraining, nil
	case !ask.Selector.Matches(s.Labels):
		return "not in " + ask.Selector.String(), CodeNotIn, []string{ask.Selector.String()}
	case s.Architecture != "" && !archFits(ask.Architectures, s.Architecture):
		return fmt.Sprintf("%s, and %s runs on %s alone", s.Architecture, ask.Service, strings.Join(ask.Architectures, " or ")),
			CodeArch, append([]string{s.Architecture, ask.Service}, ask.Architectures...)
	}
	return "", "", nil
}

func archFits(want []string, has string) bool {
	return len(want) == 0 || slices.Contains(want, has)
}

// Place decides which servers run ask's replicas: each current one that may keep
// it, then new ones, spread one to a server, with the most free memory first,
// then the most free CPU, then the fewest services, then by name. Too many goes
// from the cordoned first, then the busiest. A count the fleet can't hold is a
// *Refusal.
func Place(ask Ask, fleet []Server) (Result, error) {
	if ask.Replicas < 1 || ask.Replicas > MaxReplicas {
		return Result{}, &Refusal{Message: fmt.Sprintf("%s asks for %s, and a service runs 1 to %d, one on each server. Ask for a count in that range", ask.Service, Replicas(ask.Replicas), MaxReplicas)}
	}
	byID := make(map[string]Server, len(fleet))
	for _, s := range fleet {
		byID[s.ID] = s
	}
	var res Result
	var kept []Server
	for _, id := range ask.Current {
		s, ok := byID[id]
		if !ok {
			continue // a server that left the fleet runs nothing of it any more
		}
		if why, code, args := whyGoesCoded(ask, s); why != "" {
			res.Remove = append(res.Remove, Choice{Server: s.ID, Name: s.Name, Reason: why, Code: code, Args: args})
			continue
		}
		kept = append(kept, s)
	}
	// Too many: the cordoned go first, then the busiest, and a held one last.
	if extra := len(kept) - ask.Replicas; extra > 0 {
		slices.SortStableFunc(kept, func(a, b Server) int {
			return cmp.Or(
				boolFirst(ask.Held[a.ID] == "", ask.Held[b.ID] == ""),
				boolFirst(a.Cordoned, b.Cordoned),
				compareLoad(a, b),
				strings.Compare(b.Name, a.Name),
			)
		})
		held := 0
		for _, s := range kept {
			if ask.Held[s.ID] != "" {
				held++
			}
		}
		for _, s := range kept[:extra] {
			if why := ask.Held[s.ID]; why != "" {
				return Result{}, &Refusal{Message: fmt.Sprintf("%s's replica on %s stays, as %s, so %s can't run fewer than %d. Keep %d, or move that first", ask.Service, s.Name, why, ask.Service, held, held)}
			}
			reason, code, args := "fewer replicas asked", CodeFewer, []string(nil)
			switch {
			case s.Cordoned:
				reason, code = "cordoned, so its replica goes first", CodeCordonedFirst
			case s.Known:
				reason, code, args = "fewer replicas asked, and it's the busiest: "+loadWords(s), CodeFewerBusiest, loadArgs(s)
			}
			res.Remove = append(res.Remove, Choice{Server: s.ID, Name: s.Name, Reason: reason, Code: code, Args: args})
		}
		kept = kept[extra:]
	}
	for _, s := range kept {
		reason, code := "runs a replica already", CodeRunsAlready
		if s.Cordoned {
			reason, code = "runs a replica already, which stays though it's cordoned", CodeRunsCordoned
		}
		res.Keep = append(res.Keep, Choice{Server: s.ID, Name: s.Name, Reason: reason, Code: code})
	}
	need := ask.Replicas - len(kept)
	if need <= 0 {
		sortChoices(res.Keep)
		sortChoices(res.Remove)
		return res, nil
	}
	// A server it runs on now is kept, or leaving it, so neither is where it goes.
	var free []Server
	for _, s := range fleet {
		if !slices.Contains(ask.Current, s.ID) && whyNot(ask, s) == "" {
			free = append(free, s)
		}
	}
	if len(free) < need {
		return Result{}, refuse(ask, fleet, len(kept)+len(free))
	}
	slices.SortStableFunc(free, func(a, b Server) int {
		return cmp.Or(-compareLoad(a, b), cmp.Compare(a.Services, b.Services), strings.Compare(a.Name, b.Name))
	})
	for _, s := range free[:need] {
		res.Add = append(res.Add, Choice{Server: s.ID, Name: s.Name, Reason: addReason(ask, s), Code: CodeNew, Args: addArgs(ask, s)})
	}
	sortChoices(res.Keep)
	sortChoices(res.Remove)
	return res, nil
}

// addReason is why s takes a new replica: what spread says, then its load.
func addReason(ask Ask, s Server) string {
	parts := []string{"no replica of " + ask.Service + " yet"}
	if len(ask.Selector) > 0 {
		parts = append(parts, "in "+ask.Selector.String())
	}
	if s.Known {
		parts = append(parts, loadWords(s))
	} else {
		parts = append(parts, "its load isn't known yet")
	}
	return strings.Join(parts, ", ")
}

// addArgs are addReason's Args: the service, the selector or "", and "known"
// with its load, or "" alone.
func addArgs(ask Ask, s Server) []string {
	selector := ""
	if len(ask.Selector) > 0 {
		selector = ask.Selector.String()
	}
	if !s.Known {
		return []string{ask.Service, selector, ""}
	}
	return append([]string{ask.Service, selector, "known"}, loadArgs(s)...)
}

// loadArgs are loadWords in parts: free bytes, or "" where not known, then free memory and CPU, each a percent.
func loadArgs(s Server) []string {
	free := ""
	if s.FreeBytes > 0 {
		free = strconv.FormatUint(min(s.FreeBytes, 1<<62), 10)
	}
	return []string{free, strconv.Itoa(percent(s.MemoryFree)), strconv.Itoa(percent(s.CPUFree))}
}

// loadWords says a server's free memory and CPU: "41% memory free, 80% CPU free".
func loadWords(s Server) string {
	if s.FreeBytes > 0 {
		return fmt.Sprintf("%s memory free (%d%%), %d%% CPU free", human.Size(int64(min(s.FreeBytes, 1<<62))), percent(s.MemoryFree), percent(s.CPUFree))
	}
	return fmt.Sprintf("%d%% memory free, %d%% CPU free", percent(s.MemoryFree), percent(s.CPUFree))
}

func percent(share float64) int {
	return int(math.Round(math.Max(0, math.Min(1, share)) * 100))
}

// refuse says why the fleet can't hold ask's replicas: how many servers may take
// one, which may not and why, and the fix.
func refuse(ask Ask, fleet []Server, may int) error {
	var nots []string
	noPath, capacity := false, false
	var keep, agents, actions []string
	unknown := false
	verdicts := Judge(ask, fleet)
	for i := range verdicts {
		v := &verdicts[i]
		switch {
		case v.Eligible || v.Runs:
		case v.WhyCode == CodeNoPath:
			noPath = true
			nots = append(nots, v.Name+" has no private path to "+v.WhyArgs[0])
		case v.WhyCode == CodeBeside, v.WhyCode == CodeBesideUnknown, v.WhyCode == CodeOldAgent:
			nots = append(nots, v.Name+" is "+v.Why)
			b := ask.Beside[v.ID]
			switch v.WhyCode {
			case CodeBeside:
				if b.Action != "" {
					action := strings.ToLower(b.Action[:1]) + b.Action[1:]
					if !slices.Contains(actions, action) {
						actions = append(actions, action)
					}
				} else if !slices.Contains(keep, b.Server) {
					keep = append(keep, b.Server)
				}
			case CodeOldAgent:
				if !slices.Contains(agents, b.OldAgent) {
					agents = append(agents, b.OldAgent)
				}
			default:
				unknown = true
			}
		default:
			capacity = true
			nots = append(nots, v.Name+" is "+v.Why)
		}
	}
	slices.Sort(nots)
	where := "server"
	if len(ask.Selector) > 0 {
		where = "server in " + ask.Selector.String()
	}
	msg := fmt.Sprintf("%s asks for %s, one on each server, and %s may take one, so it can't run %d", ask.Service, Replicas(ask.Replicas), servers(may), ask.Replicas)
	if len(nots) > 0 {
		msg += " (" + human.List(nots) + ")"
	}
	var cordoned []string
	for _, srv := range fleet {
		if srv.Cordoned && ask.Selector.Matches(srv.Labels) && !slices.Contains(ask.Current, srv.ID) {
			cordoned = append(cordoned, srv.Name)
		}
	}
	// Each reason a server was left out has its own fix; more servers fix only
	// the ones a server's capacity or state kept out.
	var fixes []string
	if capacity || !noPath && len(keep) == 0 && len(agents) == 0 && len(actions) == 0 && !unknown {
		if may == 0 {
			fixes = append(fixes, "add a "+where)
		} else {
			fixes = append(fixes, fmt.Sprintf("ask for %d", may), "add a "+where)
		}
		if len(cordoned) > 0 {
			fixes = append(fixes, "uncordon "+human.Either(cordoned))
		}
	}
	if len(keep) > 0 {
		fixes = append(fixes, fmt.Sprintf("keep %s on %s", ask.Service, human.List(keep)))
	}
	fixes = append(fixes, actions...)
	if len(agents) > 0 {
		fixes = append(fixes, "update the agent on "+human.List(agents))
	}
	if unknown {
		fixes = append(fixes, "try again in a minute")
	}
	if noPath || unknown {
		fixes = append(fixes, "open the private network to repair its paths")
	}
	fix := strings.Join(fixes, ", or ")
	return &Refusal{Message: msg + ". " + strings.ToUpper(fix[:1]) + fix[1:], NoPath: noPath, Beside: len(keep) > 0 || len(agents) > 0 || len(actions) > 0 || unknown}
}

// Replicas says a count of them: "1 replica", "3 replicas".
func Replicas(n int) string {
	if n == 1 {
		return "1 replica"
	}
	return fmt.Sprintf("%d replicas", n)
}

func servers(n int) string {
	switch n {
	case 0:
		return "no server"
	case 1:
		return "1 server"
	}
	return fmt.Sprintf("%d servers", n)
}

// compareLoad orders a before b when it's busier: a known load before an unknown
// one, then less free memory, then less free CPU.
func compareLoad(a, b Server) int {
	if a.Known != b.Known {
		// An unknown load is ranked as the least free, so a known server goes first.
		if a.Known {
			return 1
		}
		return -1
	}
	// Free bytes first, rounded to 64 MiB so a sample's jitter doesn't decide, then
	// the share, for servers whose bytes aren't known, then CPU.
	return cmp.Or(cmp.Compare(a.FreeBytes>>26, b.FreeBytes>>26), cmp.Compare(percent(a.MemoryFree), percent(b.MemoryFree)), cmp.Compare(percent(a.CPUFree), percent(b.CPUFree)))
}

// boolFirst orders true before false.
func boolFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

func sortChoices(c []Choice) {
	slices.SortFunc(c, func(a, b Choice) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Server, b.Server))
	})
}

// Pools are the pools the fleet's servers are in, by their pool label, sorted.
func Pools(fleet []Server) []string {
	var out []string
	for _, s := range fleet {
		if p := s.Labels[PoolKey]; p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}
