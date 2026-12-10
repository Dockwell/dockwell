# 0135. Visitor checks through agent restarts

- Status: Accepted
- Date: 2026-12-10

## Context

Signed-in and rate-limited routes ask the local agent over a Unix socket before Caddy sends the request to the app. An agent restart can interrupt either check while Caddy and the app are still serving. This affects single-server routes and fleet ingress ([#1017](https://github.com/Dockwell/dockwell/issues/1017), [ADR 0087](0087-private-routes.md), [ADR 0120](0120-fleet-ingress.md), [ADR 0129](0129-fleet-upstream-identity-and-live-upstreams.md)).

## Decision

Stock Caddy retries a failed dial to the agent every 100 ms for about 10 s. The check uses a 250 ms dial timeout and a 2 s response-header timeout after a connection succeeds. Caddy returns 502 when the socket stays unavailable, or 504 when the agent takes too long to answer. The app receives the visitor's request only after the checks return success. Caddy's load balancer retries connection failures before sending a check. It leaves requests that reached the agent alone, since replaying a rate check could spend a second token.

Each Caddy handler that uses the socket keeps up to two idle connections per host and closes them after 750 ms. The agent releases an idle connection after 1 s, leaving time for queued requests to get one of its 32 slots before the response-header deadline.

A request with the route's session cookie uses a session-only check. The agent still validates the signature, expiry, generation and access policy. Initial sign-in, callback and sign-out use the interactive handler. An invalid session can fall back to that handler so a browser can sign in again. Setup links keep their own handler.

The agent restores sign-in policies from sealed desired state before opening the socket. A private fingerprint, recorded when the agent installs the verifier, covers the saved policy, route identity, site and cookie key. A missing or mismatched fingerprint closes the route's sign-in check. This protects against restoring an older policy after an interrupted edit or key change. Later restarts and upgrades can reuse a verified policy with the control plane offline.

On the first upgrade the agent updates Caddy's managed guards. When the agent connects, the control plane reads one ingress snapshot and checks for managed routes that report an empty verifier and whose other observable settings match the live, applied revision. Dockwell records and applies a plan to restore the already approved policy and write its fingerprint on that ingress. The agent checks for drift again before writing. The plan needs no further approval because its only effect is to restore the approved verifier on a closed route. This also repairs a lost fingerprint and runs when an offline fleet ingress returns. Other drift is left for an operator to review. The first upgrade or a lost fingerprint may briefly interrupt signed-in traffic until the control plane can apply the repair.

If a repair fails, Activity shows the error for that route and ingress. Dockwell retries just the routes it found missing, after 1, 2, 4 minutes and up to an hour between attempts. It uses the same plan while the applied revision stays the same, and marks it applied when the repair succeeds.

An older agent reads the updated Caddy guards as hand-edited after a rollback. Caddy still serves rate-limited traffic and its sign-in check is compatible with the old agent's HTTP handler. After a cold rollback to a version that predates policy persistence, use `dockwell drift revert` to restore signed-in traffic. Rolling forward recognizes both guard shapes and restores the verified policy or repairs a missing fingerprint.

Rate limits keep their existing per-agent, per-route buckets and visitor address rules. An agent process restart resets the buckets, so each visitor gets a fresh burst allowance on that ingress. Visitors have no operation that restarts or upgrades the agent. An operator-triggered restart can restore a visitor's burst early. A rate check that already returned 429 retains its response and Retry-After.

On a local test install started by hand, the socket was unavailable for 108 to 253 ms in the full build and 16 to 135 ms in the joined agent build across ten graceful restarts of each. Replacing the executable with the new build left the socket unavailable for 271 ms and 56 ms respectively. The installer verifies and replaces the executable before asking the supervisor for an explicit restart. Both shipped service definitions wait 5 s before respawning after a crash. The 10 s window leaves another 5 s for startup and scheduling on a loaded host. The visitor waits only until the agent can accept the check. A slower host or longer interruption can still exceed the window.

## Alternatives considered

- **Keep the socket open during a restart.** A systemd socket unit could queue connections, but would still need an answer deadline and would not address policy recovery. OpenRC, containers and manual runs would need listener handoff or a separate supervisor. They all use the same Caddy retries.
- **Move verification and rate limits into Caddy.** A first-party Caddy module could serve protected traffic through a longer outage. It would require distributing route keys into the proxy's mount and operating a separate build, signing and release path for each Caddy version and architecture. Every shipped binary would also carry the added module code. The agent retains sole access to the keys, and the existing pinned Caddy distribution covers the measured restart window. Revisit this option if an unavailable agent must stop affecting these routes altogether.
