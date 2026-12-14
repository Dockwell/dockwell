// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import {
  type BackupPolicyInfo,
  BackupService,
  ChangeService,
  Connection,
  type VolumeInfo,
  VolumeService,
} from "@dockwell/api";
import {
  Button,
  Callout,
  Icon,
  Loading,
  Panel,
  PHONE_QUERY,
  SkeletonCard,
  SkeletonRows,
  Tag,
  useMediaQuery,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link, useCanGoBack, useRouter } from "@tanstack/react-router";
import { useId, useState } from "react";

import { sentence } from "../../lib/errors";
import { formatBytes } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { BackUpSheet } from "../backups/BackUpSheet";
import { PlaceLink } from "../backups/BackupPage";
import { BackupRows } from "../backups/BackupsPage";
import { useDestinations } from "../backups/DestinationsPanel";
import { PoliciesPanel, usePolicies } from "../backups/PoliciesPanel";
import { PolicySheet } from "../backups/PolicySheet";
import { useBackups } from "../backups/useBackups";
import { useChangeSheet } from "../changes/ChangeSheet";
import { MeasuringSize } from "../docker/parts";
import { useSharedFleetView } from "../servers/useFleet";
import { EmptyState } from "../shell/EmptyState";
import { Page } from "../shell/Page";
import { RefLink } from "../shell/RefLink";
import "../backups/Backups.css";
import "./VolumePage.css";

/**
 * A volume's own page: what it holds on each server, with its files a step away,
 * the apps that mount it, how it's backed up, and Delete, through a plan, once no
 * app mounts it. Every name on it opens its own page (#566).
 */
export function VolumePage({ volumeId }: { volumeId: string }) {
  const { t } = useLingui();
  const query = useQuery(
    VolumeService.method.getVolume,
    { id: volumeId },
    {
      refetchInterval: ({ state }) =>
        state.data?.volume?.servers.some((server) => !server.unread && server.sizeBytes < 0n) ? 2_000 : false,
    },
  );
  const volume = query.data?.volume;
  const name = volume?.resource?.name ?? "";
  const phone = useMediaQuery(PHONE_QUERY);
  if (query.error) {
    return (
      <Page title={t`Volume`} back="/more">
        <Callout tone="critical" title={t`Dockwell can't read this volume`}>
          {sentence(query.error)}
        </Callout>
      </Page>
    );
  }
  if (!volume) {
    return (
      <Page title={t`Volume`} back="/more" pending machineTitle>
        <Loading label={t`Reading the volume`} className="volume-page">
          <SkeletonCard title={t`On its servers`} flush>
            <SkeletonRows rows={1} lead="icon" end="value" />
          </SkeletonCard>
          <SkeletonCard lines={2} />
        </Loading>
      </Page>
    );
  }
  return (
    <Page
      title={name}
      machineTitle
      back="/more"
      backLink={<BackButton />}
      breadcrumb={
        <nav className="volume-crumbs" aria-label={t`Breadcrumb`}>
          <Link to="/projects">
            <Trans>Projects</Trans>
          </Link>
          <span aria-hidden="true">/</span>
          <PlaceLink environment={volume.resource?.scope ?? ""} />
        </nav>
      }
      lead={<Lead volume={volume} />}
      phoneSub={<Lead volume={volume} />}
      // On a phone, Delete and why it's off come last, together, not split across the page (#793).
      actions={phone ? undefined : <DeleteVolume volume={volume} />}
    >
      <div className="volume-page">
        <RetiredCopy volume={volume} />
        {volume.servers.length > 0 || !volume.retiredDatabaseCopy ? <OnServers volume={volume} /> : null}
        <MountedBy volume={volume} />
        <Backups volume={volume} />
        {/* A phone's header has no room for actions, so Delete comes last, as the page reads. */}
        {phone ? (
          <div className="volume-actionbar">
            <DeleteVolume volume={volume} size="lg" />
          </div>
        ) : null}
      </div>
    </Page>
  );
}

function RetiredCopy({ volume }: { volume: VolumeInfo }) {
  const { t } = useLingui();
  const copy = volume.retiredDatabaseCopy;
  if (!copy) return null;
  const server = copy.serverName;
  return (
    <Callout tone="warning" title={copy.fenced ? t`Stopped database copy` : t`Old database copy`}>
      {copy.serverRemoved ? (
        <Trans>The copy may still hold data on {server}, which has left the fleet.</Trans>
      ) : copy.fenced ? (
        <Trans>This copy may contain writes missing from the new primary.</Trans>
      ) : (
        <Trans>Dockwell will confirm the copy is stopped when {server} reconnects.</Trans>
      )}
    </Callout>
  );
}

/** What it is in a line: who mounts it, and its driver where that's not Docker's own. */
function Lead({ volume }: { volume: VolumeInfo }) {
  const { t } = useLingui();
  const count = volume.mountedBy.length;
  const driver = volume.driver;
  const mounts =
    count === 0 ? t`No app mounts it` : plural(count, { one: "Mounted by # app", other: "Mounted by # apps" });
  return <>{driver === "local" ? mounts : t`${mounts} · Driver ${driver}`}</>;
}

/** Each server it's on: what it holds there, and its files, a step away. */
function OnServers({ volume }: { volume: VolumeInfo }) {
  const { t, i18n } = useLingui();
  return (
    <Panel title={t`On its servers`}>
      <ul className="volume-servers">
        {volume.servers.map((s) => (
          <li key={s.serverId} className="volume-server">
            <RefLink kind="server" id={s.serverId}>
              {s.serverName}
            </RefLink>
            {s.unread ? (
              <span className="volume-muted">{s.unread}</span>
            ) : (
              <span className="volume-size">
                {s.sizeBytes < 0n ? <MeasuringSize /> : formatBytes(s.sizeBytes, i18n.locale)}
                {s.containers > 0 ? (
                  <span className="volume-muted">
                    {" · "}
                    {plural(s.containers, { one: "# container uses it", other: "# containers use it" })}
                  </span>
                ) : null}
              </span>
            )}
            <span className="volume-spacer" />
            {s.path ? (
              <RouterButtonLink
                size="sm"
                variant="ghost"
                icon="folder"
                to="/servers/$serverId/files"
                params={{ serverId: s.serverId }}
                search={{ path: s.path }}
              >
                <Trans>Open its files</Trans>
              </RouterButtonLink>
            ) : null}
          </li>
        ))}
      </ul>
      {volume.hasOptions ? (
        <p className="volume-note">
          <Trans>Its driver's options stay hidden, as they may hold a password.</Trans>
        </p>
      ) : null}
    </Panel>
  );
}

/** The apps that mount it, each a link, with where. */
function MountedBy({ volume }: { volume: VolumeInfo }) {
  const { t } = useLingui();
  return (
    <Panel title={t`Mounted by`}>
      {volume.mountedBy.length === 0 ? (
        <p className="volume-muted">
          <Trans>No app mounts it, so deleting it stops nothing.</Trans>
        </p>
      ) : (
        <ul className="volume-mounts">
          {volume.mountedBy.map((m) => (
            <li key={`${m.serviceId}:${m.target}`} className="volume-mount">
              <RefLink kind="app" id={m.serviceId}>
                {m.service}
              </RefLink>
              <code className="volume-target">{m.target}</code>
              {m.readOnly ? <Tag words>{t`Read-only`}</Tag> : null}
            </li>
          ))}
        </ul>
      )}
    </Panel>
  );
}

/** How it's backed up: its schedules, its backups, and a backup now. */
function Backups({ volume }: { volume: VolumeInfo }) {
  const { t } = useLingui();
  const backups = useBackups(volume.id).data?.backups ?? [];
  const env = volume.resource?.scope ?? "";
  const name = volume.resource?.name ?? "";
  const policies = (usePolicies().data?.policies ?? []).filter(
    (p) => p.environmentId === env && p.spec?.volume === name,
  );
  const destinations = useDestinations().data?.destinations ?? [];
  const [taking, setTaking] = useState(false);
  const [scheduling, setScheduling] = useState<{ editing?: BackupPolicyInfo }>();
  const may = useMay();
  const copy = volume.retiredDatabaseCopy;
  const copyHost = useSharedFleetView()?.servers?.find((server) => server.id === copy?.serverId);
  const copyOffline = copyHost && copyHost.connection !== Connection.CONNECTED;
  const copyServer = copy ? volume.servers.find((server) => server.serverId === copy.serverId) : undefined;
  const onlyServer = copy ? copyServer : volume.servers.length === 1 ? volume.servers[0] : undefined;
  const choice = [
    {
      id: volume.id,
      name,
      environment: env,
      ...(onlyServer ? { serverId: onlyServer.serverId, serverName: onlyServer.serverName } : {}),
    },
  ];
  const backUp =
    !copy || (copy.fenced && !copy.serverRemoved && !copy.exportIdentityMissing && !copyOffline && copyServer?.path) ? (
      <Button
        size="sm"
        icon="archive"
        onClick={() => setTaking(true)}
        {...may(BackupService.method.createBackup, { environment: env }).off}
      >
        {copy ? t`Export stopped copy` : t`Back up now`}
      </Button>
    ) : undefined;
  return (
    <section className="volume-backups" aria-labelledby="volume-backups">
      <div className="volume-section-head">
        <h2 className="dw-text-heading" id="volume-backups">
          <Trans>Backups</Trans>
        </h2>
        <span className="volume-spacer" />
        {backups.length > 0 ? backUp : null}
      </div>
      {copy?.fenced && !copy.serverRemoved && copy.exportIdentityMissing ? (
        <p>
          <Trans>Dockwell can’t verify when this volume was created, so export is unavailable.</Trans>
        </p>
      ) : copy?.fenced && !copy.serverRemoved && copyOffline ? (
        <p>
          <Trans>Export when {copyHost.name} reconnects.</Trans>
        </p>
      ) : null}
      {copy ? null : (
        <PoliciesPanel
          policies={policies}
          onAdd={() => setScheduling({})}
          onEdit={(policy) => setScheduling({ editing: policy })}
        />
      )}
      {backups.length === 0 ? (
        <EmptyState icon="archive" title={t`No backups of ${name} yet`} action={backUp} />
      ) : (
        <BackupRows backups={backups} caption={t`Backups of ${name}, newest first`} />
      )}
      {taking ? (
        <BackUpSheet
          volumes={choice}
          chosen={volume.id}
          serverId={copy?.serverId ?? ""}
          destinations={destinations}
          onClose={() => setTaking(false)}
        />
      ) : null}
      {scheduling ? (
        <PolicySheet
          volumes={choice}
          destinations={destinations}
          editing={scheduling.editing}
          onClose={() => setScheduling(undefined)}
        />
      ) : null}
    </section>
  );
}

/** Delete, through a plan, which says it destroys the data; off, with why, while an app mounts it. */
function DeleteVolume({ volume, size }: { volume: VolumeInfo; size?: "lg" }) {
  const { t, i18n } = useLingui();
  const sheet = useChangeSheet();
  const may = useMay();
  const name = volume.resource?.name ?? "";
  const mounting = [...new Map(volume.mountedBy.map((m) => [m.serviceId, m.service])).entries()];
  const users = new Intl.ListFormat(i18n.locale, { type: "conjunction" }).format(mounting.map(([, n]) => n));
  const whyId = useId();
  // While an app mounts it, why sits beside it, with the way to that app, not on hover or
  // at the top of the page alone (#793). Otherwise a role's refusal says why, as everywhere.
  const mounted = mounting.length > 0;
  const off = mounted
    ? ""
    : may(ChangeService.method.proposeChange, { environment: volume.resource?.scope ?? "" }).reason;
  const first = mounting[0];
  const firstName = first?.[1] ?? "";
  const why =
    mounted && first ? (
      <span className="volume-delete-why" id={whyId}>
        {t`${users} mounts it. Take it off first, then delete it.`}{" "}
        <RefLink kind="app" id={first[0]}>
          {t`Open ${firstName}`}
        </RefLink>
      </span>
    ) : null;
  const copy = volume.retiredDatabaseCopy;
  if (copy && (!copy.fenced || copy.serverRemoved)) return null;
  return (
    <span className="volume-delete">
      {why}
      <Button
        variant="danger"
        icon="trash"
        {...(size ? { size } : {})}
        off={off || undefined}
        disabled={mounted}
        aria-describedby={mounted ? whyId : undefined}
        onClick={() =>
          sheet.open({
            kind: "propose",
            summary: copy ? t`Delete the stopped copy ${name}` : t`Delete the volume ${name}`,
            edits: [{ resource: { kind: "volume", scope: volume.resource?.scope ?? "", name }, delete: true }],
          })
        }
      >
        <Trans>Delete</Trans>
      </Button>
    </span>
  );
}

/** Back where you came from, as the page opens from a database, a backup or a project; More with nowhere before (#793). */
function BackButton() {
  const { t } = useLingui();
  const router = useRouter();
  const canGoBack = useCanGoBack();
  if (!canGoBack) {
    return (
      <Link to="/more" className="mobile-header-button" aria-label={t`Back`}>
        <Icon name="arrow-left" size={20} />
      </Link>
    );
  }
  return (
    <button type="button" className="mobile-header-button" aria-label={t`Back`} onClick={() => router.history.back()}>
      <Icon name="arrow-left" size={20} />
    </button>
  );
}
