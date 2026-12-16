// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { type DockerInstall, DockerService, type Server } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";
import { useQuery } from "@tanstack/react-query";

function major(v: string) {
  return Number(v.split(".")[0]);
}
function newer(v: string, from: string) {
  return v.localeCompare(from, "en", { numeric: true }) > 0;
}

export function dockerChoices(installs: DockerInstall[]) {
  const first = installs[0];
  if (!first || installs.some((i) => i.kind !== "docker-ce")) return { majors: [], versions: [] };
  const versions = first.versions.filter((v) => installs.every((i) => i.versions.includes(v) && newer(v, i.version)));
  const majors = [...new Set(first.versions.map(major))].filter((m) =>
    installs.every((i) => i.versions.some((v) => major(v) === m && newer(v, i.version))),
  );
  return { majors, versions };
}

export function useDockerVersions(servers: Server[], choice: string) {
  const transport = useTransport();
  const { t } = useLingui();
  const ids = servers.map((s) => s.id);
  const read = useQuery({
    queryKey: ["fleetDockerVersions", ids],
    enabled: ids.length > 0,
    staleTime: 30000,
    retry: false,
    queryFn: async ({ signal }) => {
      const client = createClient(DockerService, transport);
      const rows = [];
      for (let i = 0; i < ids.length; i += 32) {
        const result = await client.getDockerOverview(
          { serverIds: ids.slice(i, i + 32), upgradeVersions: true },
          { signal },
        );
        rows.push(...result.serverSummaries);
      }
      return rows;
    },
  });
  const installs = (read.data ?? []).flatMap((s) => (s.install && !s.install.refusal ? [s.install] : []));
  const { majors, versions } = dockerChoices(installs);
  const option = (value: string, label: string, n: number) => {
    const disabled = installs.some((i) => i.newestTested < n);
    return { value, label: disabled ? t`${label} · Dockwell hasn't tested Docker ${n} yet` : label, disabled };
  };
  const options = [
    { value: "", label: t`Newest in each server's major`, disabled: false },
    ...majors.map((n) => option(String(n), t`Newest ${n}.x`, n)),
    ...versions.map((v) => option(v, v, major(v))),
  ];
  const selected = options.find((o) => o.value === choice && !o.disabled)?.value ?? "";
  if (choice && !options.some((o) => o.value === choice)) {
    options.push({ value: choice, disabled: true, label: t`${choice} · unavailable for this set` });
  }
  const upgrades = installs.flatMap((i) => {
    const v = i.versions.find(
      (v) =>
        major(v) <= i.newestTested &&
        (selected.includes(".")
          ? v === selected
          : i.kind === "docker.io" || major(v) === (Number(selected) || major(i.version))),
    );
    return v && newer(v, i.version) ? [v] : [];
  });
  const count = upgrades.length;
  const current = installs.length - count;
  const refused = servers.length - installs.length;
  const version = upgrades[0] ?? "";
  const reasons = [
    ...new Set(
      (read.data ?? []).flatMap((s) => {
        if (!s.install) return [t`upgrade the agent`];
        const why = s.install.refusal;
        if (!why) return [];
        if (why.includes("static or not owned")) return [t`static or unsupported install`];
        if (why.startsWith("snapd ")) return [t`Snap install`];
        return [why.split(". ")[0] || why];
      }),
    ),
  ];
  if (read.data && read.data.length < servers.length) reasons.push(t`Docker did not answer`);
  const why = reasons.join(", ");
  const line =
    version && upgrades.every((v) => v === version)
      ? t`${count} to ${version}, ${current} already there`
      : t`${count} upgrades, ${current} up to date`;
  const summary = read.data
    ? refused
      ? t`${line}, ${refused} can't: ${why}`
      : line
    : t`Restart Docker in waves and verify each server`;
  return { options, selected, summary, read };
}
