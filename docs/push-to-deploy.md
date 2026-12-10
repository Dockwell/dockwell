# Deploy on push from Git

An app built from a Git repository can deploy whenever you push to its branch. Turn on **Deploy on push** on the app's **Source** panel. Every webhook creation, secret rotation and removal is a plan you review before it applies, and the panel must be reachable over HTTPS ([ADR 0113](adr/0113-ssh-deploy-keys-for-private-git.md#slice-3-deploy-on-push-beyond-github)).

To build in your own CI pipeline and push a prebuilt image instead, see [Deploy an image from CI](deploy-from-ci.md).

## GitHub

When your GitHub App is connected under **Settings → Integrations**, GitHub pushes trigger deploys for repositories the app can reach without per-app webhook secrets to copy.

## GitLab webhooks Dockwell manages

If your GitLab repository is reached by a GitLab connection in **Settings → Integrations** whose token has the `api` scope and **Maintainer** access to the project, Dockwell manages the project webhook for you:

- **Create, rotate and remove through reviewed plans.** Turning on **Deploy on push**, rotating the secret or turning it off opens a plan you review and apply. Removing the app, or changing the repository or branch it follows, retires the webhook in the same change.
- **Overlap during rotation.** Rotating the secret keeps the last confirmed secret active while also accepting the new secret for up to 15 minutes until GitLab confirms the update.
- **Retries and failed registration.** If GitLab does not answer right away, Dockwell retries after 1 minute and again after 10 minutes (about an 11-minute window that survives control-plane restarts). While retrying, **Source** and **Settings → Integrations** say so and show when retries stop; **Failed** appears only after Dockwell gives up, showing what happened, its consequence and actions to resolve it (**Try again**, **Set it up by hand**, **Open Integrations** or **Manage connection**).
- **When GitLab refuses.** If the connection lacks the `api` scope or Maintainer access, Dockwell names the missing permission with its fix and offers a button to set up the webhook by hand instead.

## Gitea, Forgejo, Bitbucket Cloud and manual webhooks

For Gitea, Forgejo, Bitbucket Cloud, or a GitLab project where you prefer to configure the hook yourself, **Source** gives copy-ready settings named the way each host names them: the payload URL, signing secret, content type and push event.

Existing manual webhooks keep working across upgrades. Because Dockwell does not write to the Git host for a manual webhook, rotating the secret or turning off **Deploy on push** leaves the old hook on the host until you update or remove it there.

## Plain SSH Git servers

For a repository on a plain SSH server, **Source** generates a copy-ready `hooks/post-receive` script written for Python 3. Save it in the bare repository's `hooks/post-receive` file and make it readable and executable only by the Git account (`chmod 0700 hooks/post-receive`).

- The script signs each branch notification with the app's webhook secret and sends it only over HTTPS, without following redirects.
- It refuses to send if the panel address does not use HTTPS or if the hook file is readable by other users.

## Delivery status and test pushes

Both the app's **Source** panel and **Settings → Integrations** show the last push delivery: when it arrived, which ref it named, and whether Dockwell accepted or refused it. A deploy that failed after an accepted push is shown separately from a refused push.

For managed GitLab hooks, you can send a test push from the panel. The confirmation notes that a test push matching the app's source may deploy the newest commit.

## After a restore or control move

Restoring the control plane from a backup or moving it to another machine holds all pending GitLab webhook creates, rotations and removals so a restored copy never changes live hooks on its own. Confirmed webhooks keep accepting pushes, and a hold during a rotation keeps accepting the confirmed secret. While a webhook is held, sending a test push, rotating its secret, retrying or forgetting it is disabled in the panel and refused by the server until you review and apply the resume plan.

Review the held work in one plan under **Settings → Integrations** (or per app on **Source**). Each row names the GitLab project, links the app it deploys (or notes if the app was removed), and states what happens on GitLab:

- **Register:** Dockwell creates the webhook. If a webhook already exists for that URL, Dockwell replaces its secret and warns that another control plane still using the old secret will stop accepting pushes.
- **Remove:** Dockwell deletes the webhook from the GitLab project.
- **Keep:** Dockwell lifts the hold with no write to GitLab when the webhook is already in sync, leaving its remote secret untouched.
- **Rotate:** Dockwell sends the pending secret to GitLab.

## How deliveries are checked

Dockwell checks the signature before reading a delivery body, ignores replayed delivery IDs, and scopes each secret to one app. A push only tells Dockwell that the repository changed; Dockwell reads the branch itself to build and deploy. No GitLab token ever reaches an agent, the panel or a log.
