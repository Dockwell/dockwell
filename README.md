<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="design/system/brand/dockwell-logotype-dark.svg">
    <img src="design/system/brand/dockwell-logotype.svg" alt="Dockwell" height="36">
  </picture>
</p>

<p align="center">An open-source control panel for your own servers, from one VPS to many.<br>Apps, websites, databases, domains and deploys in one place.</p>

<p align="center">
  <a href="#install">Install</a> ·
  <a href="#what-you-can-do">What you can do</a> ·
  <a href="#how-it-works">How it works</a> ·
  <a href="#documentation">Documentation</a> ·
  <a href="#contributing">Contributing</a>
</p>

> **Status: early.** Dockwell runs apps across several servers: a private network that tests and chooses how servers reach each other, replicas, one domain served from every server, an app's database on another server, and database read replicas. It isn't ready for production yet: expect rough edges, and keep backups of anything that matters. The [milestones](https://github.com/Dockwell/dockwell/milestones) show what's next.

![The app catalog in Dockwell's panel](docs/screenshots/catalog/catalog-light.webp)

## Install

On a Linux server, as root:

```sh
curl -fsSL https://raw.githubusercontent.com/Dockwell/dockwell/main/scripts/install.sh | sh
```

This installs the latest release. Run the same command again to upgrade.

**You need:**

- Debian, Ubuntu, a RHEL-family distribution or Alpine, on amd64 or arm64.
- Docker, which runs your apps.

**Then open the panel.** It listens on `127.0.0.1:7600`, so only the server can reach it at first. From your computer:

```sh
ssh -L 7600:127.0.0.1:7600 root@your-server
```

Open the one-time link the install printed, `http://localhost:7600/claim#…`, and create your account with a passkey. Lost the link? Run `sudo dockwell claim` on the server for a new one. To reach the panel on your own domain with HTTPS, set the domain under **Settings → General**.

**Add another server** from **Servers → Add server**. It gives you one command to run on the new server. The new server needs no open ports. [Running on several servers](docs/fleet.md) covers what you can do then.

The [install guide](docs/install.md) covers every option: a particular version, mirrors, Cloudflare Tunnel, moving off another panel, and uninstalling.

## What you can do

**Apps**

- Install apps from Dockwell's catalog, or from the Coolify, Dokploy, 1Panel, Runtipi and CasaOS stores.
- Deploy an image, a Compose file or a Git repository, public or private over SSH, from GitHub or GitLab, or deploy from your CI with the GitHub Action or the GitLab template.
- Deploy on push from any Git host: Dockwell manages project webhooks for GitLab connections through reviewed plans, gives copy-ready settings for Gitea, Forgejo and Bitbucket Cloud, and generates an HTTPS post-receive script for plain SSH servers ([how](docs/push-to-deploy.md)).
- Get a preview of every pull request, with its own URL and database, optionally seeded from a backup; it sleeps when idle and goes away on merge ([how](docs/previews.md)).
- See when a new version is out, and upgrade with a plan you can undo.
- Connect an app to databases, storage, mail or anything else through connections you set up once.

**Websites and domains**

- Static and PHP websites, with HTTPS from Let's Encrypt, your own Caddy rules, and folder backups.
- Domains and redirects, including `www`, with DNS checked as you type. A domain in a connected Cloudflare or Hetzner DNS zone is published there for you: directly, or on Cloudflare through a tunnel. Wildcard certificates come from DNS on either.
- An app without a domain of its own can have a free test address with HTTPS, under sslip.io, in one plan.

**Databases and storage**

- PostgreSQL, MySQL, MariaDB, Redis, Valkey, MongoDB and ClickHouse, each app with its own user, with a console, connection strings and dump imports.
- Share one database from Dockwell's own catalog between apps, or connect S3-compatible storage and mail servers.
- Backups by hand or daily by default, to S3 or SFTP. Restore into a new database beside the one that runs.
- Download any backup to keep a copy of your own, confirmed with your passkey. A sealed copy opens with `dockwell open-backup`.
- Back up the control server itself, sealed with a recovery passphrase.

**Servers**

- Many servers from one panel. Each runs a small agent that dials out, so it needs no open ports.
- Rename a server in the panel or with `dockwell servers rename`. Nothing it runs moves or restarts, and build settings keep the server by its ID.
- Move the control server to a machine of its own when you outgrow one VPS: the old one stays a server, with every app still running on it, and you can take the control plane back until you confirm the move ([how](docs/install.md#move-the-control-server)).
- Every Docker container, image, network and volume on each server, the ones Dockwell didn't make included, with cleanup that shows what it frees.
- Each server's own settings in one place: its name, public address, labels and clock, with the tools for the rest a step away.
- Security updates on a schedule you set, in the server's time, with reboots only in a window you choose.
- A terminal you can share live, files, SSH settings, swap, DNS, time and system services.
- A firewall with Fail2ban that can take over an existing ufw setup, block addresses on every port (including on the control server while keeping its public ports open, and flagging rules when those ports change), and check multi-step edits in apply order ([how](docs/firewall.md)).
- History over 30 days, uptime checks, and alerts whose deliveries show by outcome in your language, quote the receiver's reply, and offer a fix where there is one.

**Several servers as one**

- A private WireGuard network between servers, switched on by one plan you approve with a passkey. Dockwell then tests the ways each pair of servers can reach each other, over their public addresses, Tailscale or a relay, chooses one on its own, and says what each state means and what to fix.
- Run an app's replicas across servers or a pool, rolled one at a time, with cordon and drain.
- Build a Git app once and send the image to its other servers over the private network, checked by digest.
- Serve one domain from every server, sent to healthy replicas wherever they run, with records kept at Cloudflare or Hetzner DNS. A live domain, on one server or the whole fleet, moves between DNS providers without going offline, following its public delegation, and Dockwell alerts you if the move stalls or a provider stops answering ([how](docs/fleet.md#moving-a-live-domain-between-dns-providers)). Each replica is reached by its own fleet address, replica changes take effect without reloading Caddy, and no Dockwell process sits in the request path.
- Create servers on Hetzner Cloud, DigitalOcean or Vultr, and put a Hetzner load balancer or floating IP in front of a fleet domain.
- Apps call each other by private name. PostgreSQL, MySQL, MariaDB, Redis and Valkey can run a read replica on another server, with passkey-confirmed promotion and opt-in automatic failover that states how much data it could lose, keeps working through a control-server restart, and is tested under network cuts and crashes ([how](docs/fleet.md#automatic-failover)).
- Connect an app on one server to PostgreSQL, MySQL, MariaDB, standalone MongoDB, ClickHouse, Redis or Valkey on another over a private port path open only to that app's containers, with moves, drains and recovery keeping the link working ([how](docs/fleet.md#use-a-database-on-another-server)).
- Move an app with its data, opt in to replacing lost stateless replicas, and review replica rebalances.

**Your team**

- Members with roles, per project.
- Passkeys, and API tokens narrowed to the projects they need.
- The panel in English and Simplified Chinese, including what Dockwell itself writes: change summaries, alerts and checks. Times show in each person's own time zone.

**Moving over**

- Import what runs under 1Panel, Coolify or Dokploy, and take over its domains.

**Every change shows its plan first.** A deploy, a firewall rule or a new member: Dockwell shows what will change before it does, and you can undo it in one step.

## How it works

![Agents keep serving even when the control plane is away](docs/product/architecture.svg)

Every server runs one `dockwell` binary.

- **The first server is your control server.** It runs the panel, the API and the agent.
- **Servers you add run the agent alone.** It dials out over mutual TLS, so they work behind NAT with no ports open.
- **Each agent keeps its own desired state.** If the control server goes away, your apps keep serving.
- **Servers reach each other over a private WireGuard network** you approve, so a domain served from every server reaches replicas wherever they run.

Underneath, it's plain Docker, Compose, Caddy and systemd. Uninstalling Dockwell leaves your apps running.

## Documentation

| Read | For |
| --- | --- |
| [Install guide](docs/install.md) | Installing, upgrading, options, mirrors and uninstalling |
| [Running on several servers](docs/fleet.md) | The private network, replicas, serving a domain from every server, cross-server databases and database replicas |
| [Push to deploy](docs/push-to-deploy.md) | Deploying on push from GitHub, GitLab, Gitea, Forgejo, Bitbucket Cloud and SSH servers |
| [Deploy from CI](docs/deploy-from-ci.md) | Deploying an image from GitHub Actions or GitLab CI |
| [Previews](docs/previews.md) | Previews of pull requests: rules, approvals, shared values, seeds, sleep and wake |
| [Firewall](docs/firewall.md) | Firewall rules, ufw takeover, address blocks on the control server and step-order checks |
| [Product requirements](docs/product/prd.md) | What Dockwell is for, its principles and its plan |
| [Decision records](docs/adr/) | Why things are built the way they are |
| [Releasing](docs/releasing.md) | How releases are built, signed and verified |
| [Design](design/README.md) | The design system and every screen's mock, desktop and phone |
| [Alert webhooks](docs/webhooks.md) | Receiving alerts by webhook, and checking their signatures |

## Free and paid

Running your own servers, any number of them, is free and open source, for good. Paid editions will cover what larger organizations need: SAML and SCIM, custom roles, approvals, long audit retention, a highly available control plane, and support.

## Contributing

Issues and discussion are the most useful contributions right now: what's broken, what's missing, and what you'd need to move your servers over. See [CONTRIBUTING.md](CONTRIBUTING.md). Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).

To report a security problem, follow [SECURITY.md](SECURITY.md) rather than opening a public issue.

## License

Dockwell is licensed under the [GNU Affero General Public License v3.0](LICENSE).

The API schema and the clients generated from it are under the [Apache License 2.0](proto/LICENSE), so you can build them into your own tools, closed source included. That covers [`proto/`](proto/), [`gen/`](gen/) and [`packages/api/`](packages/api/). [ADR 0012](docs/adr/0012-apache-for-api-schema-and-clients.md) says why.
