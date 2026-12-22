// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, CloudCheck_State, type TrafficPath } from "@dockwell/api";
import { Button, Callout, cx, SelectField, Sheet, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { RouterButtonLink } from "../../lib/links";
import "../apps/Apps.css";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { isGuardedKind } from "../dns/dns";
import { useCloudCatalog, useCloudReview } from "../servers/ProvisionServer";
import { useFleet } from "../servers/useFleet";

const provider = "digitalocean";

export function ReservedIP({
  path,
  refresh,
  placement = "all",
}: {
  path: TrafficPath;
  refresh: () => void;
  /** Callouts lead Step 1 DNS; calm holder state and Add sit below the records. */
  placement?: "all" | "top" | "bottom";
}) {
  const { t } = useLingui();
  const may = useMay()(ChangeService.method.planFleetEntry, { install: true }).allowed;
  const client = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [removing, setRemoving] = useState(false);
  const [keep, setKeep] = useState(false);
  const entry = path.cloudEntry ?? path.pendingCloudEntry;
  const domain = path.domain;
  if (!entry) {
    if (placement === "top") return null;
    return may &&
      !path.oneServer &&
      !path.dnsMove &&
      !path.ownerDns &&
      path.entry?.provider &&
      !path.entry.proxied &&
      !isGuardedKind(path.entry.providerKind) &&
      !path.dnsWorkHeld ? (
      <AddReservedIP path={path} refresh={refresh} />
    ) : null;
  }
  if (entry.provider !== provider) return null;
  const ip = entry.addresses[0] ?? "";
  const holder = path.ingress.find((i) => i.serverId === entry.holder)?.serverName ?? entry.holder;
  const review = entry.needsReview;
  const unreadable = entry.stateReason === "unreadable";
  const moving = entry.stateReason === "moving";
  const cutover = entry.stateReason === "cutover";
  const pendingSetup = (!ip && !entry.cleanupNeeded) || entry.stateReason === "deleting";
  const isTop = pendingSetup || entry.cleanupNeeded || review || unreadable || !holder;
  if ((placement === "top" && !isTop) || (placement === "bottom" && isTop)) return null;
  const canDelete = !unreadable && (cutover || !review || !!holder);
  const plan = (remove: boolean) => {
    setRemoving(false);
    sheet.open({
      kind: "plan",
      make: () =>
        client.planFleetEntry({
          domain,
          provider,
          remove,
          keepAddress: remove && (keep || !canDelete),
          acceptHolder: remove ? "" : entry.holder,
        }),
      onClose: refresh,
    });
  };
  if (pendingSetup)
    return (
      <div className="traffic-actions">
        <RouterButtonLink to="/servers" size="sm">
          <Trans>Review reserved IP setup on Servers</Trans>
        </RouterButtonLink>
      </div>
    );
  const buttons =
    may && !path.dnsMove ? (
      <>
        {(review || unreadable) && (
          <Button size="sm" onClick={refresh}>
            <Trans>Check again</Trans>
          </Button>
        )}
        {review && holder && <Button size="sm" onClick={() => plan(false)}>{t`Keep it on ${holder}`}</Button>}
        {!unreadable && (
          <Button size="sm" onClick={() => setRemoving(true)}>
            {entry.cleanupNeeded ? t`Review deletion` : t`Use servers' own records`}
          </Button>
        )}
      </>
    ) : null;
  return (
    <>
      {entry.cleanupNeeded ? (
        <Callout tone="warning" stacked title={t`Reserved IP needs cleanup`} actions={buttons}>
          {t`${ip} may still be billed at DigitalOcean.`}
        </Callout>
      ) : review || unreadable || !holder ? (
        <Callout
          tone="warning"
          stacked
          title={review ? t`Needs review` : unreadable ? t`Can't tell at DigitalOcean` : t`Reaches no server`}
          actions={buttons}
        >
          {unreadable
            ? t`Dockwell can't read where ${ip} is.`
            : cutover
              ? t`Dockwell stopped while switching DNS to ${ip}. Restore direct records to finish safely.`
              : review
                ? t`${ip} disappeared or moved at DigitalOcean without Dockwell.`
                : t`No server here can take ${ip}.`}
        </Callout>
      ) : (
        <div className="traffic-reserved-state">
          {moving ? (
            <StatusBadge status="deploying" label={t`Moving to ${holder}`} />
          ) : (
            <p className="traffic-step-sub">
              <Trans>
                <code className="traffic-mono">{ip}</code> on {holder}
              </Trans>
            </p>
          )}
          {buttons && <div className="traffic-actions">{buttons}</div>}
        </div>
      )}
      {removing && (
        <Sheet
          open
          title={t`Use servers' own records`}
          subtitle={domain}
          className="app-sheet"
          onClose={() => setRemoving(false)}
          footer={
            <>
              <Button variant="ghost" onClick={() => setRemoving(false)}>
                <Trans>Cancel</Trans>
              </Button>
              <Button variant="primary" onClick={() => plan(true)}>
                <Trans>Review entry removal</Trans>
              </Button>
            </>
          }
        >
          <div className="cloud-fields">
            {canDelete && (
              <label className={cx("app-front-choice", !keep && "is-on")}>
                <input type="radio" name="removal" checked={!keep} onChange={() => setKeep(false)} />
                <span className="app-front-name">
                  <Trans>Delete the reserved IP</Trans>
                </span>
              </label>
            )}
            <label className={cx("app-front-choice", (keep || !canDelete) && "is-on")}>
              <input type="radio" name="removal" checked={keep || !canDelete} onChange={() => setKeep(true)} />
              <span className="app-front-name">
                <Trans>Keep it at DigitalOcean</Trans>
              </span>
            </label>
            <p className="dw-text-caption">
              <Trans>
                <code className="traffic-mono">{ip}</code> costs $5.00 a month while unassigned.
              </Trans>
            </p>
          </div>
        </Sheet>
      )}
    </>
  );
}

function AddReservedIP({ path, refresh }: { path: TrafficPath; refresh: () => void }) {
  const { t } = useLingui();
  const fleet = useFleet();
  const client = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [open, setOpen] = useState(false);
  const [region, setRegion] = useState("");
  const [pool, setPool] = useState("");
  const groups: { location: string; pool: string; count: number }[] = [];
  if (fleet.status !== "connecting")
    for (const s of fleet.servers) {
      if (
        s.cloud?.provider !== provider ||
        s.cordoned ||
        s.drainChangeId ||
        !s.labels["pool"] ||
        !path.ingress.some((i) => i.serverId === s.id)
      )
        continue;
      const location = s.cloud.location;
      const group = groups.find((g) => g.location === location && g.pool === s.labels["pool"]);
      if (group) group.count++;
      else groups.push({ location, pool: s.labels["pool"], count: 1 });
    }
  const eligible = groups.filter((g) => g.count >= 2).sort((a, b) => b.count - a.count);
  const review = useCloudReview(provider, eligible.length > 0);
  const catalog = useCloudCatalog(provider, eligible.length > 0 && !!review.data?.account);
  if (
    !review.data ||
    !["reserved_ip:read", "byoip_prefix:read"].every((scope) =>
      catalog.data?.checks.some((c) => c.scope === scope && c.state === CloudCheck_State.HAS),
    )
  )
    return null;
  const free = eligible.filter((g) => !review.data.entries.some((e) => e.location === g.location));
  const location = free.find((g) => g.location === region)?.location ?? free[0]?.location;
  if (!location) return null;
  const pools = free.filter((g) => g.location === location).map((g) => g.pool);
  const selected = pools.includes(pool) ? pool : pools[0];
  const choices = (values: string[]) => Array.from(new Set(values), (value) => ({ value, label: value }));
  return (
    <>
      <div className="traffic-actions">
        <Button size="sm" onClick={() => setOpen(true)}>
          <Trans>Add a reserved IP</Trans>
        </Button>
      </div>
      {open && (
        <Sheet
          open
          title={t`Add a reserved IP`}
          subtitle="DigitalOcean"
          className="app-sheet"
          onClose={() => setOpen(false)}
          footer={
            <>
              <Button variant="ghost" onClick={() => setOpen(false)}>
                <Trans>Cancel</Trans>
              </Button>
              <Button
                variant="primary"
                disabled={!selected}
                onClick={() => {
                  if (!selected) return;
                  setOpen(false);
                  sheet.open({
                    kind: "plan",
                    make: () =>
                      client.planFleetEntry({
                        domain: path.domain,
                        provider,
                        location,
                        pool: selected,
                        floatingIp: true,
                      }),
                    onClose: () => {
                      void review.refetch();
                      refresh();
                    },
                  });
                }}
              >
                <Trans>Review entry</Trans>
              </Button>
            </>
          }
        >
          <div className="cloud-fields">
            <SelectField
              label={t`Region`}
              value={location}
              options={choices(free.map((g) => g.location))}
              onChange={(e) => {
                setRegion(e.target.value);
                setPool("");
              }}
            />
            <SelectField
              label={t`Pool`}
              value={selected ?? ""}
              options={choices(pools)}
              onChange={(e) => setPool(e.target.value)}
            />
            <p className="dw-text-caption">
              <Trans>DigitalOcean lists reserved IPv4 as free while assigned and $5.00 a month while unassigned.</Trans>
            </p>
          </div>
        </Sheet>
      )}
    </>
  );
}
