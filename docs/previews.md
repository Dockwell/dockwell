# Previews for pull requests

Every pull request can get its own copy of an environment, with its own URL, its own storage, and its own database, optionally seeded from a backup. Dockwell posts the URL back to the pull request, puts the preview to sleep when nobody uses it, and removes it when the pull request is merged or closed ([ADR 0139](adr/0139-previews-per-pull-request.md)).

A pull request runs code nobody in Dockwell has reviewed, so nothing deploys until a Dockwell member authorizes the exact commit, and a preview gets no secrets unless you choose to share them.

## Turn previews on

Open an app in the environment you want to copy, usually `staging`, and choose **Previews**, then **Set up preview rules**. The rules sheet asks for:

- **Preview server:** where previews run.
- **Preview domain:** previews serve under one zone, such as `preview.example.com`, with a wildcard certificate for `*.preview.example.com`. If none covers it yet, the sheet offers **Add wildcard certificate** in the same plan. Use a domain only previews use, ideally a separate registrable domain: Dockwell refuses other routes, app addresses and the panel under it, so preview code can't reach their cookies.
- **DNS provider:** a connected provider such as Cloudflare, which Dockwell uses to publish each preview's name. Free test addresses can't be used for previews.
- **GitHub repository**, and which pull requests get previews: **Every open pull request**, or only **Labeled** ones. Drafts are skipped unless you turn on **Include draft pull requests**.
- **Maximum open previews** (5 by default, up to 20) and **Close after** (7 days after the last deploy by default, 1 to 30 days).
- **Sleep after** (30 minutes by default) and **Memory per server** for the project's awake previews (4 GiB by default). See [Sleep and wake](#sleep-and-wake).
- **Database seed:** **None**, or **Newest eligible backup**, with a size limit. See [Seed a database](#seed-a-database).

Saving the rules is a plan you review. The person who saves them becomes the rules' editor: if they later lose deploy rights in the environment, previews stop deploying until someone else saves the rules.

Pull request previews need the GitHub App connected under **Settings → Integrations**, with the `pull_request` event and `pull_requests: write`. If an installation lacks them, the GitHub card and the rules sheet say what's missing and link to the App's permissions page. Without the App, **Preview a branch** still deploys a branch of a public repository by hand.

## What a preview gets

Each preview is its own environment, named `pr-<number>` (shown as "PR #482"), with names like `pr482-g1-web-3f9a1c.preview.example.com`. Dockwell builds each service from a fixed list: the image or the build at the authorized commit, its command and health check, plain variables, and new volumes and databases of its own. It never copies hidden values, secrets, registry logins, deploy keys, published ports, bind mounts or host access. A service that can't run without one of them is left out, and the plan says which and why.

A new **generation** (`g1`, `g2`, ...) starts with fresh storage when a pull request is reopened or when what it's allowed changes, so nothing carries over from an earlier one.

## Authorize a commit

A preview deploys a commit only when a Dockwell member who may deploy in the source environment has authorized that exact commit:

- **Linked authors deploy at once.** Under your profile, **Link GitHub account** proves your GitHub account through the App. A push you make to a branch in the same repository then deploys without waiting, for deploy only.
- **Everything else waits for approval.** The preview's card shows **Approve**, with the commit, the files it changes, who pushed it, and what to allow: **Deploy**, and for a branch in the same repository, **Shared values** and **Database seed**. Both are off by default.
- **Forks always need a passkey,** for every commit, and never get shared values or a seed.

Allowing a different set than the running preview has starts a new generation with fresh storage. Every build and retry is pinned to the approved commit, never the branch. Admins can unlink a member's GitHub account from **Settings → Members**.

## Share values with previews

By default a preview gets generated credentials for its own databases and nothing else. On the source environment's **Environment** tab, an admin can mark a variable, secret or connection **Shared with previews**. Only a same-repository preview approved with **Shared values** receives them.

If the source environment becomes protected, Dockwell removes shared values from every preview of it, and marks have to be made again. A preview whose shared values can't be removed is torn down instead. Registry logins and deploy keys are never shared.

## Seed a database

With **Newest eligible backup**, a preview approved with **Database seed** starts each PostgreSQL, MySQL or MariaDB database from the newest backup of the source's database:

- The backup is restored with no network. Every imported login is removed and checked unable to sign in before the preview's own users are made and the database joins the preview's network. No source password is copied, so preview credentials don't work against the source, and the source's don't work against the preview.
- A seed is refused, and the database starts empty with the reason on the card, for forks; backups taken while the source was protected; a database other environments or projects also use; a backup on another server; a different engine release; settings that change how logins work; or a backup over the size limit (2 GiB by default, up to 20 GiB).

The card shows where the data came from and its age, such as "staging backup, 21 s ago", or why the database is empty.

## Sleep and wake

A preview with no requests for its **Sleep after** time sleeps: its containers stop and keep their data. The next request shows a short page that reloads while the preview starts, and the preview is back once its health checks pass. The server decides this on its own, so previews wake even while the control server is unreachable.

- Each server admits awake previews within the project's **Memory per server**. When a wake needs room, the preview used least recently goes to sleep first. A preview too big for the allocation on its own never sleeps, and its card says so.
- When a container with restart policy `no` or `on-failure` crashes, the card shows **Crashed** and its exit code. Choose **Redeploy** to deploy a fix. Docker restarts others itself.
- Containers a person stopped stay stopped. **Wake** on the card offers to start them after you confirm.
- **Sleep** and **Wake** are also in each card's menu and in the CLI. Sleeping and waking change nothing you'd review, and Activity lists them.

## Close and expiry

Merging or closing the pull request, **Close** on the card, or the **Close after** time tears the preview down: its containers, volumes, databases, DNS names and credentials go, limited to what the preview itself made. A teardown that finds anything it didn't make stops and waits for a person.

## From the command line

Each command takes a pull request number, a preview's environment name such as `pr-482`, or its ID.

```sh
dockwell previews list
dockwell previews open --branch feature/checkout
dockwell previews approve 482
dockwell previews redeploy 482
dockwell previews sleep 482
dockwell previews wake 482
dockwell previews close 482
dockwell previews rules staging
dockwell previews link-github
```
