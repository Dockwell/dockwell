// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ServiceService } from "@dockwell/api";
import { Button } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useMay } from "../auth/may";
import { useChangeSheet } from "./ChangeSheet";

/** Reviews moving the app to the server the cache is moving to. */
export function PlaceCacheReader({
  reader,
  readerId,
  environment,
  cache,
  target,
  targetId,
}: {
  reader: string;
  readerId: string;
  environment: string;
  cache: string;
  target: string;
  targetId: string;
}) {
  const { t } = useLingui();
  const may = useMay()(ServiceService.method.scaleService, { environment });
  const sheet = useChangeSheet();
  const client = createClient(ServiceService, useTransport());
  if (!readerId || !targetId || !may.allowed) return null;
  return (
    <Button
      size="sm"
      variant="secondary"
      onClick={() =>
        sheet.open({
          kind: "plan",
          make: () =>
            client.scaleService({
              id: readerId,
              serverIds: [targetId],
              summary: `Run ${reader} on ${target} so it can reach ${cache} on the same server after the cache moves`,
            }),
          planningLabel: t`Checking placement for ${reader}`,
        })
      }
    >
      <Trans>
        Review moving {reader} to {target}
      </Trans>
    </Button>
  );
}
