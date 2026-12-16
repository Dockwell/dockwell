// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { GitHubIdentitySchema } from "@dockwell/api";
import { cleanup, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { renderAt } from "../../test/render";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("Profile · GitHub account linking (ADR 0139 slice 3)", () => {
  it("shows Link GitHub account when available and starts OAuth flow", async () => {
    const user = userEvent.setup();
    const linkCalls: { code: string; state: string }[] = [];
    const assign = vi.fn();
    vi.stubGlobal("location", { ...window.location, assign });

    const { container } = renderAt("/profile", {
      previews: {
        getGitHubAccount: () => ({
          linkingAvailable: true,
        }),
        linkGitHubAccount: (req) => {
          linkCalls.push({ code: req.code, state: req.state });
          return { authorizeUrl: "https://github.com/login/oauth/authorize?client_id=Iv1&state=s1" };
        },
      },
    });

    const btn = await screen.findByRole("button", { name: "Link GitHub account" });
    expect(btn).toBeVisible();
    await expectAccessible(container);

    await user.click(btn);
    expect(linkCalls).toEqual([{ code: "", state: "" }]);
    expect(assign).toHaveBeenCalledWith("https://github.com/login/oauth/authorize?client_id=Iv1&state=s1");
  });

  it("shows linked GitHub handle and unlinks on click", async () => {
    const user = userEvent.setup();
    let linked = true;
    const unlinkCalls: string[] = [];

    renderAt("/profile", {
      previews: {
        getGitHubAccount: () => ({
          linkingAvailable: true,
          identity: linked
            ? create(GitHubIdentitySchema, {
                userId: "usr_1",
                githubUserId: 7777n,
                githubLogin: "octocat",
                linkedAt: timestampFromDate(new Date("2026-12-15T10:00:00Z")),
              })
            : undefined,
        }),
        unlinkGitHubAccount: (req) => {
          unlinkCalls.push(req.userId);
          linked = false;
          return {};
        },
      },
    });

    expect(await screen.findByText("@octocat")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Unlink" }));
    expect(unlinkCalls).toEqual([""]);
    expect(await screen.findByRole("button", { name: "Link GitHub account" })).toBeVisible();
  });
});
