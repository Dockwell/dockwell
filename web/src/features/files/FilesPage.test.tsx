// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { create, fromBinary, type MessageInitShape, toBinary } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { EditorView } from "@codemirror/view";
import { Code, ConnectError, type HandlerContext } from "@connectrpc/connect";
import {
  FileEntrySchema,
  FileType,
  ListFilesResponseSchema,
  ReadFileResponseSchema,
  Role,
  SaveFileResponseSchema,
  StepUpAction,
  UserSchema,
} from "@dockwell/api";
import { PHONE_QUERY } from "@dockwell/ui";
import { focusManager } from "@tanstack/react-query";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { authError, authState, requestOptions, stubPasskeys } from "../../test/auth";
import { type Api, onPhone, renderAt, untilAborted } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { dropDrafts } from "./drafts";

const hz1 = aServer({ id: "srv_1", name: "hz-1" });

type EntryInit = MessageInitShape<typeof FileEntrySchema>;

function entry(name: string, more: EntryInit = {}) {
  return create(FileEntrySchema, {
    name,
    type: FileType.FILE,
    sizeBytes: 271n,
    mode: "-rw-r--r--",
    owner: "www-data",
    group: "www-data",
    modifyTime: timestampFromDate(new Date(2026, 9, 13)),
    ...more,
  });
}

const folderEntry = (name: string, more: EntryInit = {}) =>
  entry(name, { type: FileType.DIRECTORY, mode: "drwxr-xr-x", ...more });

const site = create(ListFilesResponseSchema, {
  path: "/var/www",
  directory: folderEntry("www"),
  entries: [
    entry(".user.ini"),
    entry("index.php", { sizeBytes: 405n }),
    folderEntry("wp-admin"),
    entry("current", { type: FileType.SYMLINK, linkType: FileType.DIRECTORY, linkTarget: "releases/42" }),
    folderEntry("cache", { refused: true }),
  ],
});

const text = (content: string, more = {}) =>
  create(ReadFileResponseSchema, {
    path: "/var/www/.user.ini",
    file: entry(".user.ini"),
    content,
    version: "v1",
    ...more,
  });

const saved = (version = "v2") =>
  create(SaveFileResponseSchema, {
    path: "/var/www/.user.ini",
    file: entry(".user.ini", { sizeBytes: 300n }),
    version,
  });

const refused = (reason: string, message: string, code = Code.PermissionDenied) =>
  new ConnectError(message, code, new Headers({ "Dockwell-Error": reason }));

async function renderFiles(path: string, files: NonNullable<Api["files"]>, auth?: Api["auth"]) {
  // As the control plane does, for each page that opens it, however many come.
  async function* watchServers(_req: unknown, ctx: HandlerContext) {
    yield changed(hz1);
    yield snapshotComplete;
    await untilAborted(ctx.signal);
  }
  const rendered = renderAt(path, { servers: { watchServers }, files, auth });
  await screen.findByRole("heading", { level: 1 });
  return rendered;
}

const rowNames = () =>
  screen
    .getAllByRole("row")
    .slice(1)
    .map((row) => row.querySelector(".files-entry-name")?.textContent);

function editorValue(el: HTMLElement): string {
  const view = EditorView.findFromDOM(el);
  if (!view) throw new Error("expected a CodeMirror editor");
  return view.state.doc.toString();
}

function setEditorValue(el: HTMLElement, next: string) {
  const view = EditorView.findFromDOM(el);
  if (!view) throw new Error("expected a CodeMirror editor");
  if (view.state.readOnly) return;
  act(() => {
    view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: next } });
  });
}

function appendEditor(el: HTMLElement, more: string) {
  const view = EditorView.findFromDOM(el);
  if (!view) throw new Error("expected a CodeMirror editor");
  if (view.state.readOnly) return;
  act(() => {
    const end = view.state.doc.length;
    view.dispatch({ changes: { from: end, to: end, insert: more } });
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
  focusManager.setFocused(undefined);
  dropDrafts();
});

describe("FilesPage", () => {
  it("is a tab of the server's page", async () => {
    const listFiles = vi.fn(() => site);
    await renderFiles("/servers/srv_1", { listFiles });
    await userEvent.click(await screen.findByRole("link", { name: "Files" }));
    await waitFor(() => expect(listFiles).toHaveBeenCalled());
    expect(listFiles.mock.lastCall).toEqual([
      expect.objectContaining({ serverId: "srv_1", path: "/" }),
      expect.anything(),
    ]);
    expect(await screen.findByRole("link", { name: "Files" })).toHaveAttribute("aria-current", "page");
  });

  it("groups its places as Server-Files does: the common ones, then the server's folders, with yours marked", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/www/site", { listFiles: () => site });
    const places = await screen.findByRole("navigation", { name: "Places" });
    const common = within(places).getByRole("group", { name: "Common places" });
    expect(
      within(common)
        .getAllByRole("link")
        .map((l) => l.textContent),
    ).toEqual(["Websites", "Logs", "Docker volumes"]);
    const server = within(places).getByRole("group", { name: "Server" });
    // The server's own folders are a tree, from its root.
    expect(within(server).getAllByRole("link")[0]).toHaveTextContent(/^\/$/);
    // A folder inside a place is in that place, not in the root that holds them all.
    expect(within(common).getByRole("link", { name: "Websites" })).toHaveAttribute("aria-current", "location");
    expect(within(server).getAllByRole("link")[0]).not.toHaveAttribute("aria-current");
    expect(places.querySelector(".files-places-rule")).toHaveAttribute("aria-hidden", "true");
  });

  it("shows the server's folders as a tree, open down to where you are, and opens another in place", async () => {
    const at = (path: string, ...names: EntryInit[]) =>
      create(ListFilesResponseSchema, {
        path,
        directory: folderEntry(path),
        entries: names.map((more) => folderEntry(String(more.name), more)),
      });
    const folders: Record<string, ReturnType<typeof at>> = {
      "/": at("/", { name: "etc" }, { name: "var" }),
      "/var": at("/var", { name: "lib", refused: true }, { name: "www" }),
      "/var/www": create(ListFilesResponseSchema, {
        path: "/var/www",
        directory: folderEntry("www"),
        entries: [entry("index.php"), folderEntry("blog")],
      }),
      "/etc": at("/etc", { name: "nginx" }),
    };
    const listFiles = vi.fn((req: { path: string; lookup: boolean }) => folders[req.path] ?? at(req.path));
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles });
    const server = within(await screen.findByRole("navigation", { name: "Places" })).getByRole("group", {
      name: "Server",
    });
    // Folders only, each level under the one that holds it; what's beside the way stays shut.
    await within(server).findByRole("link", { name: "blog" });
    expect(
      within(server)
        .getAllByRole("link")
        .map((l) => l.textContent),
    ).toEqual(["/", "etc", "var", "lib", "www", "blog"]);
    expect(within(server).getByRole("link", { name: "www" })).toHaveAttribute("aria-current", "page");
    expect(within(server).getByRole("link", { name: "www" })).toHaveAttribute(
      "href",
      "/servers/srv_1/files?path=%2Fvar%2Fwww",
    );
    // The folder you're in is the page's own listing. The ones above are lookups, which go on no Activity.
    const asked = () => listFiles.mock.calls.map(([req]) => `${req.path}${req.lookup ? " lookup" : ""}`).sort();
    expect(asked()).toEqual(["/ lookup", "/var lookup", "/var/www"]);
    // What Dockwell doesn't open has nothing to show.
    expect(within(server).queryByRole("button", { name: "Show the folders in lib" })).toBeNull();

    await userEvent.click(within(server).getByRole("button", { name: "Show the folders in etc" }));
    expect(await within(server).findByRole("link", { name: "nginx" })).toBeVisible();
    expect(within(server).getByRole("button", { name: "Hide the folders in etc" })).toHaveAttribute(
      "aria-expanded",
      "true",
    );
    // And the way to where you are closes too, without leaving the folder.
    await userEvent.click(within(server).getByRole("button", { name: "Hide the folders in var" }));
    expect(within(server).queryByRole("link", { name: "www" })).toBeNull();
    expect(screen.getByRole("table", { name: "Files in /var/www" })).toBeVisible();
  });

  it("keeps the way to where you are in the tree, past what one folder shows of its own", async () => {
    const many = Array.from({ length: 70 }, (_, i) => folderEntry(`pkg-${String(i).padStart(2, "0")}`));
    const listFiles = (req: { path: string }) =>
      create(ListFilesResponseSchema, {
        path: req.path,
        directory: folderEntry(req.path),
        entries: req.path === "/" ? many : [],
      });
    await renderFiles("/servers/srv_1/files?path=/pkg-68", { listFiles });
    const server = within(await screen.findByRole("navigation", { name: "Places" })).getByRole("group", {
      name: "Server",
    });
    expect(await within(server).findByRole("link", { name: "pkg-68" })).toHaveAttribute("aria-current", "page");
    expect(within(server).queryByRole("link", { name: "pkg-69" })).toBeNull();
    const moreLink = within(server).getByRole("link", { name: "9 more folders" });
    expect(moreLink).toBeVisible();
    expect(moreLink).toHaveAttribute("href", "/servers/srv_1/files?path=%2F");
  });

  it("marks the place you're on as yours, and only it", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/log", { listFiles: () => site });
    const places = await screen.findByRole("navigation", { name: "Places" });
    // On the place itself the link is the page you're on, as the router says.
    expect(within(places).getByRole("link", { name: "Logs" })).toHaveAttribute("aria-current", "page");
    expect(within(places).getByRole("link", { name: "Logs" })).toHaveClass("is-current");
    expect(places.querySelectorAll("[aria-current]")).toHaveLength(1);
  });

  it("lists a folder, folders first, and says where you are", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles: () => site });
    const table = await screen.findByRole("table", { name: "Files in /var/www" });
    await within(table).findByText("wp-admin");
    expect(rowNames()).toEqual(["cache", "current", "wp-admin", ".user.ini", "index.php"]);
    const path = screen.getByRole("navigation", { name: "Path" });
    expect(within(path).getByRole("link", { name: "var" })).toBeVisible();
    expect(within(path).getByText("www")).toHaveAttribute("aria-current", "page");
    expect(screen.getByText("5 items", { exact: false })).toHaveTextContent("5 items · owned by www-data");
    expect(screen.getByText("→ releases/42")).toBeVisible();
    expect(screen.getByText("405 B")).toBeVisible();
    expect(screen.getAllByText("Dockwell doesn't open this")).toHaveLength(1);
    await expectAccessible(document.body);
  });

  it("opens a folder, and follows a link to one", async () => {
    const listFiles = vi.fn(() => site);
    const { router } = await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles });
    const list = () => screen.findByRole("table");
    await userEvent.dblClick(await within(await list()).findByText("wp-admin"));
    await waitFor(() => expect(router.state.location.search).toEqual({ path: "/var/www/wp-admin" }));
    await userEvent.dblClick(await within(await list()).findByText("current"));
    await waitFor(() => expect(router.state.location.search).toEqual({ path: "/var/www/current" }));
  });

  it("reads a file once, as a read goes on record, with its lines numbered", async () => {
    const readFile = vi.fn(() => text("; PHP settings\nmemory_limit = 256M\n"));
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles: () => site, readFile });
    await userEvent.dblClick(await screen.findByText(".user.ini"));
    const code = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(editorValue(code)).toBe("; PHP settings\nmemory_limit = 256M\n");
    const nums = [...document.querySelectorAll<HTMLElement>(".cm-lineNumbers .cm-gutterElement")]
      .filter((el) => el.style.visibility !== "hidden")
      .map((el) => el.textContent?.trim())
      .filter(Boolean);
    expect(nums).toEqual(["1", "2", "3"]);
    expect(screen.getByText("2 lines")).toBeVisible();
    expect(screen.getByText("LF")).toBeVisible();
    expect(readFile).toHaveBeenCalledTimes(1);
    expect(readFile.mock.lastCall).toEqual([
      expect.objectContaining({ serverId: "srv_1", path: "/var/www/.user.ini" }),
      expect.anything(),
    ]);
    window.dispatchEvent(new Event("focus"));
    expect(readFile).toHaveBeenCalledTimes(1);
    await expectAccessible(document.body);
  });

  it("shows a file's text as text, whatever it says", async () => {
    const markup = "<script>window.ran = true</script><img src=x onerror=alert(1)>";
    await renderFiles("/servers/srv_1/files?path=/var/www&file=/var/www/index.html", {
      listFiles: () => site,
      readFile: () => text(markup),
    });
    const code = await screen.findByRole("textbox", { name: "Contents of index.html" });
    expect(editorValue(code)).toBe(markup);
    expect(document.querySelector(".files-viewer script, .files-viewer img")).toBeNull();
  });

  it("closes a file", async () => {
    const { router } = await renderFiles("/servers/srv_1/files?path=/var/www&file=/var/www/.user.ini", {
      listFiles: () => site,
      readFile: () => text("x"),
    });
    await userEvent.click(await screen.findByRole("button", { name: "Close .user.ini" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ path: "/var/www" }));
    expect(screen.queryByRole("textbox", { name: "Contents of .user.ini" })).toBeNull();
  });

  it("says when a file isn't text, and sends nothing to show", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/www&file=/var/www/logo.png", {
      listFiles: () => site,
      readFile: () => text("", { binary: true, file: entry("logo.png", { sizeBytes: 2048n }) }),
    });
    expect(await screen.findByText("This isn't a text file")).toBeVisible();
    expect(screen.getByText("It's 2 KB", { exact: false })).toBeVisible();
    expect(screen.queryByRole("textbox", { name: "Contents of logo.png" })).toBeNull();
  });

  it("says when a file is larger than it shows", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/log&file=/var/log/huge.log", {
      listFiles: () => site,
      readFile: () => text("line\n", { truncated: true, file: entry("huge.log", { sizeBytes: 2n * 1024n ** 3n }) }),
    });
    expect(await screen.findByText("Showing the first 1 MB")).toBeVisible();
    expect(screen.getByText("This file is 2 GB", { exact: false })).toBeVisible();
    const code = await screen.findByRole("textbox", { name: "Contents of huge.log" });
    expect(code).toHaveAttribute("aria-readonly", "true");
    expect(screen.getByText("it can't be edited here", { exact: false })).toBeVisible();
    expect(screen.getByRole("link", { name: "Download huge.log" })).toBeVisible();
  });

  it("says why a file is refused, in the agent's words", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/www&file=/var/www/key", {
      listFiles: () => site,
      readFile: () => {
        throw refused("file_refused", "/var/lib/dockwell is Dockwell's own data, so Dockwell doesn't open it");
      },
    });
    expect(await screen.findByText("Dockwell doesn't open this file")).toBeVisible();
    expect(screen.getByText("/var/lib/dockwell is Dockwell's own data", { exact: false })).toBeVisible();
    // A download would be refused the same way, and a browser would say only "Failed".
    expect(screen.queryByRole("link", { name: "Download key" })).toBeNull();
    // The folder stays, to go on from.
    expect(within(screen.getByRole("table")).getByText("wp-admin")).toBeVisible();
  });

  it("says why a folder can't be read, and offers a way up", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/nope", {
      listFiles: () => {
        throw refused("not_found", "there's nothing at /var/nope on this server", Code.NotFound);
      },
    });
    expect(await screen.findByText("Nothing at this path")).toBeVisible();
    expect(screen.getByText("There's nothing at /var/nope on this server", { exact: false })).toBeVisible();
    expect(screen.getByRole("link", { name: "Go up to /var" })).toHaveAttribute(
      "href",
      "/servers/srv_1/files?path=%2Fvar",
    );
  });

  it("says when the server's agent is away", async () => {
    await renderFiles("/servers/srv_1/files?path=/etc", {
      listFiles: () => {
        throw refused(
          "server_offline",
          "hz-1's agent isn't connected, so Dockwell can't reach its files",
          Code.Unavailable,
        );
      },
    });
    expect(await screen.findByText("Can't reach this server")).toBeVisible();
    expect(screen.getByText("hz-1's agent isn't connected", { exact: false })).toBeVisible();
  });

  it("says when a path isn't answering, and doesn't try it again by itself", async () => {
    const listFiles = vi.fn(() => {
      throw refused(
        "path_not_answering",
        "/mnt/nas isn't answering, so Dockwell stopped waiting for it",
        Code.DeadlineExceeded,
      );
    });
    await renderFiles("/servers/srv_1/files?path=/mnt/nas", { listFiles });
    expect(await screen.findByText("This path isn't answering")).toBeVisible();
    expect(screen.getByText("/mnt/nas isn't answering", { exact: false })).toBeVisible();
    // Once for the path itself: the tree asks for the folders above it, never for it again.
    const asked = (listFiles.mock.calls as unknown as [{ path: string }][]).map(([req]) => req.path);
    expect(asked.filter((path) => path === "/mnt/nas")).toHaveLength(1);
  });

  it("says when a file isn't answering", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/www&file=/var/www/key", {
      listFiles: () => site,
      readFile: () => {
        throw refused("path_not_answering", "/var/www/key isn't answering", Code.DeadlineExceeded);
      },
    });
    expect(await screen.findByText("This path isn't answering")).toBeVisible();
  });

  it("searches what the folder holds, and says when nothing matches", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles: () => site });
    const search = await screen.findByRole("textbox", { name: "Search in www" });
    await within(await screen.findByRole("table")).findByText("wp-admin");
    await userEvent.type(search, "INDEX");
    expect(rowNames()).toEqual(["index.php"]);
    await userEvent.clear(search);
    await userEvent.type(search, "nothing");
    expect(screen.getByText("Nothing here matches your search.")).toBeVisible();
  });

  it("says an older agent lists only part of a large folder, and how to see the rest", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/www", {
      listFiles: () => create(ListFilesResponseSchema, { ...site, truncated: true }),
    });
    expect(await screen.findByText("This folder holds more than a listing shows")).toBeVisible();
    expect(screen.getByText(/Update the agent on hz-1 to search and page through them all/)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
  });

  it("keeps a large folder's pages when the window takes focus, and doesn't read it again", async () => {
    const listFiles = vi.fn((req: { page: string }) =>
      req.page === "after-index"
        ? create(ListFilesResponseSchema, { ...site, entries: [entry("zz-last.txt")] })
        : create(ListFilesResponseSchema, { ...site, truncated: true, nextPage: "after-index" }),
    );
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles });
    await screen.findByText(/^More than 5 items/);
    await userEvent.click(screen.getByRole("button", { name: "Show more" }));
    await waitFor(() => expect(rowNames()).toContain("zz-last.txt"));
    const asked = listFiles.mock.calls.length;
    act(() => {
      focusManager.setFocused(false);
      focusManager.setFocused(true);
    });
    await new Promise((r) => setTimeout(r, 50));
    expect(listFiles.mock.calls.length).toBe(asked);
    expect(rowNames()).toContain("zz-last.txt");
  });

  it("puts a later page below what's shown, by name, folders and all", async () => {
    const listFiles = vi.fn((req: { page: string }) =>
      req.page === "after-b"
        ? create(ListFilesResponseSchema, { ...site, entries: [folderEntry("c-dir"), entry("d.txt")] })
        : create(ListFilesResponseSchema, {
            ...site,
            entries: [entry("a.txt"), entry("b.txt")],
            truncated: true,
            nextPage: "after-b",
          }),
    );
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles });
    await screen.findByText(/^More than 2 items/);
    await userEvent.click(screen.getByRole("button", { name: "Show more" }));
    await waitFor(() => expect(rowNames()).toEqual(["a.txt", "b.txt", "c-dir", "d.txt"]));
  });

  it("stops asking for a page once the person has left", async () => {
    let signal: AbortSignal | undefined;
    const listFiles = vi.fn((req: { page: string }, ctx: HandlerContext) => {
      if (req.page !== "after-index")
        return create(ListFilesResponseSchema, { ...site, truncated: true, nextPage: "after-index" });
      signal = ctx.signal;
      return untilAborted(ctx.signal).then(() => create(ListFilesResponseSchema, { ...site }));
    });
    const { unmount } = await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles });
    await screen.findByText(/^More than 5 items/);
    await userEvent.click(screen.getByRole("button", { name: "Show more" }));
    await waitFor(() => expect(signal).toBeDefined());
    unmount();
    await waitFor(() => expect(signal?.aborted).toBe(true));
  });

  it("brings a large folder's next page, in name order, with Show more", async () => {
    const listFiles = vi.fn((req: { page: string }) =>
      req.page === "after-index"
        ? create(ListFilesResponseSchema, { ...site, entries: [entry("zz-last.txt")] })
        : create(ListFilesResponseSchema, { ...site, truncated: true, nextPage: "after-index" }),
    );
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles });
    expect(await screen.findByText(/^More than 5 items/)).toBeVisible();
    expect(screen.queryByText("This folder holds more than a listing shows")).toBeNull();
    expect(screen.getByText("5 shown, by name")).toBeVisible();
    await userEvent.click(screen.getByRole("button", { name: "Show more" }));
    await waitFor(() => expect(rowNames()).toContain("zz-last.txt"));
    expect(listFiles.mock.lastCall?.[0]).toMatchObject({ path: "/var/www", page: "after-index", match: "" });
    expect(screen.queryByRole("button", { name: "Show more" })).toBeNull();
  });

  it("searches a large folder through every name, on its server", async () => {
    const listFiles = vi.fn((req: { match: string }) =>
      req.match === "err"
        ? create(ListFilesResponseSchema, { ...site, entries: [entry("error.log"), entry("stderr.txt")] })
        : create(ListFilesResponseSchema, { ...site, truncated: true, nextPage: "after-index" }),
    );
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles });
    await screen.findByText(/^More than 5 items/);
    await userEvent.type(screen.getByRole("textbox", { name: "Search in www" }), "err");
    await waitFor(() => expect(rowNames()).toEqual(["error.log", "stderr.txt"]));
    expect(listFiles).toHaveBeenCalledWith(expect.objectContaining({ match: "err" }), expect.anything());
  });

  it("doesn't open a file whose name it can't send back", async () => {
    const readFile = vi.fn(() => text("x"));
    const { router } = await renderFiles("/servers/srv_1/files?path=/var/www", {
      listFiles: () =>
        create(ListFilesResponseSchema, { path: "/var/www", entries: [entry("caf�.txt", { unreadableName: true })] }),
      readFile,
    });
    await userEvent.click(await screen.findByText("caf�.txt"));
    expect(router.state.location.search).toEqual({ path: "/var/www" });
    expect(readFile).not.toHaveBeenCalled();
  });

  it("goes to where a symlink led, whatever the URL says", async () => {
    await renderFiles("/servers/srv_1/files?path=/var/run-link", { listFiles: () => site });
    const path = await screen.findByRole("navigation", { name: "Path" });
    expect(await within(path).findByText("www")).toHaveAttribute("aria-current", "page");
  });
});

describe("editing a file", () => {
  const open = (files: NonNullable<Api["files"]>, auth?: Api["auth"]) =>
    renderFiles(
      "/servers/srv_1/files?path=/var/www&file=/var/www/.user.ini",
      { listFiles: () => site, ...files },
      auth,
    );

  async function edited(files: NonNullable<Api["files"]>, auth?: Api["auth"]) {
    const rendered = await open(files, auth);
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    setEditorValue(field, "memory_limit = 512M");
    return { ...rendered, field };
  }

  const saveButton = () => screen.getByRole("button", { name: "Save" });

  it("offers a save only once something changed, and says it can't be undone", async () => {
    await open({ readFile: () => text("a\nb\n") });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    appendEditor(field, "c");
    expect(screen.getByText("1 line changed")).toBeVisible();
    expect(screen.getByText("Saving replaces the file at once, and can't be undone.")).toBeVisible();
    expect(screen.getByText("Edited")).toBeVisible();
    await expectAccessible(document.body);
  });

  it("saves what you typed over the version you read, and goes on from what it gave", async () => {
    const saveFile = vi.fn(() => saved("v2"));
    const { field } = await edited({ readFile: () => text("old\n"), saveFile });
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(1));
    expect(saveFile.mock.lastCall).toEqual([
      expect.objectContaining({
        serverId: "srv_1",
        path: "/var/www/.user.ini",
        content: "memory_limit = 512M",
        version: "v1",
      }),
      expect.anything(),
    ]);
    expect(await screen.findByText("Saved .user.ini", { selector: "p" })).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    appendEditor(field, "!");
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
    expect(saveFile.mock.lastCall).toEqual([expect.objectContaining({ version: "v2" }), expect.anything()]);
  });

  it("saves with the keyboard", async () => {
    const saveFile = vi.fn(() => saved());
    const { field } = await edited({ readFile: () => text("old\n"), saveFile });
    field.focus();
    fireEvent.keyDown(field, { key: "s", ctrlKey: true });
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(1));
  });

  it("sends a file's line endings back as they came", async () => {
    const saveFile = vi.fn(() => saved());
    await open({ readFile: () => text("a\r\nb\r\n"), saveFile });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(screen.getByText("CRLF")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    appendEditor(field, "c");
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalled());
    expect(saveFile.mock.lastCall).toEqual([expect.objectContaining({ content: "a\r\nb\r\nc" }), expect.anything()]);
  });

  it("saves a second time from what the first save wrote, so no untouched line's ending moves", async () => {
    let version = 1;
    const saveFile = vi.fn(() => saved(`v${++version}`));
    await open({ readFile: () => text("\rx\r\nx\n\n\n"), saveFile });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    setEditorValue(field, "x\n\nx\nx\n\n\n");
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(1));
    expect(saveFile.mock.lastCall).toEqual([
      expect.objectContaining({ content: "x\n\rx\r\nx\n\n\n" }),
      expect.anything(),
    ]);
    await waitFor(() => expect(screen.getAllByText("Saved .user.ini").length).toBeGreaterThan(0));
    setEditorValue(field, "x\n\nEDITED\nx\n\n\n");
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
    expect(saveFile.mock.lastCall).toEqual([
      expect.objectContaining({ content: "x\n\rEDITED\r\nx\n\n\n", version: "v2" }),
      expect.anything(),
    ]);
  });

  it("asks for one ending when an edit moves too much to keep each line's, and saves with it", async () => {
    const alternating = Array.from({ length: 1200 }, (_, i) => `line ${i}${i % 2 ? "\r\n" : "\n"}`).join("");
    const saveFile = vi.fn(() => saved());
    await open({ readFile: () => text(alternating), saveFile });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    const lines = alternating.replace(/\r\n/g, "\n").split("\n");
    lines.splice(3, 0, ...Array.from({ length: 501 }, (_, i) => `pasted ${i}`));
    lines[lines.length - 2] = "the last line, edited";
    setEditorValue(field, lines.join("\n"));
    await userEvent.click(saveButton());
    expect(await screen.findByText("This edit moves too much to keep each line's ending")).toBeVisible();
    expect(saveFile).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Save with CRLF" }));
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(1));
    expect(saveFile.mock.lastCall).toEqual([
      expect.objectContaining({ content: lines.join("\r\n") }),
      expect.anything(),
    ]);
  });

  // The re-check's medium: Save over it rereads the file, then asks for an ending again, and the pick
  // saved over the version first read, which the server refused again, round after round.
  it("saves a large edit over the server's version once you pick an ending after Save over it", async () => {
    const alternating = Array.from({ length: 1200 }, (_, i) => `line ${i}${i % 2 ? "\r\n" : "\n"}`).join("");
    let server = "v1";
    const readFile = vi.fn(() => text(alternating, { version: server }));
    const saveFile = vi.fn((req: { version: string }) => {
      if (req.version !== server) throw refused("file_changed", "it changed", Code.FailedPrecondition);
      server = "v9";
      return saved("v9");
    });
    await open({ readFile, saveFile });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    const lines = alternating.replace(/\r\n/g, "\n").split("\n");
    lines.splice(3, 0, ...Array.from({ length: 501 }, (_, i) => `pasted ${i}`));
    lines[lines.length - 2] = "the last line, edited";
    setEditorValue(field, lines.join("\n"));
    server = "v3";
    await userEvent.click(saveButton());
    await userEvent.click(await screen.findByRole("button", { name: "Save with CRLF" }));
    await screen.findByText("This file changed on the server");
    await userEvent.click(screen.getByRole("button", { name: "Save over it" }));
    await userEvent.click(await screen.findByRole("button", { name: "Save with CRLF" }));
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
    expect(saveFile.mock.calls.map(([req]) => req.version)).toEqual(["v1", "v3"]);
    expect(saveFile.mock.lastCall).toEqual([
      expect.objectContaining({ content: lines.join("\r\n"), version: "v3" }),
      expect.anything(),
    ]);
    expect(server).toBe("v9");
    await waitFor(() => expect(screen.getAllByText("Saved .user.ini").length).toBeGreaterThan(0));
  });

  it.each([
    ["one stray CRLF", "#!/bin/sh\necho a\r\necho b\n", "#!/bin/sh\necho a\r\necho b\nx"],
    ["a lone CR", "a\rb\n", "a\rb\nx"],
  ])("edits a file with %s, and saves each line with the ending it had", async (_, content, sent) => {
    const saveFile = vi.fn(() => saved());
    await open({ readFile: () => text(content), saveFile });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(field).not.toHaveAttribute("aria-readonly", "true");
    expect(screen.getByText("Mixed line endings")).toBeVisible();
    appendEditor(field, "x");
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalled());
    expect(saveFile.mock.lastCall).toEqual([expect.objectContaining({ content: sent }), expect.anything()]);
  });

  it("takes the server's version with mixed line endings in place of yours, and keeps them on the next save", async () => {
    const readFile = vi
      .fn()
      .mockReturnValueOnce(text("old\n"))
      .mockReturnValue(text("a\r\nb\n", { version: "v3" }));
    let calls = 0;
    const saveFile = vi.fn(() => {
      calls++;
      if (calls === 1) throw refused("file_changed", "it changed", Code.FailedPrecondition);
      return saved();
    });
    const { field } = await edited({ readFile, saveFile });
    await userEvent.click(saveButton());
    await userEvent.click(await screen.findByRole("button", { name: "Load the server's version" }));
    await waitFor(() => expect(editorValue(field)).toBe("a\nb\n"));
    expect(screen.getByText("Mixed line endings")).toBeVisible();
    appendEditor(field, "c");
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
    expect(saveFile.mock.lastCall).toEqual([expect.objectContaining({ content: "a\r\nb\nc" }), expect.anything()]);
  });

  it("reads a file from an agent too old to save, and says what to do", async () => {
    const saveFile = vi.fn(() => saved());
    await open({ readFile: () => text("old\n", { version: "" }), saveFile });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(field).toHaveAttribute("aria-readonly", "true");
    expect(screen.getByText("This server's agent can't save files")).toBeVisible();
    expect(screen.getByText("Update the agent on this server", { exact: false })).toBeVisible();
    appendEditor(field, "x");
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("says a save may still land, not that it failed", async () => {
    const saveFile = vi.fn(() => {
      throw refused(
        "save_may_land",
        "/var/www/.user.ini stopped answering as the agent began to write it, so this save may still land when it answers",
        Code.DeadlineExceeded,
      );
    });
    const { field } = await edited({ readFile: () => text("old\n"), saveFile });
    await userEvent.click(saveButton());
    expect(await screen.findByText("This save may still land")).toBeVisible();
    expect(screen.queryByText("Can't save this file")).toBeNull();
    expect(editorValue(field)).toBe("memory_limit = 512M");
  });

  it("says which file a path leads to, as that's where a save goes", async () => {
    await open({ readFile: () => text("old\n", { path: "/srv/releases/42/.user.ini" }) });
    await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(screen.getByText("/srv/releases/42/.user.ini")).toBeVisible();
    expect(screen.getByText("Leads to", { exact: false })).toBeVisible();
  });

  it("leaves the leading byte order mark for the agent to preserve on save", async () => {
    const received = toBinary(ReadFileResponseSchema, text("\uFEFFold\uFEFF\n"));
    const saveFile = vi.fn(() => saved());
    await open({ readFile: () => fromBinary(ReadFileResponseSchema, received), saveFile });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(editorValue(field)).toBe("old\uFEFF\n");
    appendEditor(field, "new");
    await userEvent.click(saveButton());
    await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(1));
    expect(saveFile.mock.lastCall).toEqual([expect.objectContaining({ content: "old\uFEFF\nnew" }), expect.anything()]);
  });

  it("discards what you typed on your word", async () => {
    const { field } = await edited({ readFile: () => text("old\n") });
    await userEvent.click(screen.getByRole("button", { name: "Discard" }));
    expect(editorValue(field)).toBe("old\n");
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
  });

  describe("when the file changed on the server", () => {
    const changed = () => {
      throw refused("file_changed", "/var/www/.user.ini changed since you opened it", Code.FailedPrecondition);
    };

    it("keeps what you typed, and says so", async () => {
      const { field } = await edited({ readFile: () => text("old\n"), saveFile: changed });
      await userEvent.click(saveButton());
      expect(await screen.findByText("This file changed on the server")).toBeVisible();
      expect(screen.getByText("What you typed is still here", { exact: false })).toBeVisible();
      expect(editorValue(field)).toBe("memory_limit = 512M");
      expect(saveButton()).toBeDisabled();
    });

    it("saves over it once you say so, over what's there now", async () => {
      const saveFile = vi.fn().mockImplementationOnce(changed).mockReturnValue(saved("v4"));
      const readFile = vi
        .fn()
        .mockReturnValueOnce(text("old\n"))
        .mockReturnValue(text("theirs\n", { version: "v3" }));
      const { field } = await edited({ readFile, saveFile });
      await userEvent.click(saveButton());
      await userEvent.click(await screen.findByRole("button", { name: "Save over it" }));
      await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
      expect(saveFile.mock.lastCall).toEqual([
        expect.objectContaining({ content: "memory_limit = 512M", version: "v3" }),
        expect.anything(),
      ]);
      expect(await screen.findByText("Saved .user.ini", { selector: "p" })).toBeVisible();
      expect(screen.queryByText("This file changed on the server")).toBeNull();
      expect(editorValue(field)).toBe("memory_limit = 512M");
    });

    it("loads the server's version in place of yours, once you say so", async () => {
      const readFile = vi
        .fn()
        .mockReturnValueOnce(text("old\n"))
        .mockReturnValue(text("theirs\n", { version: "v3" }));
      const saveFile = vi.fn().mockImplementationOnce(changed).mockReturnValue(saved("v4"));
      const { field } = await edited({ readFile, saveFile });
      await userEvent.click(saveButton());
      await userEvent.click(await screen.findByRole("button", { name: "Load the server's version" }));
      await waitFor(() => expect(editorValue(field)).toBe("theirs\n"));
      expect(screen.queryByText("This file changed on the server")).toBeNull();
      appendEditor(field, "x");
      await userEvent.click(saveButton());
      await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
      expect(saveFile.mock.lastCall).toEqual([expect.objectContaining({ version: "v3" }), expect.anything()]);
    });

    it("drops the notice with what you typed, if you discard it", async () => {
      const { field } = await edited({ readFile: () => text("old\n"), saveFile: changed });
      await userEvent.click(saveButton());
      await screen.findByText("This file changed on the server");
      await userEvent.click(screen.getByRole("button", { name: "Discard" }));
      expect(editorValue(field)).toBe("old\n");
      expect(screen.queryByText("This file changed on the server")).toBeNull();
    });

    it("stops if the path leads somewhere else now, and names it", async () => {
      const keys = "/root/.ssh/authorized_keys";
      const readFile = vi
        .fn()
        .mockReturnValueOnce(text("old\n"))
        .mockReturnValue(text("ssh-ed25519 AAAA admin\n", { path: keys, version: "v9" }));
      const saveFile = vi.fn(changed);
      const { field } = await edited({ readFile, saveFile });
      await userEvent.click(saveButton());
      await userEvent.click(await screen.findByRole("button", { name: "Save over it" }));
      expect(await screen.findByText("This isn't the file you opened")).toBeVisible();
      expect(screen.getByText(keys)).toBeVisible();
      expect(saveFile).toHaveBeenCalledTimes(1);
      expect(editorValue(field)).toBe("memory_limit = 512M");
      expect(screen.queryByRole("button", { name: "Save over it" })).toBeNull();
      expect(saveButton()).toBeDisabled();
      field.focus();
      fireEvent.keyDown(field, { key: "s", ctrlKey: true });
      expect(saveFile).toHaveBeenCalledTimes(1);
      // With it in front of you, you can go on.
      await userEvent.click(screen.getByRole("button", { name: "Load the server's version" }));
      await waitFor(() => expect(editorValue(field)).toBe("ssh-ed25519 AAAA admin\n"));
      expect(screen.queryByText("This isn't the file you opened")).toBeNull();
      expect(screen.getByText(keys)).toBeVisible();
    });

    it("won't save over a file that isn't text any more", async () => {
      const readFile = vi
        .fn()
        .mockReturnValueOnce(text("old\n"))
        .mockReturnValue(text("", { binary: true, version: "" }));
      const saveFile = vi.fn(changed);
      const { field } = await edited({ readFile, saveFile });
      await userEvent.click(saveButton());
      await userEvent.click(await screen.findByRole("button", { name: "Save over it" }));
      expect(await screen.findByText("Can't save this file")).toBeVisible();
      expect(saveFile).toHaveBeenCalledTimes(1);
      expect(editorValue(field)).toBe("memory_limit = 512M");
    });
  });

  it("keeps what you typed through any other failure, to try again", async () => {
    const saveFile = vi
      .fn()
      .mockImplementationOnce(() => {
        throw refused(
          "server_offline",
          "hz-1's agent isn't connected, so Dockwell can't reach its files",
          Code.Unavailable,
        );
      })
      .mockReturnValue(saved());
    const { field } = await edited({ readFile: () => text("old\n"), saveFile });
    await userEvent.click(saveButton());
    expect(await screen.findByText("Can't save this file")).toBeVisible();
    expect(screen.getByText("hz-1's agent isn't connected", { exact: false })).toBeVisible();
    expect(editorValue(field)).toBe("memory_limit = 512M");
    await userEvent.click(saveButton());
    expect(await screen.findByText("Saved .user.ini", { selector: "p" })).toBeVisible();
  });

  describe("with a file that's a way back onto the server", () => {
    const keys = "/root/.ssh/authorized_keys";
    const wayIn = () => text("ssh-ed25519 AAAA admin\n", { path: keys, wayBackIn: true });
    const asks = () => {
      throw authError(Code.PermissionDenied, "needs_step_up", `${keys} can let someone back onto this server`);
    };

    it("says it asks, confirms that path on that server, and saves with the proof", async () => {
      const passkeys = stubPasskeys();
      const saveFile = vi.fn((req: { proof: string }) => (req.proof ? saved() : asks()));
      const beginStepUp = vi.fn(() => ({ ceremonyId: "cer_1", optionsJson: requestOptions }));
      await edited(
        { readFile: wayIn, saveFile: saveFile as never },
        { getAuthState: () => authState(), beginStepUp, finishStepUp: () => ({ proof: "proof_1" }) },
      );
      expect(screen.getByText("It asks for your passkey", { exact: false })).toBeVisible();
      await userEvent.click(saveButton());
      await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
      expect(saveFile.mock.calls[0]?.[0]).toMatchObject({ proof: "", confirmedPath: keys });
      expect(saveFile.mock.lastCall?.[0]).toMatchObject({ proof: "proof_1", confirmedPath: keys, version: "v1" });
      expect(beginStepUp).toHaveBeenCalledWith(
        expect.objectContaining({ action: StepUpAction.SAVE_WAY_BACK_IN, target: `srv_1:${keys}` }),
        expect.anything(),
      );
      expect(passkeys.get).toHaveBeenCalledTimes(1);
      expect(await screen.findByText("Saved .user.ini", { selector: "p" })).toBeVisible();
    });

    it("offers to add a passkey here when there's none for this address, and keeps what you typed", async () => {
      stubPasskeys();
      const { field } = await edited(
        { readFile: wayIn, saveFile: asks },
        {
          getAuthState: () => authState(),
          beginStepUp: () => {
            throw authError(Code.FailedPrecondition, "no_passkey_here", "you have none here");
          },
        },
      );
      await userEvent.click(saveButton());
      expect(
        await screen.findByText("Saving this takes a passkey, and there's none for this address yet"),
      ).toBeVisible();
      expect(screen.getByRole("button", { name: "Add a passkey for this address" })).toBeEnabled();
      expect(screen.queryByText(/over SSH/)).toBeNull();
      expect(editorValue(field)).toBe("memory_limit = 512M");
    });

    it("says so in words if you close the passkey prompt, and keeps what you typed", async () => {
      stubPasskeys({ get: "NotAllowedError" });
      const { field } = await edited(
        { readFile: wayIn, saveFile: asks },
        {
          getAuthState: () => authState(),
          beginStepUp: () => ({ ceremonyId: "cer_1", optionsJson: requestOptions }),
        },
      );
      await userEvent.click(saveButton());
      expect(
        await screen.findByText("The passkey prompt closed, so nothing was saved. Save again when you're ready.", {
          exact: false,
        }),
      ).toBeVisible();
      expect(editorValue(field)).toBe("memory_limit = 512M");
    });

    it("says nothing of a passkey for any other file", async () => {
      await edited({ readFile: () => text("old\n") });
      expect(screen.queryByText("It asks for your passkey", { exact: false })).toBeNull();
    });
  });

  describe("when a session ends", () => {
    const signedIn = () => {
      let user = authState().user;
      const set = (next: typeof user) => {
        user = next;
      };
      return { auth: { getAuthState: () => authState({ user }) }, set };
    };
    const ended = () => refused("session_ended", "your session ended", Code.Unauthenticated);
    /** What a browser does when someone comes back to the tab, and what signing in comes to. */
    const refocus = () =>
      act(() => {
        focusManager.setFocused(false);
        focusManager.setFocused(true);
      });
    const signIn = () => screen.findByRole("heading", { level: 1, name: "Sign in to Dockwell" });

    it("offers what you typed back after you sign in, over the version you read", async () => {
      const session = signedIn();
      const saveFile = vi
        .fn()
        .mockImplementationOnce(() => {
          session.set(undefined);
          throw ended();
        })
        .mockReturnValue(saved());
      await edited({ readFile: () => text("old\n"), saveFile }, session.auth);
      await userEvent.click(saveButton());
      await signIn();

      session.set(authState().user);
      refocus();
      expect(await screen.findByText("You have unsaved changes to .user.ini")).toBeVisible();
      const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
      expect(editorValue(field)).toBe("old\n");
      expect(field).toHaveAttribute("aria-readonly", "true");
      await userEvent.click(screen.getByRole("button", { name: "Bring them back" }));
      expect(editorValue(field)).toBe("memory_limit = 512M");
      expect(screen.getByText("Edited")).toBeVisible();
      await userEvent.click(saveButton());
      await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(2));
      expect(saveFile.mock.lastCall).toEqual([
        expect.objectContaining({ content: "memory_limit = 512M", version: "v1" }),
        expect.anything(),
      ]);
    });

    it("does so when something in the background found it, with no save at all", async () => {
      const session = signedIn();
      await edited({ readFile: () => text("old\n") }, session.auth);
      session.set(undefined);
      refocus();
      await signIn();
      session.set(authState().user);
      refocus();
      expect(await screen.findByText("You have unsaved changes to .user.ini")).toBeVisible();
      await userEvent.click(screen.getByRole("button", { name: "Discard them" }));
      const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
      expect(editorValue(field)).toBe("old\n");
      expect(field).not.toHaveAttribute("aria-readonly", "true");
      expect(screen.queryByText("You have unsaved changes to .user.ini")).toBeNull();
    });

    it("says so if the file changed meanwhile, and a save then asks", async () => {
      const session = signedIn();
      const readFile = vi
        .fn()
        .mockReturnValueOnce(text("old\n"))
        .mockReturnValue(text("theirs\n", { version: "v3" }));
      const saveFile = vi.fn(() => {
        throw refused("file_changed", "it changed", Code.FailedPrecondition);
      });
      await edited({ readFile, saveFile }, session.auth);
      session.set(undefined);
      refocus();
      await signIn();
      session.set(authState().user);
      refocus();
      expect(await screen.findByText("the file has changed on the server since", { exact: false })).toBeVisible();
      await userEvent.click(screen.getByRole("button", { name: "Bring them back" }));
      await userEvent.click(saveButton());
      await waitFor(() => expect(saveFile).toHaveBeenCalledTimes(1));
      expect(saveFile.mock.lastCall).toEqual([expect.objectContaining({ version: "v1" }), expect.anything()]);
      expect(await screen.findByText("This file changed on the server")).toBeVisible();
    });

    it("never shows one person what another typed", async () => {
      const session = signedIn();
      await edited({ readFile: () => text("old\n") }, session.auth);
      session.set(undefined);
      refocus();
      await signIn();
      session.set(create(UserSchema, { id: "usr_someone_else", name: "Sam Okoye", role: Role.OWNER }));
      refocus();
      const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
      expect(editorValue(field)).toBe("old\n");
      expect(screen.queryByText("You have unsaved changes to .user.ini")).toBeNull();
    });
  });

  it("offers nothing back once you've said to leave it", async () => {
    vi.stubGlobal("confirm", () => true);
    const { router } = await edited({ readFile: () => text("old\n") });
    await userEvent.click(screen.getByRole("button", { name: "Close .user.ini" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ path: "/var/www" }));
    await act(() =>
      router.navigate({
        to: "/servers/$serverId/files",
        params: { serverId: "srv_1" },
        search: { path: "/var/www", file: "/var/www/.user.ini" },
      }),
    );
    await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    expect(screen.queryByText("You have unsaved changes to .user.ini")).toBeNull();
  });

  it("closes up the columns of facts beside an open file, so a name keeps its room", async () => {
    vi.stubGlobal("confirm", () => true);
    const { router } = await edited({ readFile: () => text("old\n") });
    const width = (name: string) => screen.getByRole("columnheader", { name }).style.width;
    expect([width("Size"), width("Modified"), width("Permissions"), width("Owner")]).toEqual([
      "68px",
      "78px",
      "100px",
      "80px",
    ]);
    await userEvent.click(screen.getByRole("button", { name: "Close .user.ini" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ path: "/var/www" }));
    expect([width("Size"), width("Modified"), width("Permissions"), width("Owner")]).toEqual([
      "84px",
      "92px",
      "116px",
      "96px",
    ]);
  });

  it("asks before leaving what you typed", async () => {
    const confirm = vi.fn(() => false);
    vi.stubGlobal("confirm", confirm);
    const { router, field } = await edited({ readFile: () => text("old\n") });
    await userEvent.click(screen.getByRole("button", { name: "Close .user.ini" }));
    await waitFor(() => expect(confirm).toHaveBeenCalledTimes(1));
    expect(router.state.location.search).toMatchObject({ file: "/var/www/.user.ini" });
    expect(editorValue(field)).toBe("memory_limit = 512M");
    confirm.mockReturnValue(true);
    await userEvent.click(screen.getByRole("button", { name: "Close .user.ini" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ path: "/var/www" }));
  });

  it("lets you leave what you saved", async () => {
    const confirm = vi.fn(() => false);
    vi.stubGlobal("confirm", confirm);
    const { router } = await edited({ readFile: () => text("old\n"), saveFile: () => saved() });
    await userEvent.click(saveButton());
    await screen.findByText("Saved .user.ini", { selector: "p" });
    await userEvent.click(screen.getByRole("button", { name: "Close .user.ini" }));
    await waitFor(() => expect(router.state.location.search).toEqual({ path: "/var/www" }));
    expect(confirm).not.toHaveBeenCalled();
  });

  it("asks the folder again after a save, for its new size", async () => {
    const listFiles = vi.fn(() => site);
    const { field } = await edited({ listFiles, readFile: () => text("old\n"), saveFile: () => saved() });
    await waitFor(() => expect(listFiles).toHaveBeenCalled());
    const before = listFiles.mock.calls.length;
    await userEvent.click(saveButton());
    await screen.findByText("Saved .user.ini", { selector: "p" });
    await waitFor(() => expect(listFiles.mock.calls.length).toBeGreaterThan(before));
    expect(field).toBeVisible();
  });
});

describe("FilesPage on a phone", () => {
  it("shows what a folder holds, with only what fits", async () => {
    onPhone();
    await renderFiles("/servers/srv_1/files?path=/var/www", { listFiles: () => site });
    await screen.findByText("wp-admin");
    expect(screen.getAllByRole("columnheader").map((h) => h.textContent)).toEqual(["", "Name", "Size", "Actions"]);
    expect(screen.getByRole("navigation", { name: "Places" })).toBeVisible();
  });

  it("gives an open file the whole screen, with a way back to its folder", async () => {
    onPhone();
    await renderFiles("/servers/srv_1/files?path=/var/www&file=/var/www/.user.ini", {
      listFiles: () => site,
      readFile: () => text("memory_limit = 256M\n"),
    });
    expect(await screen.findByRole("heading", { level: 1, name: ".user.ini" })).toBeVisible();
    expect(await screen.findByRole("textbox", { name: "Contents of .user.ini" })).toBeVisible();
    expect(screen.getByText("/var/www")).toBeVisible();
    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Server hz-1" })).toBeNull();
    expect(screen.getByRole("link", { name: "Back to /var/www" })).toHaveAttribute(
      "href",
      "/servers/srv_1/files?path=%2Fvar%2Fwww",
    );
    await expectAccessible(document.body);
  });

  it("keeps what you typed as the phone turns", async () => {
    let matches = true;
    const listeners = new Set<() => void>();
    vi.stubGlobal("matchMedia", (query: string) => ({
      get matches() {
        return query === PHONE_QUERY && matches;
      },
      media: query,
      addEventListener: (_: string, fn: () => void) => {
        if (query === PHONE_QUERY) listeners.add(fn);
      },
      removeEventListener: (_: string, fn: () => void) => listeners.delete(fn),
    }));
    await renderFiles("/servers/srv_1/files?path=/var/www&file=/var/www/.user.ini", {
      listFiles: () => site,
      readFile: () => text("old\n"),
    });
    const field = await screen.findByRole("textbox", { name: "Contents of .user.ini" });
    appendEditor(field, "typed");
    matches = false;
    act(() => {
      for (const fn of listeners) fn();
    });
    expect(await screen.findByRole("table")).toBeVisible();
    expect(editorValue(screen.getByRole("textbox", { name: "Contents of .user.ini" }))).toBe("old\ntyped");
  });

  it("collapses deep paths into an ellipsis menu with Copy path and selects rows via a 44 px leading hit target (#1073, G8)", async () => {
    onPhone();
    const user = userEvent.setup();
    const deep = create(ListFilesResponseSchema, {
      path: "/var/lib/dockwell/srv/shop",
      directory: folderEntry("shop"),
      entries: [entry("README.md"), folderEntry("public")],
    });
    const readFile = vi.fn(() => text("hi\n"));
    const { container } = await renderFiles("/servers/srv_1/files?path=%2Fvar%2Flib%2Fdockwell%2Fsrv%2Fshop", {
      listFiles: () => deep,
      readFile,
    });
    await screen.findByText("README.md");
    const menuTrigger = screen.getByRole("button", { name: "Parent folders and path" });
    expect(menuTrigger).toBeVisible();
    // Parent crumb and current folder use dedicated classes so long names truncate inside 390 px.
    expect(container.querySelector(".files-crumb.is-parent .files-crumb-label")).toHaveTextContent("srv");
    expect(container.querySelector(".files-crumb-here")).toHaveTextContent("shop");
    // Copy path lives inside the breadcrumb menu on deep phone paths, not beside the breadcrumb or duplicated in More.
    expect(container.querySelector(".files-where button[aria-label^='Copy path']")).toBeNull();
    await user.click(screen.getByRole("button", { name: "Folder actions" }));
    expect(
      within(screen.getByRole("menu", { name: "Folder actions" })).queryByRole("menuitem", { name: "Copy path" }),
    ).toBeNull();
    await user.keyboard("{Escape}");

    await user.click(menuTrigger);
    const menu = screen.getByRole("menu", { name: "Parent folders and path" });
    expect(within(menu).getByRole("menuitem", { name: "/" })).toBeVisible();
    expect(within(menu).getByRole("menuitem", { name: "/var" })).toBeVisible();
    expect(within(menu).getByRole("menuitem", { name: "/var/lib" })).toBeVisible();
    expect(within(menu).getByRole("menuitem", { name: "/var/lib/dockwell" })).toBeVisible();
    expect(within(menu).getByRole("menuitem", { name: "Copy path" })).toBeVisible();
    await user.keyboard("{Escape}");

    // Tapping the leading .files-select-hit label checks the row without opening the file.
    const checkbox = screen.getByRole("checkbox", { name: "Select README.md" });
    const hit = checkbox.closest(".files-select-hit") as HTMLElement;
    expect(hit).not.toBeNull();
    await user.click(hit);
    expect(checkbox).toBeChecked();
    expect(readFile).not.toHaveBeenCalled();

    const css = readFileSync(resolve(import.meta.dirname, "FilesPage.css"), "utf8");
    expect(css).toMatch(/\.files-places\s+nav\s*\{[^}]*flex-wrap:\s*wrap;/);
    expect(css).toMatch(/\.files-select-hit\s*\{[^}]*min-width:\s*var\(--touch-target\)/);
  });

  it("keeps Copy path in the phone More menu on shallow paths where no breadcrumb ellipsis menu is shown", async () => {
    onPhone();
    const user = userEvent.setup();
    const shallow = create(ListFilesResponseSchema, {
      path: "/var",
      directory: folderEntry("var"),
      entries: [entry("README.md")],
    });
    await renderFiles("/servers/srv_1/files?path=%2Fvar", { listFiles: () => shallow });
    await screen.findByText("README.md");
    expect(screen.queryByRole("button", { name: "Parent folders and path" })).toBeNull();
    await user.click(screen.getByRole("button", { name: "Folder actions" }));
    expect(
      within(screen.getByRole("menu", { name: "Folder actions" })).getByRole("menuitem", { name: "Copy path" }),
    ).toBeVisible();
  });
});
