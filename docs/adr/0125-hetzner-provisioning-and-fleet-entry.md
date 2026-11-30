# 0125. Hetzner provisioning and fleet entry

- Status: Accepted
- Date: 2026-11-29

[ADR 0120](0120-fleet-ingress.md) gives a fleet domain certificates and direct
DNS records per ingress server. Hetzner Cloud can also provide an entry shared
by a pool. The same project can supply servers to the fleet.

## Project and server

An install admin connects one Hetzner Cloud project in Integrations. Dockwell
checks the project token by listing servers and seals it as a sensitive resource
revision, as in [ADR 0088](0088-certificates-by-dns-01-and-wildcard-domains.md).
The token needs the project's Read & Write scope. Hetzner's read response cannot
prove write access. Disconnecting ends use of the token. The resources already
created keep running, and reconnecting the project restores management.

The server plan uses live locations, available types, Linux images, SSH keys and
gross prices. Its defaults prefer the fleet's most common Hetzner location and
the cheapest offered server with two vCPUs, 2 GB of RAM and 20 GB of disk.
Ubuntu 24.04 leads the compatible images. A pool is [ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)'s
`pool` label. Dockwell also supplies the location as the default region label.

Applying the plan creates a server and reports its enrollment as a second step.
Cloud-init downloads the installer for the control plane's release, which
verifies the agent binary. The agent uses the existing pinned-CA join protocol.
Its single-use ticket lasts 12 minutes. The join listener verifies the peer
against the instance's public IPv4 address or allocated IPv6 prefix before it
issues a certificate. The control plane keeps the ticket ID and hash. The user data goes to Hetzner with the create request. SSH password
authentication is off. Root SSH requires opting in with a public key, either from the project or
pasted into the plan.

The control plane journals provider IDs, actions and ownership markers. An
ambiguous create is looked up by its marker before cleanup. A failed enrollment
expires the ticket, revokes any certificate it issued and deletes the provider
server. A remaining resource has a reviewed delete action. An active server can
only be deleted after [ADR 0090](0090-removing-a-server-and-marking-one-compromised.md)'s
evacuation, in the same plan. Its local disks and on-server backups are
permanently lost. An evacuation whose final provider delete fails stays in
effect and offers a separate reviewed deletion. A signed-in install admin
applies each cloud plan with a fresh passkey bound to its fingerprint.

## Entry

A fleet domain with Dockwell-managed, DNS-only Cloudflare records can use a
Hetzner TCP load balancer or floating IPv4 address. The plan names its pool,
location, price and how visitors reach it. Only provisioned servers eligible to
serve every route of the domain can enter its target set. The target set follows
the same HTTPS checks as the direct DNS records and excludes drained or
cordoned servers. If no eligible target is healthy, Dockwell keeps the current
target set or floating assignment. A warning waits until the eligible targets'
health checks have reported. Floating IPv4
candidates share the selected Hetzner location. Direct AAAA records continue
to follow the fleet health checks.

A load balancer passes through TCP ports 80 and 443. Caddy terminates TLS and
accepts PROXY headers from the entry's individual source addresses. Other
sources use ordinary HTTP and TLS. A floating address moves to one eligible
server and is installed as an IPv4 host address there. Each agent keeps its
listener settings and floating addresses on disk across control plane outages.

DNS cuts over after the entry serves the domain. Direct records are held so
they can be restored at removal. Removal restores healthy direct records first,
then allows 60 seconds for cached lookups before removing the entry. Dockwell
clears listener trust and floating addresses when the provider stops sending
traffic there. It keeps a durable receipt for an unreachable agent and clears
its settings on return. A revoked agent clears the settings with its other
fleet state.

An ordinary removal of the last working target first returns traffic to other
healthy ingress servers with direct records, then waits the DNS TTL. The plan
refuses when there is no fallback. Compromised targets leave the provider entry
immediately on revocation. If the last target leaves with no direct fallback,
Dockwell withdraws its DNS records and raises a critical alert for the domain.

The cloud client is a control-plane package behind a small provider interface.
The agent receives only its ingress settings, no provider credential. Hetzner
Cloud is the only provider this record implements.

## Numbers

Migration 0068 keeps the provider operation receipts. Public API fields 610 to
619 and agent fields 610 to 619 are allocated for this track. New messages number
from 1.
