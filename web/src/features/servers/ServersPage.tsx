// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type Server, ServerService } from "@dockwell/api";
import {
  Button,
  Callout,
  cx,
  FleetGrid,
  type FleetGroup,
  type FleetServer,
  Glyph,
  Icon,
  PHONE_QUERY,
  Sheet,
  STATUS,
  StatusBadge,
  Table,
  type TableColumn,
  Tag,
  useMediaQuery,
  useUIStrings,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useNavigate } from "@tanstack/react-router";
import { type ReactNode, useCallback, useEffect, useMemo, useRef, useState } from "react";

import { RouterButtonLink } from "../../lib/links";
import { useApps } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { addressTail, MiddleName } from "../changes/MiddleName";
import { ActionMenu, type MenuAction } from "../shell/ActionMenu";
import { EmptyState } from "../shell/EmptyState";
import { ListPager, type ListPlace, ListToolbar, sortableColumns, useListPlace, useRowMenu } from "../shell/ListTools";
import { type ListPage, type ListSearch, pagedRows, sortedRows } from "../shell/list";
import { Page } from "../shell/Page";
import { AddServerSheet, dropHandedJoinTicket, useJoinStart } from "./AddServerSheet";
import {
  agentBehind,
  agentDiffers,
  agentVersionOf,
  UpgradeAgentTextLink,
  useControlVersion,
  useOutdatedAgents,
} from "./AgentUpdate";
import { CloudReviewRows } from "./CloudReview";
import { CopyButton } from "./CopyButton";
import { Connecting, FleetUnreadNote, usePageReconnecting } from "./FleetNotes";
import { LabelChips } from "./LabelChips";
import {
  defaultGroupKey,
  fleetLabels,
  groupBy,
  isProblem,
  type LabelGroup,
  labelSuggestions,
  matchesSelector,
  parseSelector,
  parseTerm,
  type Selector,
  selectorText,
  type Term,
  termText,
  withoutRegion,
} from "./labels";
import { MeshCard } from "./MeshCard";
import { type CloudProvider, ProvisionServerSheet, useCloudAccounts, useHetznerOptions } from "./ProvisionServer";
import { RenameServerSheet } from "./RenameServerSheet";
import { SchedulingState, useSchedulingMenu } from "./Scheduling";
import { ServerInspector } from "./ServerInspector";
import { byNeed, serverStatus } from "./server";
import { useServerLegendWords, useServerTiles } from "./tiles";
import { useFleet, useFleetUnread, useFleetView } from "./useFleet";
import { WaitingJoinTickets } from "./WaitingJoinTickets";
import "./ServersPage.css";

/** Which server Servers inspects, or that none is, and which servers it lists, as its URL says. */
export interface ServersSearch extends ListSearch {
  server?: string;
  /** The inspector was closed, so none opens on its own, a reload and Back included. */
  closed?: boolean;
  /** Add a server opens with the page, as the top bar's New offers it (#617). */
  add?: boolean;
  /** The servers it lists, by their labels, as a selector: "pool:web region:eu" (ADR 0091). */
  selector?: string;
  /** The key its tiles group by, or "none"; unset groups by region where servers have one. */
  group?: string;
}

/** What Group by says for no groups, in the URL: "-", which no label's key can be. */
export const NO_GROUPS = "-";

/** The number of rows on each page of the fleet table. */
export const TABLE_PAGE = 20;
const SORT_KEYS = ["name", "status", "cpu", "memory"] as const;

/**
 * Whether a server needs a look: it isn't reporting, hasn't connected, can't read Docker, or is strained,
 * which is whatever its badge doesn't call healthy, so the two can't disagree.
 */
function needsLook(server: Server): boolean {
  return serverStatus(server) !== "healthy";
}

/**
 * Every server, as Servers-List lays them out: each as a tile, then as a row with
 * its numbers and what runs there, and one inspected beside them. Without a server
 * in the URL, the first that needs a look is. On a phone, M-Servers: the tiles,
 * what needs attention, and the server chosen, with the way to its page.
 */
export function ServersPage({
  search,
  onSearch,
}: {
  search: ServersSearch;
  onSearch: (next: ServersSearch, how?: { replace?: boolean }) => void;
}) {
  const { t } = useLingui();
  const strings = useUIStrings();
  const fleet = useFleet();
  const unread = useFleetUnread();
  const status = usePageReconnecting(fleet.status);
  const phone = useMediaQuery(PHONE_QUERY);
  const replaceSearch = useCallback((next: ServersSearch) => onSearch(next, { replace: true }), [onSearch]);
  const place = useListPlace(search, replaceSearch, SORT_KEYS);
  const [adding, setAddingHere] = useState(false);
  const join = useJoinStart();
  const cloud = useHetznerOptions();
  const accounts = useCloudAccounts();
  const doConnected = !!accounts.data?.providers.find((p) => p.provider === "digitalocean")?.connected;
  const vultrConnected = !!accounts.data?.providers.find((p) => p.provider === "vultr")?.connected;
  const changeSheet = useChangeSheet();
  const changes = createClient(ChangeService, useTransport());
  const [cloudChoice, setCloudChoice] = useState(false);
  const [provisioning, setProvisioning] = useState<CloudProvider | undefined>();
  const refreshCloud = () => void cloud.refetch();
  // The address opens it, whenever it comes to ask, as from the command bar while this page is open: the sheet
  // takes the ticket that click started, if it's fresh, or offers Show the command (#800's review, M1).
  // biome-ignore lint/correctness/useExhaustiveDependencies: it opens as the address asks, once each time.
  useEffect(() => {
    if (search.add !== true) return;
    join.take();
    setAddingHere(true);
  }, [search.add]);
  // Closing the sheet takes its word out of the address, so a reload doesn't open it again.
  const setAdding = (open: boolean) => {
    // The ticket starts in the click itself, so its passkey may be asked for there (#800).
    if (open && (cloud.data?.connected || doConnected || vultrConnected)) {
      setCloudChoice(true);
      return;
    }
    if (open) join.start();
    else dropHandedJoinTicket();
    setAddingHere(open);
    if (!open && search.add) onSearch({ ...search, add: undefined }, { replace: true });
  };
  const mayAdd = useMay()(ServerService.method.createJoinTicket);
  const fleetServers = useMemo(
    () => (fleet.status === "connecting" ? [] : [...fleet.servers].sort((a, b) => a.name.localeCompare(b.name))),
    [fleet],
  );
  // A term the selector can't read matches no server, so the list never widens past what was asked.
  const selector = useMemo(() => parseSelector(search.selector ?? ""), [search.selector]);
  const terms = selector.terms;
  const tiles = useServerTiles(fleetServers, unread !== undefined);
  const servers = useMemo(() => {
    const byId = new Map(tiles.map((tile) => [tile.id, tile]));
    return sortedRows(
      fleetServers.filter(
        (s) =>
          matchesSelector(selector, s.labels) &&
          (s.name.toLowerCase().includes(place.query) || byId.get(s.id)?.ip?.includes(place.query)),
      ),
      place.sort,
      (server, key) => {
        const tile = byId.get(server.id);
        if (key === "status") return tile?.status;
        if (key === "cpu") return tile?.cpu;
        if (key === "memory") return tile?.mem;
        return server.name;
      },
    );
  }, [fleetServers, selector, tiles, place.query, place.sort]);
  const page = pagedRows(servers, place.page, TABLE_PAGE);
  const used = useMemo(() => fleetLabels(fleetServers), [fleetServers]);
  const groupKey = search.group === NO_GROUPS ? undefined : (search.group ?? defaultGroupKey(used));
  // Without a server in the URL, the one that needs a look first opens, by the ranking the Overview
  // names one by, once: it goes into the URL, so it stays as others come and go, and a reload or Back keeps it.
  const firstLook = byNeed(servers, serverStatus).find(needsLook)?.id;
  const pick = search.server === undefined && !search.closed ? firstLook : undefined;
  useEffect(() => {
    if (pick) replaceSearch({ ...search, server: pick });
  }, [pick, replaceSearch, search]);

  if (fleet.status === "connecting") {
    return (
      // At the width it takes once the fleet arrives, so the page doesn't change size then.
      <Page width="wide" title={t`Servers`}>
        <Connecting error={fleet.error} shape="list" />
      </Page>
    );
  }
  const count = strings.fleetGrid.servers(fleetServers.length);
  const controlServer = fleetServers.find((s) => s.controlServer);
  const control = controlServer ? { id: controlServer.id, name: controlServer.name } : undefined;
  const chosenId = search.server ?? pick;
  const chosen = chosenId ? servers.find((s) => s.id === chosenId) : undefined;
  // Each choice is a step Back goes through; closing is one too.
  const select = (id: string | undefined) => {
    const nextPage = id ? Math.floor(servers.findIndex((server) => server.id === id) / TABLE_PAGE) : page.page;
    onSearch({
      ...search,
      q: place.typed || undefined,
      server: id,
      closed: id ? undefined : true,
      page: nextPage > 0 ? nextPage + 1 : undefined,
    });
  };
  const setSelector = (next: Selector) => {
    const text = selectorText(next.terms, next.bad);
    onSearch({ ...search, page: undefined, selector: text !== "" ? text : undefined });
  };
  const setGroup = (key: string | undefined) =>
    onSearch({ ...search, group: key === defaultGroupKey(used) ? undefined : (key ?? NO_GROUPS) }, { replace: true });
  const mapServers = servers.length > 100 ? page.rows : servers;
  const groups = groupKey ? groupBy(phone ? page.rows : mapServers, groupKey) : undefined;
  const regions = used.get("region")?.length ?? 0;
  const regionWords = plural(regions, { one: "# region", other: "# regions" });
  // The servers without a region are said apart, so the lead never puts them in one.
  const without = withoutRegion(fleetServers);
  const withoutWords = plural(without, { one: "# without a region", other: "# without a region" });
  const lead =
    regions === 0
      ? count
      : without > 0
        ? t`${count} in ${regionWords}, ${withoutWords}`
        : t`${count} in ${regionWords}`;

  return (
    // The list with its inspector beside it, as Servers-List lays them out, uses the room: a wide page
    // (Layout in design/system/README.md).
    <Page
      width="wide"
      title={t`Servers`}
      // The summary over the list says how many and how they are, so the lead says only what it doesn't.
      lead={!phone && servers.length > 1 && regions === 0 ? undefined : lead}
      phoneSub={lead}
      status={status}
      actions={
        <Button variant="primary" icon="plus" onClick={() => setAdding(true)} {...mayAdd.off}>
          <Trans>Add server</Trans>
        </Button>
      }
      phoneAction={
        // A header icon has no room for a reason: it's there only for whoever may use it.
        mayAdd.allowed ? (
          <button
            type="button"
            className="mobile-header-button"
            aria-label={t`Add server`}
            onClick={() => setAdding(true)}
          >
            <Icon name="plus" size={20} />
          </button>
        ) : undefined
      }
    >
      {unread ? <FleetUnreadNote why={unread.why} heard={unread.heard} /> : null}
      <WaitingJoinTickets />
      {fleetServers.length > 0 ? (
        <MeshCard
          key={fleetServers.length > 1 ? "fleet" : "solo"}
          showSetup={fleetServers.length > 1}
          fleetSize={fleetServers.length}
        />
      ) : null}
      {fleetServers.length > 0 ? <ListToolbar place={place} label={t`Filter servers`} /> : null}
      {used.size > 0 || terms.length > 0 || selector.bad.length > 0 ? (
        <ServersSelector
          selector={selector}
          used={used}
          matching={servers.length}
          groupKey={groupKey}
          onTerms={setSelector}
          onGroup={setGroup}
        />
      ) : null}
      {fleetServers.length > 0 && servers.length === 0 ? (
        <section className="dw-panel servers-none">
          <span>
            <Trans>No server matches</Trans>
          </span>
          <Button
            variant="ghost"
            size="sm"
            onClick={() => {
              place.clearQuery();
              onSearch({ ...search, q: undefined, page: undefined, selector: undefined });
            }}
          >
            <Trans>Clear the filter</Trans>
          </Button>
        </section>
      ) : servers.length === 0 ? (
        <EmptyState
          icon="server"
          title={<Trans>No servers yet</Trans>}
          action={
            <Button variant="primary" icon="plus" onClick={() => setAdding(true)} {...mayAdd.off}>
              <Trans>Add server</Trans>
            </Button>
          }
        />
      ) : phone ? (
        <>
          <PhoneServers
            servers={page.rows}
            chosen={chosen}
            select={select}
            unknown={unread !== undefined}
            groups={groups}
            groupKey={groupKey}
          />
          <ListPager page={page} onPage={place.setPage} />
        </>
      ) : (
        <WideServers
          servers={servers}
          chosen={chosen}
          select={select}
          unknown={unread !== undefined}
          groups={groups}
          groupKey={groupKey}
          selector={terms}
          place={place}
          page={page}
          mapServers={mapServers}
        />
      )}
      {fleet.status === "live" &&
        cloud.data?.connected &&
        cloud.data.servers
          .filter((item) => item.cleanupNeeded || !fleetServers.some((server) => server.id === item.serverId))
          .map((item) => (
            <Callout
              key={item.name}
              tone="warning"
              title={t`${item.name} is still at Hetzner`}
              actions={
                <Button
                  size="sm"
                  variant="ghost"
                  onClick={() =>
                    changeSheet.open({
                      kind: "plan",
                      make: () => changes.planDeleteCloudServer({ name: item.name }),
                      onClose: refreshCloud,
                    })
                  }
                >
                  <Trans>Review deletion</Trans>
                </Button>
              }
            >
              {item.providerId ? (
                <Trans>Hetzner ID {item.providerId} may still incur charges.</Trans>
              ) : (
                <Trans>Review what remains before deleting it at Hetzner.</Trans>
              )}
            </Callout>
          ))}
      {fleet.status === "live" && (
        <>
          <CloudReviewRows provider="digitalocean" inFleet={(id) => fleetServers.some((server) => server.id === id)} />
          <CloudReviewRows provider="vultr" inFleet={(id) => fleetServers.some((server) => server.id === id)} />
        </>
      )}
      {cloudChoice && (
        <Sheet open title={t`Add server`} onClose={() => setCloudChoice(false)}>
          <div className="cloud-server-choice">
            {cloud.data?.connected && (
              <Button
                variant="primary"
                onClick={() => {
                  setCloudChoice(false);
                  setProvisioning("hetzner");
                }}
              >
                <Trans>Create on Hetzner</Trans>
              </Button>
            )}
            {doConnected && (
              <Button
                variant={cloud.data?.connected ? "secondary" : "primary"}
                onClick={() => {
                  setCloudChoice(false);
                  setProvisioning("digitalocean");
                }}
              >
                <Trans>Create on DigitalOcean</Trans>
              </Button>
            )}
            {vultrConnected && (
              <Button
                variant={cloud.data?.connected || doConnected ? "secondary" : "primary"}
                onClick={() => {
                  setCloudChoice(false);
                  setProvisioning("vultr");
                }}
              >
                <Trans>Create on Vultr</Trans>
              </Button>
            )}
            <Button
              variant="secondary"
              onClick={() => {
                setCloudChoice(false);
                join.start();
                setAddingHere(true);
              }}
            >
              <Trans>Join an existing server</Trans>
            </Button>
          </div>
        </Sheet>
      )}
      {provisioning && (
        <ProvisionServerSheet
          provider={provisioning}
          close={() => setProvisioning(undefined)}
          refresh={() => {
            refreshCloud();
            void accounts.refetch();
          }}
        />
      )}
      {/* ?add opens it only for someone who may add a server (ADR 0059). */}
      {adding && mayAdd.allowed ? (
        <AddServerSheet control={control} started={join.started} onClose={() => setAdding(false)} />
      ) : null}
    </Page>
  );
}

interface ListProps {
  servers: readonly Server[];
  chosen: Server | undefined;
  select: (id: string | undefined) => void;
  /** What the fleet last said can't stand, so nobody can say how any server is. */
  unknown: boolean;
  /** The servers by groupKey's value, for the tiles; undefined for one group. */
  groups?: LabelGroup[] | undefined;
  groupKey?: string | undefined;
  /** The selector they match, for the table's caption. */
  selector?: readonly Term[];
}

/**
 * The selector over the list, as Servers-List draws it: its terms as chips, a field
 * that takes another and offers the labels the fleet uses, how many servers match,
 * and Group by, region first.
 */
function ServersSelector({
  selector,
  used,
  matching,
  groupKey,
  onTerms,
  onGroup,
}: {
  selector: Selector;
  used: Map<string, string[]>;
  matching: number;
  groupKey: string | undefined;
  onTerms: (next: Selector) => void;
  onGroup: (key: string | undefined) => void;
}) {
  const { t } = useLingui();
  const keys = [...used.keys()];
  const { terms, bad } = selector;
  const withTerms = (next: readonly Term[]) => onTerms({ terms: [...next], bad });
  return (
    <div className="servers-selector">
      <LabelChips
        className="servers-selector-field"
        label={t`Add a label to the selector`}
        icon="filter"
        chips={[
          ...terms.map((term) => ({
            text: termText(term),
            key: `${term.not ? "!" : ""}${term.key}`,
            value: term.hasValue ? term.value : undefined,
          })),
          ...bad.map((b) => ({ text: b.text, key: b.text, problem: b.problem })),
        ]}
        onAdd={(text) => {
          const term = parseTerm(text);
          if (isProblem(term)) return;
          withTerms([...terms.filter((x) => termText(x) !== termText(term)), term]);
        }}
        onRemove={(i) =>
          i < terms.length
            ? withTerms(terms.filter((_, j) => j !== i))
            : onTerms({ terms, bad: bad.filter((_, j) => j !== i - terms.length) })
        }
        check={(text) => {
          const term = parseTerm(text);
          return isProblem(term) ? term : undefined;
        }}
        suggestions={labelSuggestions(used)}
        placeholder={t`label:value`}
        after={
          terms.length > 0 || bad.length > 0 ? (
            <span className="label-chips-after">{plural(matching, { one: "# matches", other: "# match" })}</span>
          ) : null
        }
      />
      {keys.length > 0 ? (
        <label className="dw-btn dw-btn-secondary dw-btn-md servers-group">
          <Icon name="layers" size={16} />
          <span className="dw-sr">{t`Group the servers`}</span>
          <select value={groupKey ?? ""} onChange={(e) => onGroup(e.target.value || undefined)}>
            {keys.map((k) => (
              <option key={k} value={k}>
                {t`Group by ${k}`}
              </option>
            ))}
            <option value="">{t`No groups`}</option>
          </select>
          <Icon name="chevron-down" size={14} />
        </label>
      ) : null}
    </div>
  );
}

/**
 * The tiles and the table, with the inspector beside them while a server is chosen. It
 * stays in view as the page scrolls; where it wraps below the table, a choice brings it
 * into view, and closing it puts the keyboard back on the row it was about.
 */
function WideServers({
  servers,
  chosen,
  select,
  unknown,
  groups,
  groupKey,
  selector,
  place,
  page,
  mapServers,
}: ListProps & { place: ListPlace; page: ListPage<Server>; mapServers: readonly Server[] }) {
  const { t } = useLingui();
  // Picking servers is for a fleet action, so it's there for whoever may plan one (ADR 0094).
  // With one server there's no fleet to act on, so its row has nothing to pick (PRD principle 4).
  const { fleet } = useFleetView();
  const mayAct = useMay()(ChangeService.method.planReboot, { install: true }).allowed && fleet;
  const [picked, setPicked] = useState<ReadonlySet<string>>(new Set());
  // What the selector leaves out isn't picked any more.
  const shownPicked = servers.filter((s) => picked.has(s.id));
  const tiles = useServerTiles(mapServers, unknown);
  const legendWords = useServerLegendWords();
  // An older agent leaves a tile healthy, so the legend counts it apart, drawn degraded (#1049, B1).
  const { outdated } = useOutdatedAgents(unknown ? [] : mapServers);
  const legendMore =
    outdated.length > 0
      ? [
          {
            key: "older-agent",
            status: "degraded" as const,
            label: plural(outdated.length, { one: "# on an older agent", other: "# on older agents" }),
          },
        ]
      : undefined;
  const tileGroups = useTileGroups(tiles, groups, groupKey);
  const few = servers.length <= FEW_SERVERS && !tileGroups;
  const layout = useRef<HTMLDivElement>(null);
  const after = useRef<{ reveal?: boolean; focus?: string }>({});
  const choose = (id: string | undefined) => {
    after.current = id ? { reveal: true } : { focus: chosen?.id };
    select(id);
  };
  useEffect(() => {
    const { reveal, focus } = after.current;
    after.current = {};
    const box = layout.current;
    if (!box) return;
    if (focus) box.querySelector<HTMLElement>(`.servers-row-${CSS.escape(focus)}`)?.focus();
    if (!reveal) return;
    const inspector = box.querySelector<HTMLElement>(".servers-inspector");
    const main = box.querySelector<HTMLElement>(".servers-main");
    // A sticky inspector's vertical offset changes as the page scrolls.
    // When the flex layout wraps, both panels start at the same horizontal position.
    if (inspector && main && Math.abs(inspector.getBoundingClientRect().left - main.getBoundingClientRect().left) < 1) {
      inspector.scrollIntoView?.({ block: "nearest", behavior: "smooth" });
    }
  });
  return (
    <div ref={layout} className={cx("servers-layout", chosen && "is-inspecting")}>
      <div className="servers-main">
        {/* A map is for telling many apart at a glance. One server is its row, which says the same and more. */}
        {servers.length > 1 ? (
          <section className={cx("dw-panel servers-map", few && "is-compact")} aria-label={t`Servers at a glance`}>
            {/* A few servers are each a row just below: one line says how they are, with their tiles,
                and nothing names the one hovered. */}
            <FleetGrid
              servers={tileGroups ? undefined : tiles}
              groups={tileGroups}
              selectedId={chosen?.id}
              onSelect={(s) => choose(s.id)}
              readout={!few}
              legendWords={legendWords}
              {...(legendMore ? { legendMore } : {})}
            />
          </section>
        ) : null}
        <ServersTable
          servers={page.rows}
          tiles={tiles}
          chosen={chosen}
          select={choose}
          unknown={unknown}
          selector={selector}
          place={place}
          page={page}
          picked={mayAct ? picked : undefined}
          onPick={setPicked}
          pickedBar={
            shownPicked.length > 0 ? <PickedBar picked={shownPicked} onClear={() => setPicked(new Set())} /> : null
          }
        />
      </div>
      {chosen ? (
        <ServerInspector key={chosen.id} server={chosen} unknown={unknown} onClose={() => choose(undefined)} />
      ) : null}
    </div>
  );
}

/** Up to this many servers, ungrouped, the map is one line, and names none on hover, as the rows under it name each. */
const FEW_SERVERS = 8;

/** Every server as a row: its address, its state, its numbers, and what runs there. */
function ServersTable({
  servers,
  unknown,
  tiles,
  chosen,
  select,
  selector,
  place,
  page,
  picked,
  onPick,
  pickedBar,
}: ListProps & {
  tiles: readonly FleetServer[];
  place: ListPlace;
  page: ListPage<Server>;
  /** The servers picked for a fleet action; undefined offers no checkboxes. */
  picked?: ReadonlySet<string> | undefined;
  onPick?: (next: ReadonlySet<string>) => void;
  /** The selection bar above the table, sharing its 12px stack gap as Servers-List draws it. */
  pickedBar?: ReactNode;
}) {
  const { t } = useLingui();
  const navigate = useNavigate();
  const context = useRowMenu<Server>();
  const runs = useRunsByServer();
  const control = useControlVersion();
  const mayRename = useMay()(ServerService.method.renameServer).allowed;
  // Cordon, Drain and Uncordon, as the server's own header menu has them: a row's cells say its state, and its
  // menu holds what changes it, so no row grows a button the others don't have (ADR 0118).
  const scheduling = useSchedulingMenu(useFleetView().fleet);
  const [renaming, setRenaming] = useState<string>();
  const renamed = renaming ? servers.find((s) => s.id === renaming) : undefined;
  const byId = new Map(tiles.map((tile) => [tile.id, tile]));
  const rows = servers;
  const matching = selectorText(selector ?? []);
  const actionsFor = (server: Server): MenuAction[] => [
    { id: "inspect", label: t`Inspect`, onSelect: () => select(server.id) },
    {
      id: "open",
      label: t`Open server`,
      icon: "server",
      onSelect: () => void navigate({ to: "/servers/$serverId", params: { serverId: server.id } }),
    },
    ...(mayRename
      ? [{ id: "rename", label: t`Rename`, icon: "edit" as const, onSelect: () => setRenaming(server.id) }]
      : []),
    ...scheduling(server),
  ];
  return (
    <section className="servers-table" aria-label={t`Server list`}>
      {pickedBar}
      <Table<Server>
        className="servers-list-table"
        density="compact"
        caption={
          place.sort
            ? t`Servers`
            : matching
              ? t`Servers matching ${matching}, sorted by name`
              : t`Servers, sorted by name`
        }
        rows={rows}
        rowKey="id"
        rowClassName={(s) => `servers-row-${s.id}`}
        selectedKey={chosen?.id ?? null}
        onRowClick={(s) => select(s.id)}
        onRowContextMenu={(server, at, element) =>
          context.open(server, at, element, {
            label: t`Actions for ${server.name}`,
            actions: actionsFor(server),
          })
        }
        columns={sortableColumns<Server>(
          [
            ...(picked && onPick
              ? [
                  {
                    key: "pick",
                    header: <PickAll rows={rows} picked={picked} onPick={onPick} />,
                    width: 40,
                    // Named by the server's name in its row, so the row is named as it was, by the server first.
                    render: (s: Server) => {
                      return (
                        <input
                          type="checkbox"
                          className="servers-pick"
                          aria-labelledby={`servers-name-${s.id}`}
                          checked={picked.has(s.id)}
                          onChange={(e) => {
                            const next = new Set(picked);
                            if (e.target.checked) next.add(s.id);
                            else next.delete(s.id);
                            onPick(next);
                          }}
                        />
                      );
                    },
                  },
                ]
              : []),
            {
              // A share of the row, as each column has, so the room spreads over all of them: a long name or
              // address is shortened in the middle, so the name needn't take it all (#1008's review, M4). A fixed
              // table reads percentages; it takes clamp() as no width at all.
              key: "name",
              primary: true,
              header: t`Server`,
              width: "28%",
              render: (s) => {
                const ip = byId.get(s.id)?.ip;
                // A long name or address keeps its start and its end in its column, whole on hover and to copy.
                return (
                  <span className="dw-cell">
                    <span className="dw-cell-title servers-table-name" id={`servers-name-${s.id}`}>
                      <MiddleName name={s.name} fit />
                    </span>
                    {ip ? (
                      <span className="servers-table-address" title={ip}>
                        <code className="dw-cell-sub">
                          <MiddleName name={ip} tail={addressTail(ip)} fit />
                        </code>
                        <CopyButton text={ip} label={t`Copy ${ip}`} />
                      </span>
                    ) : null}
                  </span>
                );
              },
            },
            {
              key: "status",
              header: t`Status`,
              width: "22%",
              render: (s) => {
                // Its state, with why it isn't well; then, on a line of its own, what it is to the fleet and whether
                // the scheduler places on it, each a tag in words.
                const tile = byId.get(s.id);
                const role = s.controlServer ? <Tag words>{t`Control server`}</Tag> : null;
                const placing = <SchedulingState server={s} />;
                const tagged = role !== null || s.cordoned || s.drainChangeId !== "";
                const behind = !unknown && agentBehind(s, control);
                const differs = !unknown && agentDiffers(s, control);
                const version = agentVersionOf(s);
                return (
                  <span className="servers-table-status">
                    <StatusBadge
                      status={tile?.status ?? serverStatus(s)}
                      label={tile?.state}
                      labelIsState={tile?.state !== undefined}
                    />
                    {/* Why, or since when, on a line of its own under the state, as the address sits under the name,
                        so neither is cut short (#1049, G1). */}
                    {tile?.note ? <span className="servers-table-note">{tile.note}</span> : null}
                    {/* An older agent, on a line of its own under the state, with its fix (#1049, B1); one that only
                        differs from a development build, its version alone. */}
                    {(behind || differs) && version ? (
                      <span className="servers-table-agent">
                        {behind ? <Glyph shape="triangle" size={8} /> : null}
                        <span>{t`Agent ${version}`}</span>
                        {/* A row's click inspects the server; a link in it opens the fleet action instead. */}
                        {behind ? <UpgradeAgentTextLink serverId={s.id} /> : null}
                      </span>
                    ) : null}
                    {tagged ? (
                      <span className="servers-table-tags">
                        {role}
                        {placing}
                      </span>
                    ) : null}
                  </span>
                );
              },
            },
            {
              key: "cpu",
              header: t`CPU`,
              width: "8%",
              align: "right",
              render: (s) => percent(byId.get(s.id)?.cpu),
            },
            {
              key: "memory",
              header: t`Memory`,
              width: "10%",
              align: "right",
              render: (s) => percent(byId.get(s.id)?.mem),
            },
            {
              key: "runs",
              header: t`Runs`,
              // What the others leave: the apps a server runs are often the row's longest words.
              muted: true,
              render: (s) => {
                const said = runs.get(s.id) ?? "";
                return said ? (
                  <span className="servers-table-runs" title={said}>
                    {said}
                  </span>
                ) : (
                  <span aria-hidden="true">—</span>
                );
              },
            },
            {
              key: "actions",
              header: <span className="dw-sr">{t`Actions`}</span>,
              width: 44,
              render: (server) => <ActionMenu label={t`Actions for ${server.name}`} actions={actionsFor(server)} />,
            },
          ] satisfies TableColumn<Server>[],
          place,
          SORT_KEYS,
        )}
      />
      <ListPager page={page} onPage={place.setPage} />
      {context.element}
      {renamed ? <RenameServerSheet server={renamed} onClose={() => setRenaming(undefined)} /> : null}
    </section>
  );
}

/** The table's header checkbox: picks every row shown, or none, and shows some picked as mixed. */
function PickAll({
  rows,
  picked,
  onPick,
}: {
  rows: readonly Server[];
  picked: ReadonlySet<string>;
  onPick: (next: ReadonlySet<string>) => void;
}) {
  const { t } = useLingui();
  const shown = rows.filter((s) => picked.has(s.id)).length;
  const every = rows.length > 0 && shown === rows.length;
  return (
    <input
      type="checkbox"
      className="servers-pick"
      aria-label={t`Pick every server shown`}
      checked={every}
      ref={(el) => {
        if (el) el.indeterminate = shown > 0 && !every;
      }}
      onChange={() => {
        const next = new Set(picked);
        for (const row of rows) {
          if (every) next.delete(row.id);
          else next.add(row.id);
        }
        onPick(next);
      }}
    />
  );
}

/** What's picked, as Servers-List's bar says it: how many, their names, Clear, and Run fleet action. */
function PickedBar({ picked, onClear }: { picked: readonly Server[]; onClear: () => void }) {
  const { t } = useLingui();
  const count = picked.length;
  const names = picked.map((s) => s.name).join(", ");
  return (
    <section className="servers-picked" aria-label={t`Picked servers`}>
      <span className="servers-picked-count">{plural(count, { one: "# selected", other: "# selected" })}</span>
      <code className="servers-picked-names">{names}</code>
      <Button variant="ghost" size="sm" onClick={onClear}>
        <Trans>Clear</Trans>
      </Button>
      <RouterButtonLink
        to="/fleet-actions"
        search={{ servers: picked.map((s) => s.id).join(",") }}
        variant="secondary"
        size="sm"
        icon="play"
      >
        <Trans>Run fleet action</Trans>
      </RouterButtonLink>
    </section>
  );
}

/**
 * The tiles by the groups the servers are in, each named by its value, with those
 * without the key last, as "No region"; undefined while there's one group or none.
 */
function useTileGroups(
  tiles: readonly FleetServer[],
  groups: LabelGroup[] | undefined,
  key: string | undefined,
): FleetGroup[] | undefined {
  const { t } = useLingui();
  const none = key ? t`No ${key}` : "";
  return useMemo(() => {
    if (!groups || groups.length < 2) return undefined;
    const byId = new Map(tiles.map((tile) => [tile.id, tile]));
    return groups.map((g) => ({
      label: g.value ?? none,
      servers: g.servers.map((s) => byId.get(s.id)).filter((tile): tile is FleetServer => tile !== undefined),
    }));
  }, [tiles, groups, none]);
}

function percent(value: number | null | undefined) {
  return value == null ? <span aria-hidden="true">—</span> : `${value}%`;
}

/**
 * The apps on each server, by name, as their deployments say: a name that two apps
 * share, in two projects, once with how many, as "db ×2".
 */
function useRunsByServer(): Map<string, string> {
  // Apps as Apps lists them: a website's own services are on Websites (ADR 0039).
  const services = useApps();
  return useMemo(() => {
    const names = new Map<string, Map<string, number>>();
    for (const s of services.data ?? []) {
      const name = s.resource?.name ?? s.id;
      for (const d of s.deployments) {
        const on = names.get(d.serverId) ?? new Map<string, number>();
        on.set(name, (on.get(name) ?? 0) + 1);
        names.set(d.serverId, on);
      }
    }
    const out = new Map<string, string>();
    for (const [server, on] of names) {
      const said = [...on.entries()]
        .sort(([a], [b]) => a.localeCompare(b))
        .map(([name, n]) => (n > 1 ? `${name} ×${n}` : name));
      out.set(server, said.join(", "));
    }
    return out;
  }, [services.data]);
}

/** One section of the phone's list: a heading, how many, and a row for each server, its status and why. */
function PhoneList({
  id,
  heading,
  servers,
  byId,
  chosen,
  select,
}: {
  id: string;
  heading: ReactNode;
  servers: readonly Server[];
  byId: ReadonlyMap<string, FleetServer>;
  chosen: string | undefined;
  select: (id: string) => void;
}) {
  const strings = useUIStrings();
  return (
    <section className="servers-phone-section" aria-labelledby={id}>
      <div className="servers-phone-head">
        <h2 className="dw-text-heading" id={id}>
          {heading}
        </h2>
        <span>{strings.fleetGrid.servers(servers.length)}</span>
      </div>
      <ul className="dw-panel servers-phone-list">
        {servers.map((s) => {
          const status = byId.get(s.id)?.status ?? serverStatus(s);
          const state = byId.get(s.id)?.state ?? strings.status[status];
          const why = byId.get(s.id)?.note;
          return (
            <li key={s.id}>
              <button
                type="button"
                className={cx("servers-phone-row", s.id === chosen && "is-chosen")}
                data-server={s.id}
                aria-pressed={s.id === chosen}
                onClick={() => select(s.id)}
              >
                <StatusBadge status={status} label="" />
                <span className="servers-phone-text">
                  <span className="servers-phone-name">{s.name}</span>
                  <span className="servers-phone-sub">
                    <span
                      className={cx("servers-phone-word", status !== "healthy" && `dw-tone-${STATUS[status].tone}`)}
                    >
                      {state}
                    </span>
                    {why ? <span> · {why}</span> : null}
                    {s.controlServer ? (
                      <span>
                        {" · "}
                        <Trans>Control server</Trans>
                      </span>
                    ) : null}
                    {s.drainChangeId ? (
                      <span>
                        {" · "}
                        <Trans>Draining</Trans>
                      </span>
                    ) : s.cordoned ? (
                      <span>
                        {" · "}
                        <Trans>Cordoned</Trans>
                      </span>
                    ) : null}
                  </span>
                </span>
              </button>
            </li>
          );
        })}
      </ul>
    </section>
  );
}

/**
 * Lets go of the server chosen on a phone once the person moves on: drags or wheels the list along, or taps anywhere
 * but the bar, a row or a tile, so the bar held above the tab bar never sits over rows they're reading (#1049, G2).
 * Scrolling that keyboard focus brings about keeps it, so Tab still reaches the bar's Open.
 */
function useClearOnLeave(chosen: string | undefined, select: (id: string | undefined) => void) {
  // The page makes select anew each render; the listeners stay put for as long as one server is chosen.
  const latest = useRef(select);
  latest.current = select;
  useEffect(() => {
    if (!chosen) return;
    const clear = () => latest.current(undefined);
    const inBar = (target: EventTarget | null) =>
      target instanceof Element && target.closest(".servers-phone-chosen") !== null;
    let startY: number | undefined;
    let wheeled = 0;
    const onTouchStart = (event: TouchEvent) => {
      startY = inBar(event.target) ? undefined : event.touches[0]?.clientY;
    };
    const onTouchMove = (event: TouchEvent) => {
      const y = event.touches[0]?.clientY;
      if (startY !== undefined && y !== undefined && Math.abs(y - startY) > 24) clear();
    };
    const onWheel = (event: WheelEvent) => {
      if (inBar(event.target)) return;
      wheeled += Math.abs(event.deltaY);
      if (wheeled > 24) clear();
    };
    const onDown = (event: PointerEvent) => {
      const el = event.target instanceof Element ? event.target : null;
      if (el?.closest(".servers-phone-chosen, .servers-phone-row, .servers-map")) return;
      clear();
    };
    document.addEventListener("touchstart", onTouchStart, { passive: true });
    document.addEventListener("touchmove", onTouchMove, { passive: true });
    document.addEventListener("wheel", onWheel, { passive: true });
    document.addEventListener("pointerdown", onDown);
    return () => {
      document.removeEventListener("touchstart", onTouchStart);
      document.removeEventListener("touchmove", onTouchMove);
      document.removeEventListener("wheel", onWheel);
      document.removeEventListener("pointerdown", onDown);
    };
  }, [chosen]);
}

/**
 * On a phone: the tiles, the servers that need attention (or every server, when
 * none does), and the one chosen, above the tab bar, with the way to its page.
 */
function PhoneServers({ servers, chosen, select, unknown, groups, groupKey }: ListProps) {
  const { t } = useLingui();
  const strings = useUIStrings();
  const tiles = useServerTiles(servers, unknown);
  const legendWords = useServerLegendWords();
  const tileGroups = useTileGroups(tiles, groups, groupKey);
  const attention = servers.filter(needsLook);
  // Those that need a look come first, and then every other by name, so each is a tap away (#795).
  const others = servers.filter((s) => !needsLook(s));
  const byId = new Map(tiles.map((tile) => [tile.id, tile]));
  const row = { byId, chosen: chosen?.id, select };
  const tile = chosen ? byId.get(chosen.id) : undefined;
  const cpuWords = (cpu: number) => t`CPU ${cpu}%`;
  useClearOnLeave(chosen?.id, select);
  return (
    <>
      {servers.length > 1 ? (
        <section className="dw-panel servers-map" aria-label={t`Servers at a glance`}>
          <FleetGrid
            servers={tileGroups ? undefined : tiles}
            groups={tileGroups}
            size="sm"
            readout={false}
            legendWords={legendWords}
            picture
            selectedId={chosen?.id}
          />
        </section>
      ) : null}
      {attention.length > 0 ? (
        <PhoneList id="servers-phone-heading" heading={<Trans>Needs attention</Trans>} servers={attention} {...row} />
      ) : null}
      {others.length > 0 ? (
        <PhoneList
          id="servers-phone-others"
          heading={attention.length > 0 ? <Trans>Every other server</Trans> : <Trans>Every server</Trans>}
          servers={others}
          {...row}
        />
      ) : null}
      {chosen && tile ? (
        <section className="servers-phone-chosen" aria-label={t`Chosen server`}>
          <div className="servers-phone-chosen-text">
            <span className="servers-phone-chosen-name">
              <StatusBadge status={tile.status} label="" />
              <span>{chosen.name}</span>
            </span>
            <span className="servers-phone-sub">
              {[tile.state ?? strings.status[tile.status], tile.cpu != null ? cpuWords(tile.cpu) : "", tile.ip ?? ""]
                .filter(Boolean)
                .join(" · ")}
            </span>
          </div>
          <RouterButtonLink
            to="/servers/$serverId"
            params={{ serverId: chosen.id }}
            variant="primary"
            iconAfter="arrow-right"
          >
            <Trans>Open</Trans>
          </RouterButtonLink>
          <Button
            variant="ghost"
            icon="x"
            className="servers-phone-chosen-close"
            aria-label={t`Close ${chosen.name}`}
            onClick={() => {
              // The bar goes with its close: focus goes back to the row it was opened from (the review's L6).
              const id = chosen.id;
              select(undefined);
              requestAnimationFrame(() =>
                document.querySelector<HTMLElement>(`.servers-phone-row[data-server="${CSS.escape(id)}"]`)?.focus(),
              );
            }}
          />
        </section>
      ) : null}
    </>
  );
}
