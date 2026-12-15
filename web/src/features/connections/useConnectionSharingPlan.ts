// SPDX-License-Identifier: AGPL-3.0-only

import { type ConnectionInfo, LinkKind } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";

import type { Opening } from "../changes/ChangeSheet";

/** The same share or unshare plan from the connection page and the catalog picker. */
export function useConnectionSharingPlan() {
  const { t } = useLingui();
  return (connection: ConnectionInfo, shared: boolean): Extract<Opening, { kind: "propose" }> => {
    const label = connection.displayName || connection.name;
    return {
      kind: "propose",
      summary: shared ? t`Share the connection ${label}` : t`Stop sharing the connection ${label}`,
      edits: [
        {
          resource: { kind: "connection", name: connection.name },
          spec: { kind: { case: "connection", value: { ...specOf(connection), shared } } },
          baseRevision: connection.revision,
        },
      ],
    };
  };
}

/** Plan toggling whether a connection is shared with previews (ADR 0099, ADR 0139). */
export function useConnectionPreviewSharingPlan() {
  const { t } = useLingui();
  return (connection: ConnectionInfo, sharedWithPreviews: boolean): Extract<Opening, { kind: "propose" }> => {
    const label = connection.displayName || connection.name;
    return {
      kind: "propose",
      summary: sharedWithPreviews
        ? t`Share the connection ${label} with previews`
        : t`Stop sharing the connection ${label} with previews`,
      edits: [
        {
          resource: { kind: "connection", name: connection.name },
          spec: { kind: { case: "connection", value: { ...specOf(connection), sharedWithPreviews } } },
          baseRevision: connection.revision,
        },
      ],
    };
  };
}

/**
 * A connection's spec as ConnectionInfo shows it to an admin, with no keys, which an
 * update keeps where its address stays (ADR 0099): for a change of one setting, such
 * as whether it's shared.
 */
function specOf(c: ConnectionInfo) {
  const at =
    c.kind === LinkKind.CUSTOM
      ? {
          custom: {
            initial: c.custom?.initial ?? "",
            check: c.custom?.check,
            fields: c.custom?.fields.map(({ name, type, value }) => ({ name, type, value })) ?? [],
          },
        }
      : c.kind === LinkKind.SMTP
        ? {
            smtp: { host: c.host, port: c.port, security: c.security, sender: c.sender, senderName: c.senderName },
          }
        : {
            s3: {
              endpoint: c.endpoint,
              region: c.region,
              bucket: c.bucket,
              pathStyle: c.pathStyle,
              publicUrl: c.publicUrl,
            },
          };
  return {
    displayName: c.displayName,
    kind: c.kind,
    ...at,
    reach: c.reach,
    projects: [...c.projects],
    shared: c.shared,
    sharedWithPreviews: c.sharedWithPreviews,
  };
}
