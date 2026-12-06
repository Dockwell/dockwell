// SPDX-License-Identifier: AGPL-3.0-only

import { FileService, FileType, StepUpAction } from "@dockwell/api";
import { Button } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { reasonOf } from "../../lib/errors";
import { useMay } from "../auth/may";
import { withStepUpIfAsked } from "../auth/stepUp";
import { useFiles } from "../files/manage";
import { join, nameOf, parentOf } from "../files/paths";

export function useMissingWebsiteFolder(serverName: string, serverId: string) {
  const { t } = useLingui();
  const server = serverName || serverId;
  return t`The folder isn't on ${server} yet`;
}

export function MakeWebsiteFolder({
  serverId,
  path,
  websiteId,
}: {
  serverId: string;
  path: string;
  websiteId: string;
}) {
  const { transport, client, changed, problem } = useFiles(serverId);
  const may = useMay()(FileService.method.makeFile);
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState("");

  const make = async () => {
    setBusy(true);
    setFailure("");
    const list = (path: string) => client.listFiles({ serverId, path, lookup: true });
    const folder = async (path: string, top: boolean): Promise<string> => {
      if (!top || path === "/") {
        try {
          return (await list(path)).path;
        } catch (err) {
          if (path === "/" || reasonOf(err) !== "not_found") throw err;
        }
      }
      // The Files API makes one folder at a time. Resolve the parent first so
      // each write and its passkey, if needed, name the same path.
      const where = join(await folder(parentOf(path), false), nameOf(path));
      try {
        const made = await withStepUpIfAsked(
          transport,
          StepUpAction.MAKE_WAY_BACK_IN,
          `${serverId}:${where}`,
          (proof) =>
            client.makeFile({
              serverId,
              path: top ? path : where,
              type: FileType.DIRECTORY,
              proof,
              websiteId: top ? websiteId : undefined,
            }),
        );
        return made.path;
      } catch (err) {
        if (reasonOf(err) !== "file_exists") throw err;
        return (await list(where)).path;
      }
    };

    try {
      await folder(path, true);
      await changed();
    } catch (err) {
      setFailure(problem(err, path));
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <Button type="button" size="sm" loading={busy} onClick={() => void make()} {...may.off}>
        <Trans>Make the folder</Trans>
      </Button>
      {failure ? <span role="alert">{failure}</span> : null}
    </>
  );
}
