# 0144. Trace a request, computed, and the Ingress tab

- Status: Proposed
- Date: 2026-12-19
- Revised: 2026-12-19, after review round 1: the live trace moves to a later record, with the review's three findings on it as that record's requirements; the computed trace waits for #1275's guard on DNS reads and has a deadline, partial results, shared lookups and limits, exact route matching, and its unknowns named.
- Revised: 2026-12-19, after review round 2: servers that join and `no_ingress` move to a later record, with the review's findings as its requirements, and their numbers and migration are freed; the trace shows a certificate's names only for domains the caller may read, its holder resolved as `keyFor` does; delivery is read from the delivery record, not the approval; fleet statuses come from one bounded, timestamped cache and DNS from one reader shared with owner-kept records; the limits are atomic counters per user and per install.
- Amends [ADR 0120](0120-fleet-ingress.md) (its deferred "Trace a request" and "an Ingress tab on Domains"; "A server that joins" stays deferred, below).
- Builds on [ADR 0070](0070-redirects-from-one-domain-to-another.md), [ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md), [ADR 0127](0127-paths-for-the-private-network.md), [ADR 0129](0129-fleet-upstream-identity-and-live-upstreams.md), [ADR 0138](0138-moving-a-live-fleet-domain-between-dns-providers.md), [ADR 0141](0141-log-and-metric-drains.md) and [ADR 0143](0143-fleet-domains-at-any-dns-provider.md).

## Context

The PRD's fleet routing section ends with **Seeing it**: "In fleet mode the Domains page adds an Ingress tab and a traffic path per domain: records, ingress servers with their share of requests, and the replicas behind them. Trace a request shows the DNS answer, ingress, route and replica for any URL." ADR 0120 built the traffic path and deferred the rest, with a third gap: a server that joins after a fleet domain was planned isn't made ingress for it until someone plans the domain again.

This record decides the two parts that only read: a trace computed from Dockwell's own state, and the Ingress tab. Both change nothing and send nothing to an app. A live trace and servers that join each change what runs or what DNS says; review found enough in each to give them records of their own (Out of scope, below).

What main has at `be9b30a86`:

- **The traffic path.** `DomainService.GetTrafficPath` and `ListTrafficPaths` (`internal/control/domains/fleet.go`) give, per fleet domain, the entry (records with their server, withdrawn or held, or the owner's records of ADR 0143), each ingress server with whether it serves and why not (`ingressProblem`), the routes, each replica with its health, draining and share, and the servers awaited. Reading needs the viewer role on the domain (`checkDomainRole(..., store.RoleViewer)`). Each call asks every involved server for its fleet status afresh (`fetchRawStatuses`).
- **Shares** are of connections open to each upstream address, read from the kernel (`Caddy.InFlight`, `internal/ingress/caddy/caddy.go`), sampled every 2 s and summed over five minutes by address (`internal/ingress/fleet.go`). Each route's status (`FleetUpstreamStatus.sampled`) reports its upstreams' sums, so an upstream two routes share is reported under both. Nothing counts requests served or requests per minute, and ADR 0141's access log is on only while a drain sends it.
- **Whether a server serves a domain** is the record keeper's look: an HTTPS GET with the domain's name to the server's public address, per family, every 5 s (`fleetingress.ProbeDomain`, `Records.FamilyStanding`). It keeps a yes or no, nothing of the certificate the server presented.
- **Certificates.** A server's own certificate by DNS-01 can name domains of several projects (`want.Serves` and `Projects` in `internal/control/certificates/manager.go`). Which certificate a route takes on a server is `revision.keyFor`'s choice (`internal/revision/certificates.go`): the fleet holder for an owner-kept fleet domain, a shared certificate that serves the name (`certificate.Serving`), the fleet certificate for a fleet route, or the server's own. Approval of a key for a server is `KeysConfirmed`; delivery is recorded apart, as the agent says it took the key (`given.Delivered` in `certificates.given`, `recordDelivered` in `internal/control/certificates/deliver.go`).
- **Which route answers a path** is `route.answering` (`internal/resource/route/redirect.go`), the longest path, by exact host; ADR 0070's loop check follows it up to four hops. Route domains are never wildcards (`route.CheckDomain`). A route also answers without its app: a sign-in gate (`SignIn`, `Users`), an address rule (`Allow`), a rate limit (`RouteRateLimit`), each a handler in Caddy before the proxy.
- **Public DNS** is read through ADR 0138's `DelegationReader` (`internal/control/dnsproviders/delegation.go`). Outside tests, `checkDialTarget` lets it dial any address, a private one too, as a zone's delegation names it: #1275. ADR 0143's owner-kept records read A and AAAA through it in `OwnerDNS.Check` (`internal/control/fleetingress/owner_dns.go`), throttled per domain.
- **The design** has both: `design/mocks/Domain-Traffic.dc.html` (its `#trace` panel), `design/mocks/Ingress.dc.html` and `design/mocks/Domains-Fleet.dc.html` (the **Domains** and **Ingress** tabs).

## Decision

### 1. Trace a request, computed

#### What it shows

For a URL, one result and the path behind it, from Dockwell's own state and a reading of public DNS. It sends no request to any app.

1. **DNS:** what public DNS answers for the host, per family, from the zone's delegated nameservers (`AuthoritativeLookup`, `RD=0`), each address mapped to the server it's assigned to. An address that isn't any server's is shown as such. A domain behind Cloudflare's proxy says so, and its ingress servers are those in Dockwell's records.
2. **Ingress:** each server the answer reaches, with whether it serves the domain by the record keeper's last look per family (`FamilyStanding`), and why not (`ingressProblem`).
3. **Certificate:** the certificate the route takes on that server, its holder resolved as `keyFor` resolves it (owner-kept fleet holder, a shared certificate that serves the name, the fleet certificate, or the server's own), with its expiry, and per server:
   - **approved:** whether an admin confirmed that server's key (`KeysConfirmed`), or it waits (`OwnerDnsServer.waiting_for_key`);
   - **delivered:** whether that server's agent said it took the current key, from the delivery record (`given.Delivered` for the holder's current serial), never inferred from the approval.
   **Names only for domains the caller may read.** A server's own certificate and a shared one can name other projects' domains. The trace lists, of the certificate's names, those that are domains of routes the caller may read, and nothing of the rest, not even how many. The same filter applies to its holder: a shared certificate is shown by name only to an install admin, as `CertificateInfo` is; to others it's "a shared certificate".
   Which certificate a server actually presents is unknown: the record keeper's look passing says only that it presented a valid one for the name.
4. **Route:** the route that answers the path, by `route.answering`, exact host only. Its own answers come first and are told apart from the app: a sign-in gate, an address rule and a rate limit are the route's, never a replica's. A redirect (ADR 0070), the handover's included, shows where it sends and with which status, and is followed to a domain Dockwell serves that the caller can read, up to four hops, each hop checked for the caller's rights before it's read. Plain `http://` shows Caddy's 308 to HTTPS first.
5. **Replica:** for a route that proxies, the replicas that ingress lists by its last fleet status, the balancing rule (least connections, same region first, or sticky), and the path to each: on the same server, or over the private network by the pair's selected path (ADR 0127).

**What it can't know, and says so.** Which replica a given request gets ("one of 2 replicas in fra-1, the one with the fewest connections"); what the app answers; which certificate a server presents; a server whose status is older than the cache allows (below), shown with its age; and DNS when no reading is conclusive (ADR 0143's "Can't tell"). Each is shown as unknown, never as passing.

A trace works for any domain Dockwell serves that the caller can read, on one server or many. It's offered where Traffic path is (the domain's row and its sheet) and from the Domains page's command bar, which takes any URL and finds its domain.

#### What it never does

- **It reads DNS only through a guarded reader.** The trace's DNS reading needs #1275: `DelegationReader` refusing, at dial, loopback, private, link-local and the mesh's ranges (`netguard.RefusesMeshAtDial`) for every nameserver a delegation names. Until #1275 lands, the trace starts no reading: its DNS step shows the records Dockwell keeps and the last stored reading (ADR 0143's `owner_dns_addresses` and the domain's last conclusive reading), marked as such. A test fails if the trace calls a reader without the guard.
- **It dials nothing else.** No HTTP request, no TCP connection, no system resolver. The URL's host must be a domain of a route the caller can read; otherwise it's refused before anything is read: "Dockwell doesn't serve shop.example.net. Trace a domain from your Domains list." A URL with user info, another scheme, or a port other than 80 or 443 is refused, each saying so. A test fails if the trace's code path builds an `http.Client` or `net.Dialer`.
- **It reveals nothing a viewer can't already see.** Server names, path kinds and replicas are what Traffic path shows a viewer. Fleet and mesh addresses and a pair's endpoints are shown to install admins alone, as `shownConflict` limits range conflicts. Certificate names are filtered as above.
- **It keeps nothing.** A trace isn't stored or audited, as it changes nothing and sends nothing to the app.

#### Where its readings come from

- **Fleet statuses: one cache, bounded and timestamped.** `fetchRawStatuses` asks every server on each call. A cache in front of `View.Status` (`fleetingress.StatusCache`) keeps, per server, the last result and when it was read: at most one entry per server in the fleet, dropped when the server leaves. A result younger than 2 s, the agent's own sampling period, is served from the cache; an older one is read again, one read per server in flight, which every caller waiting for it shares. A read that fails or exceeds the status wait keeps the last result, marked with its time, and a result older than 30 s reads as unknown. `GetTrafficPath`, `ListTrafficPaths`, the trace and `ListIngress` all read through it, so a trace asks no server anything a Traffic path open beside it just asked.
- **DNS: one reader, shared with owner-kept records.** A reading of a domain's A and AAAA (`fleetingress.PublicReading`) sits below `OwnerDNS.Check`, which moves onto it: one reading per domain in flight, which every caller waiting for it shares, its result kept 10 s, ADR 0143's throttle of **Check again** applied once for both. It reads through the guarded reader alone.

#### Deadline and limits

- **A deadline of 5 s,** with what's known by then. A step that hasn't answered reads "Still reading" with **Trace again**; the result is the first failing step among those that answered, or "Couldn't read DNS in time" when DNS hasn't.
- **Limits, enforced on the control plane.** A trace that would start a DNS reading or a status read counts against two sliding one-minute windows: 20 per person, keyed by the user's ID, not the session or token, so a person's API tokens and browser tabs share one count; and 120 for the install. Both are atomic counters, checked and incremented together under one lock before anything is read, so concurrent calls can't pass a limit between them. A trace served wholly from the caches counts against neither.
- **A capped trace still answers,** from the caches alone, starting no reading. Its response says it's capped and until when (`RequestTrace.limited_until`), and the panel says "This uses DNS as read at 14:31. Trace again after 14:32." on the DNS step.

#### One result a person can act on

The result is one line: the first step that fails, in the order DNS, ingress, certificate, route, replica, saying how many servers share it. With nothing failing: "Goes through 5 servers to 3 replicas". Below it the steps, for one ingress at a time, with a picker of the others ("Through web-2"), the first failing one first.

| Step | Fact | Consequence | Fix, as the action |
| --- | --- | --- | --- |
| DNS | "DNS doesn't answer for example.com." | "Visitors can't find it." | **Open Traffic path** |
| DNS | "DNS sends example.com to 198.51.100.7, which isn't one of your servers." | "Some visitors' requests fail there." | "Remove 198.51.100.7 from example.com's DNS." with **Copy records** for owner-kept records |
| DNS | "DNS doesn't point at web-3 yet." | "Visitors reach the other servers only." | **Open Traffic path** |
| Ingress | "web-3 is down." | "Visitors DNS sends there fail until its records are out, within 30 s." | The server state's own fix (`ServerStateFixButton`) |
| Ingress | "web-2 doesn't serve example.com at 203.0.113.12." | "Its records are out of DNS until it does." | The reason's own fix, by `ingressProblem` |
| Certificate | "web-3 is waiting for example.com's certificate." | "It serves no visitors for it until it has it." | **Send web-3 the certificate** (install admin, passkey) |
| Certificate | "web-3 hasn't taken example.com's current certificate yet." | "It may still present the one before." | **Open Traffic path** |
| Certificate | "example.com's certificate expires on 2 Jan and hasn't renewed." | "Visitors get a warning after that." | **Open Traffic path** (its renewal) |
| Route | "No route of example.com answers /api." | "Visitors get the proxy's not-found page there." | **Add route** |
| Route | "example.com asks visitors to sign in first." | "Signed-in visitors go on to storefront-web." | None |
| Route | "example.com/admin answers only listed addresses." | "Other visitors get 403." | None |
| Replica | "web-2 has no replica of storefront-web it can reach." | "Visitors sent to web-2 get 502." | The replica problem's own fix (`replicaProblem.tsx`), such as **Turn on the private network** |
| Replica | "web-2 reaches replicas on other servers by relay." | "Requests there take longer." | **Open the private network** |

### 2. The Ingress tab on Domains

In fleet mode, two servers or more, the Domains page gets the mock's two tabs: **Domains** and **Ingress**. With one server neither shows. Ingress is one row per server that's on at least one fleet route or awaited by one (a card on a phone):

- **The server**, its region and its public addresses.
- **Its state**, one of: Serving (every fleet domain it's on), Serving some (how many of how many), Not serving (with `ingressProblem`'s reason), Leaving (ADR 0143 section 6, with when it stops), and Unknown (its status in the cache is older than 30 s, shown with its age). Unknown is never counted as serving.
- **Its share**, "Share of connections, last 5 min": its connections over every ingress server's, for the fleet domains the caller can read. Each connection sample is counted once per ingress server and upstream address before summing, so an upstream that several routes or domains share isn't counted for each. It's the measure `TrafficIngress.share` already uses, which counts connections, not requests.
- **Its domains**: how many, opening the list, each with whether that server serves it.
- **What it needs**, at most one action, by the first that applies: **Bring back** (down), **Update agent** (`TRAFFIC_PROBLEM_OLD_AGENT`), **Send certificate** (a key waits for an admin's passkey, ADR 0143's existing delivery), **Turn on the private network** (`TRAFFIC_AWAITED_REASON_MESH_OFF`, or `remotes_closed`), and **Copy records** (a leaving server whose owner-kept address is still in DNS). Each opens a flow main already has.

The header line is the summary: "5 of 6 serving · DNS at Cloudflare". There's no help text.

**One new call, `DomainService.ListIngress`,** rather than a pivot in the panel. It's a view of what main has: servers, the traffic plans `ListTrafficPaths` builds, and each server's fleet status through the cache of section 1. It's served by the control plane because a share across domains needs the raw samples, deduplicated as above, and must be summed only over the domains the caller can read: the handler narrows first, then sums, so a developer of one project never sees another project's traffic in a share.

**What the mock has that this doesn't build:** requests per minute and their sparkline (no counter exists), **Add ingress server** and any server not yet ingress (servers that join, below), "How traffic gets in" (F8), balancing defaults (per domain on Traffic path), TCP and UDP routes (ADR 0120), **Replace server**, and "servers labelled role:ingress".

### 3. Numbers

Both slices add only new RPCs and new messages, numbered from 1, and no field to an existing message, so they hold nothing in the 790 to 799 block. The first two drafts held 790 and 791 there, and migration 0093, for servers that join; those are free.

- `DomainService.TraceRequest` (slice 1, viewer): `TraceRequestRequest` with `url` 1; `TraceRequestResponse` with `trace` 1, a `RequestTrace` with `result` 1, `steps` 2 (`TraceStep`), `ingress` 3 (`TraceIngress`, one per server, each with its steps), `unknowns` 4, `limited_until` 5 and `read_at` 6.
- `DomainService.ListIngress` (slice 2, viewer): `ListIngressRequest` empty; `ListIngressResponse` with `servers` 1 (`IngressServer`: `server_id` 1, `name` 2, `region` 3, `addresses` 4, `state` 5 (`IngressState`), `problem` 6 (`TrafficProblem`), `message` 7, `share` 8, `domains` 9 (`IngressDomain`), `need` 10 (`IngressNeed`), `read_at` 11) and `summary` 2.

No migration: a trace isn't stored, and both caches and the counters are in memory.

### 4. Slices

Each ships on its own, in this order, and neither needs the other.

1. **Trace a request, computed.** `TraceRequest`; the status cache and the shared DNS reading, with `GetTrafficPath`, `ListTrafficPaths` and `OwnerDNS.Check` moved onto them; certificate holders and names filtered; approval and delivery read apart; redirects followed to four hops, each checked; route answers told apart; the deadline, the counters and the capped answer; the result's order, words and unknowns; the panel's trace on Traffic path and in the command bar, after `Domain-Traffic.dc.html`'s `#trace` without its live parts. Its live DNS reading turns on with #1275; before that it shows stored readings.
   - Packages: `internal/control/domains` (`trace.go`), `internal/control/fleetingress` (`StatusCache`, `PublicReading`, a replica by upstream address), `internal/control/certificates` (a read of `given` by holder), the panel's `features/domains`.
   - Tests: a table over every row of section 1's result; each unknown shown as unknown; a server's own certificate naming two projects' domains shows a developer of one project only that project's names and no count, and a shared certificate's name only to an admin; delivered read from `given.Delivered`, an approved key not yet taken reading as not delivered; a redirect loop stopped at four hops and a redirect to a domain the caller can't read stopped before it's read; a sign-in gate, an address rule and a rate limit read as the route's; a host Dockwell doesn't serve, user info, another scheme or port refused before any read; no reading without #1275's guard, and with it a delegation naming a private nameserver refused at dial; the deadline with partial steps; the status cache serving a 1 s old result, reading a 3 s old one once for ten callers, keeping a failed read's last result with its time, and dropping a server that left; one DNS reading shared by a trace and `OwnerDNS.Check`; the counters under 50 concurrent calls from one user across two tokens and from many users, never passing 20 or 120, and a capped call answering from the caches with `limited_until`; a domain of another project not found. e2e: a new `web/e2e/fleet-trace-flow.ts`, desktop and phone, with answers by hand as `web/e2e/fleet-ingress.ts` gives them: trace a URL, read the result and its steps, switch ingress, follow a redirect, and a capped trace.
   - `make budgets`: the agent unchanged, and the agent build links nothing new. The control plane's idle memory unchanged within noise: the status cache holds one fleet status per server, a few kilobytes each for the 2 to 10 servers fleet ingress is for, and the DNS reading one answer per recently traced domain for 10 s. With the cache, Traffic path asks agents for status less often than now, never more.
2. **The Ingress tab.** `ListIngress`, narrowed before it sums, with samples deduplicated, through the status cache (slice 1 adds it; slice 2 adds it if it lands first); the tab and its rows after `Ingress.dc.html` and `Domains-Fleet.dc.html`, without the parts section 2 leaves out; each need's action; the tab's route in the panel's route tree.
   - Packages: `internal/control/domains` (`ingress.go`), `internal/control/fleetingress` (`StatusCache`, if not there yet), the panel's `features/domains`.
   - Tests: shares per server from raw samples, an upstream shared by two domains counted once; a developer of one project gets shares over that project's domains alone, with another project's traffic on the same servers; each state, Unknown included, and the first need that applies; one server shows no tab. e2e: a new `web/e2e/fleet-ingress-tab-flow.ts`, desktop and phone: the tab with three servers, a server down with **Bring back**, an old agent with **Update agent**, a leaving owner-DNS server with its stop time; no tab with one server.
   - `make budgets`: the agent unchanged. The control plane's idle memory unchanged: `ListIngress` runs only on a call, and reads statuses through the cache.

### Out of scope, and where it goes

- **The live trace,** a later record: each ingress sending the URL to its own Caddy and reporting the route and upstream that answered. Review of this record's first draft found three problems it must solve first, which are that record's requirements:
  - **The trace key must not escape.** A key Caddy matches in a header reaches requests through routes Dockwell didn't write the trace handler into, which pass the header on to an app, and Caddy's error log, which logs a clone of the request, headers included. That record keeps any secret out of request headers Caddy logs or forwards, or uses none.
  - **Authorization holds across every hop.** A live request on loopback can reach routes whose access rules judge by address, and a redirect to another domain must be checked against the caller's rights for that domain before anything is sent. That record makes a loopback request no more privileged than a visitor's, and authorizes each hop.
  - **Nothing the ingress already counts changes.** A handler prepended to every route moves what Caddy counts under a route's first handler, which a preview's activity reads (`internal/ingress/preview.go`, `internal/control/previews`). That record leaves every existing handler order and metric as it is.
- **Servers that join, and servers that are never ingress,** a later record: offering a server that joined after a fleet domain was planned as ingress for it in one reviewed plan ("Add web-4 to 6 domains"), and a typed setting on the server's host that keeps it off every fleet route. The second draft of this record decided both, and two rounds of review found these, which are that record's requirements:
  - **Certificate approval is proven, not assumed.** A join's keys are an explicit batch, and approving them needs a passkey proof bound to the batch's fingerprint, even for an admin whose session a recent step-up would otherwise cover (`internal/control/changes/changes.go`, the step-up checks in `internal/auth/stepup.go`). The confirmations are saved in the same transaction that admits the change, after checking the exact reviewed set of route, holder and server, and each holder's current certificate fingerprint, against what's applied (the key checks in `changes.go`).
  - **Placement checks the host's settings inside the commit.** Every edit that puts a server on a route is checked against the server's current settings in the transaction that commits it, including edits planned before the setting changed and undo, which restores saved placements without going through `Engine.place` (`internal/revision/revision.go`), and draining, which checks only new replicas (`internal/revision/drain.go`).
  - **A replacement first, per address family.** No route or record of a server is removed until, for each of its families, another server has a published record and serves the domain, checked at plan, again at apply, and again when a departure completes. The record keeper's hold-down (`internal/control/fleetingress/records.go`) and the publisher's removal of a route's records (`internal/control/publish/publisher.go`) don't check for a sibling today.
  - **Owner-kept joins need challenges answered.** A server joins an owner-kept domain only if its agent answers HTTP-01 challenges (`Hello.answers_challenges`), checked when it's offered and again at apply, as `PlanFleetDomain` checks it (`internal/control/domains/fleet.go`).
  - **Guarded refusals are found before the change is built.** Each domain's DNS steps are planned on their own first, so a guarded provider's refusal leaves that domain out with its words; today one refusal aborts the whole plan (`publisher.go`).
  - **A join ticket's choice is durable.** A choice made on a join ticket is kept in its own column, not in labels, and reaches the server's host before the host is made (`CreateJoinToken` in `internal/store/queries.go`, the host's creation in `internal/control/hosts.go`).
  - **A server off the private network leaves at once,** as ADR 0143 section 6 says, keeping its exception that such a server stops as soon as it leaves (`internal/revision/drain.go`); the record states that departure explicitly.
- **Requests per minute and their history** on the Ingress tab. Caddy's own metrics (`metrics` with `per_host`) or a counter in the agent both cost memory on every ingress; a later record, measured with `make budgets`, decides.
- **Ingress pools per region, provider load balancers, floating IPs, geo steering and "How traffic gets in"** (F8), and **TCP and UDP routes** (ADR 0120's deferral).
- **A trace from the CLI,** with the CLI's `domain` commands.

## Alternatives considered

- **A live trace in this record,** as the first draft had it. Review found it leaking its key, crossing authorization on redirects and loopback, and moving preview metrics. The computed trace answers most of what a person asks without sending anything, so the live one gets a record of its own.
- **Joins and never-ingress in this record,** as the second draft had them. Two rounds of review found highs in each: key approval, placement, the last serving server, challenges, guarded refusals and ticket durability. They change routes, DNS and certificates, so they get a record of their own; this one only reads.
- **Reading DNS for the trace with main's reader as it is.** A zone's delegation can name a private address, which the trace would dial for anyone who can read the domain. The trace waits for #1275's guard.
- **A certificate's names as the store holds them.** A server's own certificate names every project's domains it serves, so a developer of one project would see another's. The trace filters by what the caller may read.
- **Delivery inferred from approval.** An approved key may not have reached the server yet; the delivery record says what the agent took.
- **Asking every server for its status on each call,** as Traffic path does now. A trace beside an open Traffic path would double the asks, and many readers would multiply them; one cache with an age serves both and says how old it is.
- **Limits per session or per token.** A person with several tokens or tabs would multiply their limit; the count is by user and install.
- **Guessing a replica or a certificate.** A trace that calls a guess a fact is worse than one that says unknown; it shows candidates and what the last look proved.
- **Building the Ingress tab in the panel from `ListTrafficPaths`.** Per-domain fractions can't be summed per server without the raw samples, and connections shared by routes would count twice.

## Consequences

- Anyone who can read a domain can see where a request for it would go, what's known and what isn't, without sending anything to the app, and without seeing other projects' domains on a shared certificate.
- The trace's DNS reading turns on only once DNS reads refuse private nameservers (#1275); until then it shows the last stored reading.
- Traffic path, the trace and the Ingress tab read agents' statuses through one cache, so agents are asked at most once per 2 s per server however many people look.
- The Ingress tab shows each server's share of connections and its needs from what main measures, narrowed to the caller's domains.
- A server that joins is still added only by planning each domain again, until the later record.
- The agent and the agent build don't change.
