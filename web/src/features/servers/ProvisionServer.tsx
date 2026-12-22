// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ChangeService, ChangeState, type CloudChoice, type CloudPrice, ServerService } from "@dockwell/api";
import { Advanced, Button, Callout, Loading, SelectField, Sheet, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useFleet } from "./useFleet";
import "./ProvisionServer.css";

export function useHetznerOptions(catalog = false, enabled = true) {
  const may = useMay()(ServerService.method.listHetznerOptions);
  return useQuery(ServerService.method.listHetznerOptions, { catalog }, { enabled: may.allowed && enabled });
}

/** Providers Dockwell creates servers at, other than Hetzner, by their API names (ADR 0146). */
export type CloudProvider = "hetzner" | "digitalocean" | "vultr";

export const providerTitle = (provider: string) =>
  provider === "digitalocean" ? "DigitalOcean" : provider === "vultr" ? "Vultr" : "Hetzner";

/** Each provider's summary: connected or not, and counts, which anyone who sees the fleet may read. */
export function useCloudAccounts() {
  const may = useMay()(ServerService.method.listCloudAccounts);
  return useQuery(ServerService.method.listCloudAccounts, {}, { enabled: may.allowed });
}

/** A connected provider's live catalog and its token's checks, an admin's read. */
export function useCloudCatalog(provider: string, enabled = true) {
  const may = useMay()(ServerService.method.listCloudCatalog, { install: true });
  return useQuery(
    ServerService.method.listCloudCatalog,
    { provider },
    { enabled: may.allowed && enabled, retry: false },
  );
}

/** What an admin reviews at a provider: its servers with their cost, and creates whose answer was lost. */
export function useCloudReview(provider: string, enabled = true) {
  const may = useMay()(ServerService.method.listCloudReview, { install: true });
  return useQuery(ServerService.method.listCloudReview, { provider }, { enabled: may.allowed && enabled });
}

const byLocation = (choices: readonly CloudChoice[], location: string) =>
  choices
    .filter(
      (choice) =>
        (!choice.locations.length || choice.locations.includes(location)) &&
        choice.prices.some((price) => price.location === location && price.monthly),
    )
    .sort(
      (a, b) =>
        Number(a.prices.find((price) => price.location === location)?.monthly) -
        Number(b.prices.find((price) => price.location === location)?.monthly),
    );

const optionsFor = (choices: readonly CloudChoice[]) =>
  choices.map((choice) => ({ value: choice.name, label: choice.label || choice.name }));

const chosen = (choices: readonly CloudChoice[], name: string) =>
  choices.find((choice) => choice.name === name)?.name ?? choices[0]?.name ?? "";

function Price({ price }: { price: CloudPrice | undefined }) {
  if (!price) return null;
  const { currency, monthly, hourly } = price;
  return (
    <p className="dw-text-caption">
      <Trans>
        {currency} {monthly} per month
      </Trans>
      {hourly && (
        <>
          {" "}
          ·{" "}
          <Trans>
            {currency} {hourly} per hour
          </Trans>
        </>
      )}
    </p>
  );
}

function CatalogState({
  read,
  provider = "hetzner",
}: {
  read: { error: unknown; data?: unknown; refetch: () => unknown };
  provider?: string;
}) {
  const { t } = useLingui();
  const title = providerTitle(provider);
  if (read.error)
    return (
      <Callout
        tone="critical"
        title={provider === "hetzner" ? t`Hetzner choices are unavailable` : t`${title} choices are unavailable`}
        actions={
          <Button onClick={() => void read.refetch()}>
            <Trans>Try again</Trans>
          </Button>
        }
      >
        {sentence(read.error as Error)}
      </Callout>
    );
  if (read.data)
    return (
      <Callout
        tone="info"
        title={provider === "hetzner" ? t`Hetzner is disconnected` : t`${title} is disconnected`}
        actions={
          <RouterButtonLink to="/settings/integrations">
            <Trans>Open Integrations</Trans>
          </RouterButtonLink>
        }
      />
    );
  return <Loading label={provider === "hetzner" ? t`Reading the Hetzner catalog` : t`Reading the ${title} catalog`} />;
}

export function ProvisionServerSheet({
  close,
  refresh,
  provider = "hetzner",
}: {
  close: () => void;
  refresh: () => void;
  provider?: CloudProvider;
}) {
  const { t } = useLingui();
  const hetzner = useHetznerOptions(true, provider === "hetzner");
  const other = useCloudCatalog(provider, provider !== "hetzner");
  const read =
    provider === "hetzner"
      ? hetzner
      : {
          ...other,
          data: other.data && {
            connected: true,
            locations: other.data.locations,
            serverTypes: other.data.sizes,
            images: other.data.images,
            sshKeys: other.data.sshKeys,
            pools: other.data.pools,
          },
        };
  const title = providerTitle(provider);
  const client = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [name, setName] = useState("");
  const [region, setRegion] = useState("");
  const [type, setType] = useState("");
  const [image, setImage] = useState("");
  const [key, setKey] = useState("");
  const [publicKey, setPublicKey] = useState("");
  const [pool, setPool] = useState("");
  const [labels, setLabels] = useState("");
  const data = read.data;
  const location = chosen(data?.locations ?? [], region);
  const types = byLocation(data?.serverTypes ?? [], location);
  const serverType = chosen(types, type);
  const selectedType = types.find((value) => value.name === serverType);
  const images = (data?.images ?? []).filter(
    (value) =>
      value.architecture === selectedType?.architecture &&
      (!value.locations.length || value.locations.includes(location)),
  );
  const selectedImage = chosen(images, image);
  const price = selectedType?.prices.find((p) => p.location === location);
  const valid = /^[a-z][a-z0-9-]{0,62}$/.test(name) && !name.endsWith("-") && price && selectedImage;
  const review = () => {
    close();
    sheet.open({
      kind: "plan",
      make: () =>
        client.planProvisionServer({
          provider: provider === "hetzner" ? "" : provider,
          name,
          location,
          serverType,
          image: selectedImage,
          sshKey: key,
          sshPublicKey: publicKey.trim(),
          pool,
          labels: labels.trim().split(/\s+/).filter(Boolean),
        }),
      onClose: refresh,
    });
  };
  return (
    <Sheet
      open
      title={provider === "hetzner" ? t`Create on Hetzner` : t`Create on ${title}`}
      onClose={close}
      className="app-sheet"
      footer={
        <Button variant="primary" disabled={!valid} onClick={review}>
          <Trans>Review server</Trans>
        </Button>
      }
    >
      {data?.connected ? (
        <div className="cloud-fields">
          <TextField label={t`Server name`} autoComplete="off" value={name} onChange={(e) => setName(e.target.value)} />
          <Price price={price} />
          <Advanced
            summary={[location, serverType, selectedImage, key || (publicKey ? t`Your SSH public key` : t`No SSH key`)]
              .filter(Boolean)
              .join(" · ")}
          >
            <div className="cloud-fields">
              <SelectField
                label={t`Location`}
                value={location}
                options={optionsFor(data.locations)}
                onChange={(e) => setRegion(e.target.value)}
              />
              <SelectField
                label={
                  provider === "hetzner" ? t`Server type` : t({ message: "Size", context: "a cloud server's plan" })
                }
                value={serverType}
                options={optionsFor(types)}
                onChange={(e) => setType(e.target.value)}
              />
              <SelectField
                label={t`Image`}
                value={selectedImage}
                options={optionsFor(images)}
                onChange={(e) => setImage(e.target.value)}
              />
              {data.sshKeys.length > 0 && (
                <SelectField
                  label={t`SSH key`}
                  value={key}
                  options={[{ value: "", label: t`No SSH key` }, ...optionsFor(data.sshKeys)]}
                  onChange={(e) => {
                    setKey(e.target.value);
                    if (e.target.value) setPublicKey("");
                  }}
                />
              )}
              <TextField
                label={t`SSH public key`}
                value={publicKey}
                autoComplete="off"
                onChange={(e) => {
                  setPublicKey(e.target.value);
                  if (e.target.value) setKey("");
                }}
              />
              {data.pools.length > 0 && (
                <SelectField
                  label={t`Pool`}
                  value={pool}
                  options={[{ value: "", label: t`No pool` }, ...data.pools.map((value) => ({ value, label: value }))]}
                  onChange={(e) => setPool(e.target.value)}
                />
              )}
              <TextField
                label={t`Labels`}
                hint={t`For example role:web or pool:edge`}
                value={labels}
                onChange={(e) => setLabels(e.target.value)}
              />
            </div>
          </Advanced>
        </div>
      ) : (
        <CatalogState read={read} provider={provider} />
      )}
    </Sheet>
  );
}

export function FleetEntrySheet({
  domain,
  ingressIds,
  close,
  refresh,
}: {
  domain: string;
  ingressIds: readonly string[];
  close: () => void;
  refresh: () => void;
}) {
  const { t } = useLingui();
  const read = useHetznerOptions(true);
  const client = createClient(ChangeService, useTransport());
  const sheet = useChangeSheet();
  const [region, setRegion] = useState("");
  const [pool, setPool] = useState("");
  const [type, setType] = useState("");
  const [floatingIp, setFloatingIp] = useState(false);
  const [poolName, setPoolName] = useState("");
  const [poolTargets, setPoolTargets] = useState<string[]>([]);
  const fleet = useFleet();
  const data = read.data;
  const location = chosen(data?.locations ?? [], region);
  const sizes = byLocation(data?.loadBalancerTypes ?? [], location);
  const loadBalancerType = chosen(sizes, type);
  const poolServers =
    fleet.status === "live"
      ? fleet.servers.filter(
          (server) =>
            !!server.cloud &&
            (!server.cloud.provider || server.cloud.provider === "hetzner") &&
            ingressIds.includes(server.id) &&
            !server.cordoned &&
            !server.drainChangeId &&
            (!floatingIp || server.cloud.location === location),
        )
      : [];
  const newPool = "+new";
  const selectedPool = pool || data?.pools[0] || newPool;
  const creatingPool = selectedPool === newPool;
  const selectedServers = poolTargets.filter((id) => poolServers.some((server) => server.id === id));
  const validPool = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$/.test(poolName) && !data?.pools.includes(poolName);
  const price = floatingIp
    ? data?.floatingIpPrices.find((p) => p.location === location)
    : sizes.find((size) => size.name === loadBalancerType)?.prices.find((p) => p.location === location);
  const plan = () => {
    if (creatingPool) {
      sheet.open({
        kind: "plan",
        make: () => client.planServerLabels({ serverIds: selectedServers, set: [`pool:${poolName}`] }),
        onClose: (change) => {
          if (change?.state === ChangeState.APPLIED) {
            setPool(poolName);
            void read.refetch();
            refresh();
          }
        },
      });
      return;
    }
    close();
    sheet.open({
      kind: "plan",
      make: () => client.planFleetEntry({ domain, location, pool: selectedPool, loadBalancerType, floatingIp }),
      onClose: refresh,
    });
  };
  return (
    <Sheet
      open
      title={t`Choose a Hetzner entry`}
      subtitle={domain}
      onClose={close}
      className="app-sheet"
      footer={
        <Button
          variant="primary"
          disabled={creatingPool ? !validPool || !selectedServers.length : !price}
          onClick={plan}
        >
          {creatingPool ? <Trans>Review pool</Trans> : <Trans>Review entry</Trans>}
        </Button>
      }
    >
      {data?.connected ? (
        <div className="cloud-fields">
          <SelectField
            label={t`Entry type`}
            value={floatingIp ? "floating" : "load"}
            options={[
              { value: "load", label: t`Load balancer` },
              { value: "floating", label: t`Floating IP` },
            ]}
            onChange={(e) => setFloatingIp(e.target.value === "floating")}
          />
          <SelectField
            label={t`Pool`}
            value={selectedPool}
            options={[
              ...data.pools.map((value) => ({ value, label: value })),
              { value: newPool, label: t`Create a pool` },
            ]}
            onChange={(e) => setPool(e.target.value)}
          />
          {creatingPool && (
            <fieldset className="cloud-fields">
              <legend className="dw-field-label">
                <Trans>Pool members</Trans>
              </legend>
              <TextField label={t`Pool name`} value={poolName} onChange={(e) => setPoolName(e.target.value)} />
              {poolServers.map((server) => (
                <label key={server.id} className="app-front-choice">
                  <input
                    type="checkbox"
                    checked={poolTargets.includes(server.id)}
                    onChange={(e) =>
                      setPoolTargets((ids) =>
                        e.target.checked ? [...ids, server.id] : ids.filter((id) => id !== server.id),
                      )
                    }
                  />
                  <span>
                    {server.name}
                    {server.labels["pool"] ? ` · ${server.labels["pool"]}` : ""}
                  </span>
                </label>
              ))}
              {fleet.status === "connecting" && <Loading label={t`Reading servers`} />}
              {fleet.status === "live" && poolServers.length === 0 && (
                <Callout
                  tone="info"
                  title={t`No Hetzner ingress servers are eligible`}
                  actions={
                    <RouterButtonLink to="/servers">
                      <Trans>Open Servers</Trans>
                    </RouterButtonLink>
                  }
                />
              )}
            </fieldset>
          )}
          <Price price={price} />
          <Advanced summary={[location, !floatingIp && loadBalancerType].filter(Boolean).join(" · ")}>
            <div className="cloud-fields">
              <SelectField
                label={t`Location`}
                value={location}
                options={optionsFor(data.locations)}
                onChange={(e) => setRegion(e.target.value)}
              />
              {!floatingIp && (
                <SelectField
                  label={t`Load balancer type`}
                  value={loadBalancerType}
                  options={optionsFor(sizes)}
                  onChange={(e) => setType(e.target.value)}
                />
              )}
            </div>
          </Advanced>
        </div>
      ) : (
        <CatalogState read={read} />
      )}
    </Sheet>
  );
}
