// SPDX-License-Identifier: AGPL-3.0-only

/** A server-side Git post-receive hook. The executable signs notifications and
 * Dockwell reads the branch independently. */
export function sshPushHook(url: string, repository: string, secret: string) {
  return `#!/usr/bin/env python3
import hashlib
import hmac
import json
import os
import subprocess
import sys
import time
import urllib.error
import urllib.request
import uuid

url = ${JSON.stringify(url)}
repository = ${JSON.stringify(repository)}
secret = ${JSON.stringify(secret)}

def report(message):
    print("Dockwell: " + message, file=sys.stderr)

if not url.startswith("https://"):
    report("The push webhook needs HTTPS. Dockwell received nothing. Give the panel an HTTPS address.")
    sys.exit(0)
try:
    private = not os.stat(__file__).st_mode & 0o077
except OSError:
    private = False
if not private:
    report("The hook file isn't private. Dockwell received nothing. Set its mode to 0700.")
    sys.exit(0)

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, fp, code, msg, headers, newurl):
        return None

opener = urllib.request.build_opener(NoRedirect())
try:
    branch = subprocess.run(
        ["git", "symbolic-ref", "--quiet", "--short", "HEAD"],
        capture_output=True, text=True, timeout=2,
    ).stdout.strip()
except (OSError, subprocess.SubprocessError):
    branch = ""

deadline = time.monotonic() + 5
for line in sys.stdin:
    fields = line.split()
    if len(fields) != 3 or not fields[2].startswith("refs/heads/"):
        continue
    _, after, ref = fields
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        report("The webhook timed out. Some branches couldn't be reported. Deploy from Source after checking the panel address.")
        break
    body = json.dumps({
        "ref": ref,
        "after": after,
        "repository": {"ssh_url": repository, "default_branch": branch},
    }).encode()
    signature = hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()
    request = urllib.request.Request(url, body, {
        "Content-Type": "application/json",
        "X-Dockwell-Git-Event": "push",
        "X-Dockwell-Git-Delivery": str(uuid.uuid4()),
        "X-Dockwell-Git-Signature": "sha256=" + signature,
    })
    try:
        with opener.open(request, timeout=remaining):
            pass
    except urllib.error.HTTPError as error:
        if error.code == 401:
            report("Dockwell refused the notification for " + ref + ". It won't deploy from this push. Rotate its secret in Source.")
        else:
            report("Dockwell didn't take the notification for " + ref + ". Check the webhook address in Source.")
    except (OSError, ValueError):
        report("The notification for " + ref + " couldn't reach Dockwell. Check the panel address and deploy from Source.")
`;
}
