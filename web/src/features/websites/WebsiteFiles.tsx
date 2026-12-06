// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { useQuery } from "@connectrpc/connect-query";
import { type FileEntry, FileService, FileType } from "@dockwell/api";
import { Button, Callout, Icon, Loading, Panel, SkeletonRows, Table, type TableColumn } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { useMemo, useState } from "react";

import { reasonOf, sentence } from "../../lib/errors";
import { formatBytes, formatDay } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { join } from "../files/paths";
import { UploadSheet } from "../files/upload";
import { EmptyState } from "../shell/EmptyState";
import { MakeWebsiteFolder, useMissingWebsiteFolder } from "./MakeWebsiteFolder";
import { phpUser } from "./WebsiteFields";
import { useWebsiteValue } from "./WebsiteLayout";
import { kindOf, targetOf } from "./website";

/** A folder's own entries first, then its files, each by name, as Files lists them. */
function sorted(entries: readonly FileEntry[]): FileEntry[] {
  const folder = (e: FileEntry) =>
    e.type === FileType.DIRECTORY || (e.type === FileType.SYMLINK && e.linkType === FileType.DIRECTORY);
  return [...entries].sort((a, b) => Number(folder(b)) - Number(folder(a)) || a.name.localeCompare(b.name));
}

/**
 * A website's files: what's at the top of its folder, as Files reads it on its server,
 * each opening there, where it's edited and saved, and Upload, which puts files in it
 * from here. A website that sends its requests on has no folder of its own.
 */
export function WebsiteFiles() {
  const { t, i18n } = useLingui();
  const { row } = useWebsiteValue();
  const { site } = row;
  const kind = kindOf(site.spec);
  const root = targetOf(site.spec);
  const has = kind === "folder" || kind === "php";
  const missingFolder = useMissingWebsiteFolder(site.serverName, site.serverId);
  const serves = site.spec?.serves;
  const owner =
    serves?.case === "php" ? phpUser(serves.value.user) : serves?.case === "folder" ? serves.value.owner : undefined;
  const [uploading, setUploading] = useState(false);
  const listed = useQuery(
    FileService.method.listFiles,
    { serverId: site.serverId, path: root },
    { enabled: has && site.serverId !== "", retry: false, refetchOnWindowFocus: false },
  );
  const columns = useMemo<TableColumn<FileEntry>[]>(
    () => [
      {
        key: "name",
        primary: true,
        header: t`Name`,
        render: (e) => {
          const folder =
            e.type === FileType.DIRECTORY || (e.type === FileType.SYMLINK && e.linkType === FileType.DIRECTORY);
          return (
            <span className="website-file">
              <Icon name={folder ? "folder" : "file"} size={16} />
              <Link
                to="/servers/$serverId/files"
                params={{ serverId: site.serverId }}
                search={folder ? { path: join(root, e.name) } : { path: root, file: join(root, e.name) }}
                className="website-file-name"
              >
                {e.name}
              </Link>
            </span>
          );
        },
      },
      {
        key: "size",
        header: t`Size`,
        width: 120,
        align: "right",
        muted: true,
        render: (e) => (e.type === FileType.FILE ? formatBytes(e.sizeBytes, i18n.locale) : "—"),
      },
      {
        key: "mode",
        header: t`Mode`,
        width: 132,
        mono: true,
        muted: true,
        render: (e) => e.mode,
      },
      {
        key: "changed",
        header: t`Changed`,
        width: 104,
        align: "right",
        muted: true,
        render: (e) => (e.modifyTime ? formatDay(timestampDate(e.modifyTime), i18n.locale) : "—"),
      },
    ],
    [t, i18n, site.serverId, root],
  );

  if (!has) {
    return (
      <EmptyState icon="folder" title={<Trans>No folder of its own</Trans>}>
        <p>
          <Trans>It sends its requests on.</Trans>
        </p>
      </EmptyState>
    );
  }
  // Files go where the listing says the folder is, with every link followed.
  const folder = listed.data?.path ?? "";
  const upload = (size?: "lg") => (
    <Button
      icon="upload"
      variant={size ? "primary" : "secondary"}
      size={size ?? "sm"}
      onClick={() => setUploading(true)}
    >
      <Trans>Upload files</Trans>
    </Button>
  );
  const open = (
    <>
      {/* An empty folder offers it as its one action, below. */}
      {folder && (listed.data?.entries.length ?? 0) > 0 ? upload() : null}
      <RouterButtonLink
        to="/servers/$serverId/files"
        params={{ serverId: site.serverId }}
        search={{ path: root }}
        size="sm"
      >
        <Trans>Open in Files</Trans>
      </RouterButtonLink>
    </>
  );
  return (
    <div className="website-tab">
      <Panel
        title={
          <span className="website-files-title">
            <Icon name="folder" size={16} />
            <code>{root}</code>
          </span>
        }
        actions={open}
        flush
      >
        {listed.isPending ? (
          <Loading label={t`Loading its files`}>
            <SkeletonRows rows={5} lines={1} lead="icon" end="value" dense />
          </Loading>
        ) : listed.error ? (
          reasonOf(listed.error) === "not_found" ? (
            <div className="website-files-note">
              <Callout
                tone="warning"
                title={missingFolder}
                actions={<MakeWebsiteFolder serverId={site.serverId} path={root} owner={owner} />}
              />
            </div>
          ) : (
            <div className="website-files-note">
              <Callout tone="warning">{sentence(listed.error)}</Callout>
            </div>
          )
        ) : listed.data.entries.length === 0 ? (
          <EmptyState icon="folder" title={<Trans>The folder is empty</Trans>} action={upload("lg")} />
        ) : (
          <Table<FileEntry>
            className="website-files"
            columns={columns}
            rows={sorted(listed.data.entries)}
            rowKey="name"
            caption={t`What's in ${root}`}
          />
        )}
      </Panel>
      {uploading && folder ? (
        <UploadSheet serverId={site.serverId} folder={folder} onClose={() => setUploading(false)} />
      ) : null}
    </div>
  );
}
