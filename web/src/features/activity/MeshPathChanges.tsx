// SPDX-License-Identifier: AGPL-3.0-only

import type { Plan } from "@dockwell/api";
import { Trans, useLingui } from "@lingui/react/macro";

import { useMeshPathChange } from "./meshPathChange";

/**
 * The private network paths a change moved servers to (ADR 0127), each a sentence
 * with the endpoints it left and took and the tests that chose it, in place of the
 * fields of the mesh's spec. Nothing for a change that moved none.
 */
export function MeshPathChanges({ plan, applied }: { plan: Plan | undefined; applied: boolean }) {
  const { t } = useLingui();
  const say = useMeshPathChange();
  const moved = (plan?.notes ?? []).flatMap((n) =>
    n.reason === "mesh_path_changed" && n.meshPath ? [say(n.meshPath, applied)] : [],
  );
  if (moved.length === 0) return null;
  return (
    <div className="activity-detail-section">
      <h3 className="dw-text-label">
        <Trans>Paths</Trans>
      </h3>
      <ul className="activity-paths" aria-label={t`Paths`}>
        {moved.map((m) => (
          <li key={m.title} className="activity-path">
            <span className="activity-path-title">{m.title}</span>
            {m.endpoints ? <span className="activity-path-endpoints">{m.endpoints}</span> : null}
            {m.evidence.map((line) => (
              <span key={line} className="activity-muted">
                {line}
              </span>
            ))}
          </li>
        ))}
      </ul>
    </div>
  );
}
