// SPDX-License-Identifier: AGPL-3.0-only

import type { GitSource, ServiceInfo } from "@dockwell/api";
import { cx } from "@dockwell/ui";
import { Trans } from "@lingui/react/macro";
import { Fragment } from "react";

import { shownRef } from "../../lib/built";
import { useRuntimes } from "../websites/website";
import { builtCommit, imageOf, nameOf } from "./app";
import { shortCommit, shownRepository } from "./Build";
import { runtimeOf, runtimeWords } from "./runtime";
import "./ImageName.css";

/** Parts of a built app's source, read from its build spec rather than its internal image tag. */
export interface BuiltSourceParts {
  name: string;
  branch: string;
  commit: string;
  /** Compact list line: "<name>@<branch> · <short commit>". */
  list: string;
}

/** The short repository name from a Git URL (for example "web" from "https://github.com/acme/web.git"). */
export function builtRepoName(url: string): string {
  const parts = shownRepository(url).split("/").filter(Boolean);
  return parts.at(-1) ?? "";
}

/**
 * Formats a built app's source data (repository name, branch and 7-char commit)
 * directly from GitSource, without parsing dockwell.invalid/... tags.
 */
export function builtSourceParts(
  source: Pick<GitSource, "url" | "ref" | "commit"> | undefined,
  fallbackName = "",
): BuiltSourceParts | undefined {
  if (!source) return undefined;
  const name = builtRepoName(source.url) || fallbackName;
  const rawRef = shownRef(source.ref);
  const commit = source.commit ? shortCommit(source.commit) : "";
  const branch = rawRef && rawRef !== source.commit ? rawRef : "";
  if (!name && !branch && !commit) return undefined;
  const head = name && branch ? `${name}@${branch}` : name || branch;
  const list = [head, commit].filter(Boolean).join(" · ");
  return { name, branch, commit, list };
}

/** The build source parts of a service that builds from Git, or undefined for other apps. */
export function builtSourceOf(service: ServiceInfo): BuiltSourceParts | undefined {
  const build = service.spec?.build;
  if (build?.source.case !== "git") return undefined;
  return builtSourceParts(build.source.value, nameOf(service));
}

/**
 * The Image row text for a built app: "Built from <repo> · <branch> · <short commit>",
 * with machine values in mono and prose in sans.
 */
export function BuiltImageLabel({ parts }: { parts: BuiltSourceParts }) {
  const { name, branch, commit } = parts;
  if (name && branch && commit) {
    return (
      <Trans>
        Built from <code>{name}</code> · <code>{branch}</code> · <code>{commit}</code>
      </Trans>
    );
  }
  if (name && branch) {
    return (
      <Trans>
        Built from <code>{name}</code> · <code>{branch}</code>
      </Trans>
    );
  }
  if (name && commit) {
    return (
      <Trans>
        Built from <code>{name}</code> · <code>{commit}</code>
      </Trans>
    );
  }
  if (branch && commit) {
    return (
      <Trans>
        Built from <code>{branch}</code> · <code>{commit}</code>
      </Trans>
    );
  }
  return (
    <Trans>
      Built from <code>{name || branch || commit}</code>
    </Trans>
  );
}

/**
 * An image's name that keeps its end when it doesn't fit, as the last part and
 * the tag are what tell two apart: ten rows of the same registry otherwise read
 * as ten copies of it. The start clips first, and hovering says it whole.
 */
export function ImageName({ image, className }: { image: string; className?: string | undefined }) {
  const built = builtCommit(image);
  if (built) {
    // An image Dockwell built says which commit it is; its name says nothing more.
    return (
      <code className={cx("image-name", className)} title={image}>
        <span className="image-name-end">{built}</span>
      </code>
    );
  }
  const at = image.lastIndexOf("/") + 1;
  return (
    <code className={cx("image-name", className)} title={image}>
      {at > 0 ? <span className="image-name-path">{image.slice(0, at)}</span> : null}
      <span className="image-name-end">{image.slice(at)}</span>
    </code>
  );
}

/**
 * An image's name in full, for where it has room to wrap: after a slash, where
 * it can, rather than in the middle of a word. Copying it takes it as it is.
 */
export function WholeImage({ image }: { image: string }) {
  const parts = image.split("/");
  return (
    <code>
      {parts.map((part, i) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: the parts of one name, which never move
        <Fragment key={i}>
          {part}
          {i < parts.length - 1 ? (
            <>
              /<wbr />
            </>
          ) : null}
        </Fragment>
      ))}
    </code>
  );
}

/**
 * What an app runs, as a list has room for: its image, its Git build source
 * ("web@main · ecff3d2"), or for an app from a folder what it runs on and the
 * folder, such as "Node.js 24 · /srv/shop" (ADR 0058).
 */
export function WhatRuns({ service, className }: { service: ServiceInfo; className?: string | undefined }) {
  const runtimes = useRuntimes().data;
  const runtime = runtimeOf(service);
  if (runtime) {
    const words = `${runtimeWords(runtime, runtimes)} · `;
    return (
      <code className={cx("image-name", className)} title={words + runtime.folder}>
        <span className="image-name-path">{words}</span>
        <span className="image-name-end">{runtime.folder}</span>
      </code>
    );
  }
  const built = builtSourceOf(service);
  if (built) {
    const head = built.name && built.branch ? `${built.name}@${built.branch}` : built.name || built.branch;
    return (
      <code className={cx("image-name", className)} title={imageOf(service) || built.list}>
        {head && built.commit ? (
          <>
            <span className="image-name-path">{head} · </span>
            <span className="image-name-end">{built.commit}</span>
          </>
        ) : (
          <span className="image-name-end">{built.list}</span>
        )}
      </code>
    );
  }
  return <ImageName image={imageOf(service)} className={className} />;
}
