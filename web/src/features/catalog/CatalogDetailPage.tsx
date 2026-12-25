// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import { CatalogService } from "@dockwell/api";
import { Button, Callout, Icon, Loading, SegmentedControl, Skeleton, SkeletonCard, SkeletonFacts } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link, useNavigate } from "@tanstack/react-router";
import type { ReactNode } from "react";

import { sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { useFleetView } from "../servers/useFleet";
import { Page } from "../shell/Page";
import { RefLink } from "../shell/RefLink";
import { Facts, useEntryFacts } from "./access";
import { fleetFit, isLimited } from "./architectures";
import { CatalogBack } from "./CatalogBack";
import { Markdown } from "./Markdown";
import { AppIcon, AppScreenshot, projectLink } from "./media";
import { useOwnerWords } from "./Owner";
import type { CatalogSearch } from "./search";
import { categoryLabel, installOf, useEntryWords, useInstalls, useOrigins, useSourceNames } from "./useCatalog";
import "./Catalog.css";

/** Browsing an app is read-only. Its installation form opens only from the Install action. */
export function CatalogDetailPage({
  id,
  search,
  children,
}: {
  id: string;
  search: CatalogSearch;
  children?: ReactNode;
}) {
  const { t, i18n } = useLingui();
  const navigate = useNavigate();
  const { servers, only } = useFleetView();
  // Where several catalogs have the app, the one it's read and installed from: the first, unless a person picked another.
  const got = useQuery(CatalogService.method.getCatalogEntry, { id, catalog: search.catalog ?? "" });
  const catalogs = got.data?.catalogs ?? [];
  const chosen = search.catalog ?? catalogs[0] ?? "";
  // Where the entry comes from decides which installs are its own, as another catalog's app of this ID is another app.
  const origins = useOrigins();
  const named = useSourceNames();
  const listed = search.catalog
    ? (origins.data?.sources.find((source) => source.name === search.catalog) ?? origins.origins.get(id))
    : origins.origins.get(id);
  // Dockwell's own catalog, which a source reads too (ADR 0077), is no other catalog's.
  const from = listed && !listed.own ? listed : undefined;
  const builtIn = id === "clickhouse" && !chosen && !listed;
  const ownerWords = useOwnerWords();
  const installs = (useInstalls().data?.installs ?? []).filter((install) =>
    installOf(install, id, origins.origins, origins.also),
  );
  const entry = got.data?.entry;
  // What the app's catalog says of it, in the reader's language where it writes it there (ADR 0083).
  const words = useEntryWords()(entry);
  // A need's fact takes you to where it's picked: the install sheet (#792).
  const facts = useEntryFacts(entry).map((f) =>
    f.key.startsWith("need-")
      ? {
          ...f,
          action: (
            <RouterButtonLink
              to="/catalog/$entryId/install"
              params={{ entryId: id }}
              search={search}
              variant="ghost"
              size="sm"
            >
              <Trans>Pick one</Trans>
            </RouterButtonLink>
          ),
        }
      : f,
  );
  const app = entry?.name ?? id;
  const runsOn = entry?.architectures ?? [];
  const limited = isLimited(runsOn);
  const fit = entry ? fleetFit(runsOn, servers) : undefined;
  const or = t`or`;
  const archList = runsOn.join(` ${or} `);
  const list = (names: readonly string[]) => new Intl.ListFormat(i18n.locale, { type: "conjunction" }).format(names);
  const onlyName = only?.name ?? "";
  const serverArchs = fit ? list(fit.unfitArchitectures) : "";
  const unfitNames = fit?.kind === "some" ? list(fit.unfit.map((s) => s.name)) : "";
  const notOnWords =
    fit?.kind === "some"
      ? fit.unfit.length <= 2
        ? t`Not on ${unfitNames}`
        : plural(fit.unfit.length, { one: "Not on # of your servers", other: "Not on # of your servers" })
      : undefined;
  const label = categoryLabel(entry?.category ?? "");
  const category = typeof label === "string" ? label : i18n._(label);
  const back = <CatalogBack search={search} />;
  // A phone's header has room for an arrow, as every other page's has, not for the word beside the app's name.
  const phoneBack = (
    <Link to="/catalog" search={search} className="mobile-header-button" aria-label={t`Back to catalog`}>
      <Icon name="arrow-left" size={20} />
    </Link>
  );
  const install = entry ? (
    <RouterButtonLink
      to="/catalog/$entryId/install"
      params={{ entryId: id }}
      search={search}
      variant="primary"
      icon="download"
    >
      {installs.length ? t`Install another` : t`Install ${app}`}
    </RouterButtonLink>
  ) : undefined;
  return (
    <Page
      title={app}
      pending={!entry && !got.error}
      breadcrumb={back}
      backLink={phoneBack}
      lead={entry ? words.summary : undefined}
      badge={entry ? <AppIcon name={app} path={entry.icon} large /> : undefined}
      actions={install}
      phoneAction={
        entry ? (
          <RouterButtonLink
            to="/catalog/$entryId/install"
            params={{ entryId: id }}
            search={search}
            variant="primary"
            size="sm"
            aria-label={t`Install ${app}`}
          >
            <Trans>Install</Trans>
          </RouterButtonLink>
        ) : undefined
      }
      className="catalog-detail"
    >
      {got.error ? (
        <Callout tone="critical" title={t`Couldn't read this app`}>
          <p>{sentence(got.error)}</p>
          <Button onClick={() => void got.refetch()} icon="refresh">
            <Trans>Try again</Trans>
          </Button>
        </Callout>
      ) : !entry ? (
        <Loading label={t`Reading this app`}>
          <SkeletonFacts count={5} className="catalog-facts" />
          <div className="catalog-detail-layout">
            <div className="catalog-detail-main">
              <section className="catalog-section" aria-hidden="true">
                <Skeleton text="heading" width={96} />
                <Skeleton shape="block" height={220} />
              </section>
              <section className="catalog-section" aria-hidden="true">
                <Skeleton text="heading" width={72} />
                <Skeleton width="96%" />
                <Skeleton width="88%" />
                <Skeleton width="64%" />
              </section>
            </div>
            <div className="catalog-detail-aside" aria-hidden="true">
              <SkeletonCard lines={3} />
            </div>
          </div>
        </Loading>
      ) : (
        <>
          <div className="catalog-detail-phone-intro">
            <AppIcon name={app} path={entry.icon} large />
            <p>{words.summary}</p>
          </div>
          {fit?.kind === "none" ? (
            <Callout tone="warning" title={only ? t`Can't run on ${onlyName}` : t`Can't run on your servers`}>
              {only
                ? t`Runs on ${archList} alone, and ${onlyName} is ${serverArchs}.`
                : t`Runs on ${archList} alone, and your servers are ${serverArchs}.`}
            </Callout>
          ) : null}
          <dl className="catalog-facts">
            <div>
              <dt>
                <Trans>Category</Trans>
              </dt>
              <dd>{category}</dd>
            </div>
            <div>
              <dt>
                <Trans>Version</Trans>
              </dt>
              <dd>
                <code>{entry.version}</code>
              </dd>
            </div>
            <div>
              <dt>
                <Trans>Runs on</Trans>
              </dt>
              <dd>
                {limited ? (
                  <Trans>
                    <code>{archList}</code> alone
                  </Trans>
                ) : (
                  <Trans>
                    <code>amd64</code> and <code>arm64</code>
                  </Trans>
                )}
                {notOnWords ? (
                  <>
                    {" "}
                    <span className="catalog-fact-note">{notOnWords}</span>
                  </>
                ) : null}
              </dd>
            </div>
            {entry.appLicense ? (
              <div>
                <dt>
                  <Trans>Licence</Trans>
                </dt>
                <dd>{entry.appLicense}</dd>
              </div>
            ) : null}
            {origins.data && catalogs.length > 1 ? (
              <div className="catalog-fact-choice">
                <dt>
                  <Trans>Catalog</Trans>
                </dt>
                <dd>
                  <SegmentedControl
                    label={t`Catalog to install from`}
                    value={chosen}
                    options={catalogs.map((name) => ({
                      value: name,
                      label: name ? <span title={t`From the catalog ${name}`}>{named(name)}</span> : named(name),
                    }))}
                    onChange={(name) =>
                      void navigate({
                        to: "/catalog/$entryId",
                        params: { entryId: id },
                        search: { ...search, catalog: name === catalogs[0] ? undefined : name },
                        replace: true,
                      })
                    }
                  />
                </dd>
              </div>
            ) : origins.data ? (
              <div>
                <dt>
                  <Trans>Catalog</Trans>
                </dt>
                <dd>
                  {from ? (
                    <span className="catalog-fact-from" title={t`From the catalog ${from.name}`}>
                      <Icon name="branch" size={14} />
                      {named(from.name)}
                    </span>
                  ) : builtIn ? (
                    <Trans>Built into Dockwell</Trans>
                  ) : (
                    <Trans>Dockwell's own</Trans>
                  )}
                </dd>
              </div>
            ) : null}
            {installs.length > 0 ? (
              <div>
                <dt>
                  <Trans>On your servers</Trans>
                </dt>
                <dd>{plural(installs.length, { one: "# installation", other: "# installations" })}</dd>
              </div>
            ) : null}
          </dl>
          <div className="catalog-detail-layout">
            <div className="catalog-detail-main">
              {entry.screenshots.length > 0 ? (
                <section className="catalog-section" aria-labelledby="catalog-screenshots-heading">
                  <div className="catalog-section-head">
                    <h2 id="catalog-screenshots-heading">
                      <Trans>Screenshots</Trans>
                    </h2>
                    <span>
                      <Trans>Screens may vary by version</Trans>
                    </span>
                  </div>
                  <div className="catalog-screenshots">
                    {entry.screenshots.map((shot) => (
                      <figure key={shot.path}>
                        <AppScreenshot path={shot.path} caption={shot.caption} />
                        <figcaption>
                          {shot.caption}
                          {projectLink(shot.source) ? (
                            <a
                              href={projectLink(shot.source)}
                              target="_blank"
                              rel="noreferrer"
                              aria-label={t`Source for: ${shot.caption}`}
                            >
                              <Trans>Source</Trans>
                            </a>
                          ) : null}
                        </figcaption>
                      </figure>
                    ))}
                  </div>
                </section>
              ) : null}
              <section className="catalog-section" aria-labelledby="catalog-about-heading">
                <div className="catalog-section-head">
                  <h2 id="catalog-about-heading">
                    <Trans>About {app}</Trans>
                  </h2>
                  {/* Another catalog's words are its own, as its summary is (ADR 0078). */}
                  {from && (words.readme || words.description) ? (
                    <span className="catalog-words-from" title={t`From the catalog ${from.name}`}>
                      <Trans>In {named(from.name)}'s words</Trans>
                    </span>
                  ) : null}
                </div>
                {words.readme ? (
                  <Markdown text={words.readme} className="catalog-readme" />
                ) : (
                  <div className="catalog-description">
                    {(words.description || words.summary)
                      .split(/\n\s*\n/u)
                      .filter(Boolean)
                      .map((paragraph) => (
                        <p key={paragraph}>{paragraph}</p>
                      ))}
                  </div>
                )}
                {entry.features.length > 0 ? (
                  <ul className="catalog-features">
                    {entry.features.map((feature) => (
                      <li key={feature}>
                        <Icon name="check" size={16} />
                        <span>{feature}</span>
                      </li>
                    ))}
                  </ul>
                ) : null}
              </section>
              {facts.length > 0 ? (
                <section className="catalog-section" aria-labelledby="catalog-start-heading">
                  <h2 id="catalog-start-heading">
                    <Trans>Good to know</Trans>
                  </h2>
                  <Facts facts={facts} />
                </section>
              ) : null}
            </div>
            <aside className="catalog-detail-aside" aria-label={t`App information`}>
              {origins.error ? (
                <Callout tone="critical" title={t`Couldn't read the sources`}>
                  <p>{sentence(origins.error)}</p>
                  <Button onClick={() => void origins.refetch()} icon="refresh">
                    <Trans>Try again</Trans>
                  </Button>
                </Callout>
              ) : from ? (
                <section className="dw-panel catalog-info catalog-origin" aria-labelledby="catalog-origin-heading">
                  <h2 id="catalog-origin-heading">
                    <Trans>Where it comes from</Trans>
                  </h2>
                  <p className="catalog-origin-state">
                    <Icon name="alert" size={14} />
                    <Trans>Not tested by Dockwell</Trans>
                  </p>
                  <dl className="catalog-origin-facts">
                    <div>
                      <dt>
                        <Trans>Catalog</Trans>
                      </dt>
                      <dd>
                        <Link to="/catalog/sources" className="catalog-link" title={t`From the catalog ${from.name}`}>
                          {named(from.name)}
                        </Link>
                      </dd>
                    </div>
                    <div>
                      <dt>
                        <Trans>Repository</Trans>
                      </dt>
                      <dd>
                        <code>{from.source?.repository}</code>
                      </dd>
                    </div>
                    <div>
                      <dt>
                        <Trans>Commit</Trans>
                      </dt>
                      <dd>
                        <code title={from.source?.commit}>{(from.source?.commit ?? "").slice(0, 12)}</code>
                      </dd>
                    </div>
                  </dl>
                </section>
              ) : null}
              {[entry.homepage, entry.documentation, entry.appSource].some(projectLink) ? (
                <section className="dw-panel catalog-info" aria-labelledby="catalog-links-heading">
                  <h2 id="catalog-links-heading">
                    <Trans>Explore the app</Trans>
                  </h2>
                  <ProjectLink address={entry.homepage}>
                    <Trans>Website</Trans>
                  </ProjectLink>
                  <ProjectLink address={entry.documentation}>
                    <Trans>Documentation</Trans>
                  </ProjectLink>
                  <ProjectLink address={entry.appSource}>
                    <Trans>Source code</Trans>
                  </ProjectLink>
                </section>
              ) : null}
              {got.data && got.data.parts.length > 0 ? (
                <section className="dw-panel catalog-info" aria-labelledby="catalog-includes-heading">
                  <h2 id="catalog-includes-heading">
                    <Trans>Included in this install</Trans>
                  </h2>
                  <ul className="catalog-includes">
                    {got.data.parts.map((part) => (
                      <li key={part.service}>
                        <Icon name={part.database ? "database" : "service"} size={16} />
                        <div>
                          <strong>{part.service}</strong>
                          <code>{part.image}</code>
                          {part.volumes.length > 0 ? (
                            <span>
                              <Trans>Persistent storage</Trans>
                            </span>
                          ) : null}
                          {entry.companions.some((c) => c.service === part.service) ? (
                            <span>
                              {entry.companions.find((c) => c.service === part.service)?.on ? (
                                <Trans context="companion">Optional, on unless you turn it off</Trans>
                              ) : (
                                <Trans context="companion">Optional, a switch when you install</Trans>
                              )}
                            </span>
                          ) : null}
                        </div>
                      </li>
                    ))}
                  </ul>
                  <p className="catalog-info-note">
                    <Icon name="commit" size={14} />
                    <Trans>You review the plan before anything runs.</Trans>
                  </p>
                </section>
              ) : null}
              {entry.hostAccess ? (
                <Callout tone="warning" title={t`Server access`}>
                  {entry.hostAccess}
                </Callout>
              ) : null}
              {installs.length > 0 ? (
                <section className="dw-panel catalog-info" aria-labelledby="catalog-installed-heading">
                  <h2 id="catalog-installed-heading">
                    <Trans>Your installations</Trans>
                  </h2>
                  {installs.map((installed) => (
                    <div className="catalog-installation" key={installed.projectId || installed.project}>
                      <span className="catalog-installation-name">
                        <strong>
                          {installed.projectId ? (
                            <RefLink kind="project" id={installed.projectId} look="plain">
                              {installed.project}
                            </RefLink>
                          ) : (
                            installed.project
                          )}
                        </strong>
                        <code>{installed.pin?.version}</code>
                        {ownerWords(installed) ? (
                          <span className="catalog-installed is-held">{ownerWords(installed)}</span>
                        ) : null}
                      </span>
                      {installed.webServiceId ? (
                        <RouterButtonLink
                          to="/apps/$serviceId"
                          params={{ serviceId: installed.webServiceId }}
                          size="sm"
                          aria-label={t`Open app: ${installed.project}`}
                        >
                          <Trans>Open app</Trans>
                        </RouterButtonLink>
                      ) : (
                        <RouterButtonLink to="/apps" size="sm">
                          <Trans>Show apps</Trans>
                        </RouterButtonLink>
                      )}
                    </div>
                  ))}
                </section>
              ) : null}
            </aside>
          </div>
        </>
      )}
      {children}
    </Page>
  );
}

function ProjectLink({ address, children }: { address: string; children: ReactNode }) {
  const href = projectLink(address);
  return href ? (
    <a href={href} target="_blank" rel="noreferrer" className="catalog-project-link">
      {children}
      <Icon name="external" size={14} />
    </a>
  ) : null;
}
