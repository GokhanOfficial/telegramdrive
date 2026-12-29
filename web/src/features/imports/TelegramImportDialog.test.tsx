// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ImportChatFile, ImportItem, ImportSession, ImportSources, NodeWithPath } from "@/api/types";
import { TooltipProvider } from "@/components/ui/controls";
import { commands } from "@/app/commands";
import i18n from "@/i18n";
import { TelegramImportDialog, type ImportTab } from "./TelegramImportDialog";
import { TelegramImportHost } from "./TelegramImportHost";

await i18n.changeLanguage("en");

const NOW = Date.parse("2026-12-13T12:00:00Z");

const sources = (extra: Partial<ImportSources> = {}): ImportSources => ({
  encryption_enabled: true,
  vault_locked: false,
  bots: [{ id: "3", label: "Import bot", username: "import_bot" }],
  accounts: [{ id: "5", label: "My account", username: "me" }],
  ...extra,
});

const counts = (c: Partial<ImportSession["counts"]> = {}): ImportSession["counts"] => ({
  total: 0,
  queued: 0,
  running: 0,
  completed: 0,
  failed: 0,
  ...c,
});

const session = (extra: Partial<ImportSession> = {}): ImportSession => ({
  id: "50",
  mode: "bot",
  account_id: "3",
  bot_username: "import_bot",
  target_parent_id: "7",
  target_path: "/Documents",
  encrypt: true,
  source_chat_title: "",
  state: "listening",
  expires_at: new Date(NOW + 270_000).toISOString(),
  last_error: "",
  created_at: new Date(NOW).toISOString(),
  updated_at: new Date(NOW).toISOString(),
  counts: counts(),
  ...extra,
});

const item = (id: string, filename: string, state: ImportItem["state"], extra: Partial<ImportItem> = {}): ImportItem => ({
  id,
  session_id: "50",
  source_message_id: `m${id}`,
  filename,
  mime: "application/pdf",
  size: 2048,
  state,
  node_id: null,
  error: "",
  ...extra,
});

const documents: NodeWithPath = {
  id: "7",
  uid: "u7",
  parent_id: "0",
  name: "Documents",
  kind: "dir",
  size: 0,
  mime: "",
  encrypted: false,
  status: "stored",
  part_count: 0,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
  path: [{ id: "0", name: "" }],
};

type Handler = (body: unknown, query: URLSearchParams) => unknown;

/** Routes "METHOD /path" (query stripped) to handlers; anything else 404s loudly. */
function server(routes: Record<string, Handler>) {
  const calls: { route: string; body: unknown; query: URLSearchParams }[] = [];
  vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
    const [path, qs = ""] = String(url).split("?");
    const route = `${init.method} ${path}`;
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    const query = new URLSearchParams(qs);
    calls.push({ route, body, query });
    const handler = routes[route];
    if (!handler) return new Response(JSON.stringify({ error: { code: "not_found", message: route } }), { status: 404 });
    const out = handler(body, query);
    return out === undefined ? new Response(null, { status: 204 }) : new Response(JSON.stringify(out));
  });
  return calls;
}

function mount(opts: { folder?: string; initialTab?: ImportTab } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const invalidate = vi.spyOn(client, "invalidateQueries");
  const onOpenChange = vi.fn();
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <MemoryRouter>
          <TelegramImportDialog open onOpenChange={onOpenChange} folder={opts.folder ?? "7"} initialTab={opts.initialTab} pollMs={40} />
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );
  const invalidatedKeys = () => invalidate.mock.calls.map((c) => JSON.stringify((c[0] as { queryKey?: unknown })?.queryKey));
  return { invalidatedKeys, onOpenChange };
}

beforeEach(() => {
  // Freeze the clock only (timers stay real) so the countdown is deterministic.
  vi.useFakeTimers({ toFake: ["Date"] });
  vi.setSystemTime(NOW);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("Telegram import dialog", () => {
  it("runs a 5-minute bot window: countdown, live items, refresh on completion, stop", async () => {
    let polls = 0;
    let cancelled = false;
    const calls = server({
      "GET /api/imports/sources": () => sources(),
      "GET /api/nodes/7": () => documents,
      "POST /api/imports/bot": () => session(),
      "GET /api/imports/50": () => {
        polls++;
        if (cancelled) return { session: session({ state: "cancelled", counts: counts({ total: 1, completed: 1 }) }), items: [item("1", "report.pdf", "completed")] };
        if (polls < 2) return { session: session(), items: [] };
        if (polls < 4) return { session: session({ counts: counts({ total: 1, running: 1 }) }), items: [item("1", "report.pdf", "running")] };
        return { session: session({ counts: counts({ total: 1, completed: 1 }) }), items: [item("1", "report.pdf", "completed")] };
      },
      "POST /api/imports/50/cancel": () => {
        cancelled = true;
        return session({ state: "cancelled", counts: counts({ total: 1, completed: 1 }) });
      },
      "GET /api/imports": () => ({ sessions: [] }),
    });
    const { invalidatedKeys } = mount();
    const user = userEvent.setup();

    // Shared controls: the target folder and the encryption default come from the server.
    await waitFor(() => expect(screen.getByTestId("import-target").textContent).toBe("/Documents"));
    const encrypt = screen.getByRole("switch", { name: /Encrypt files/ });
    expect(encrypt.getAttribute("aria-checked")).toBe("true");

    await user.click(await screen.findByRole("button", { name: "Start 5-minute import window" }));
    expect(calls.find((c) => c.route === "POST /api/imports/bot")?.body).toEqual({ account_id: "3", target_parent_id: "7", encrypt: true });

    expect(await screen.findByText("Forward files to @import_bot within 5 minutes")).toBeTruthy();
    expect(screen.getByTestId("import-countdown").textContent).toBe("04:30");

    // Items show up and move on as the session is polled.
    expect(await screen.findByText("report.pdf")).toBeTruthy();
    await waitFor(() => expect(within(screen.getByTestId("import-item")).getByText("Done")).toBeTruthy());
    // Completed went 0 -> 1: the explorer listings are refreshed.
    await waitFor(() => expect(invalidatedKeys()).toContain(JSON.stringify(["children"])));
    expect(invalidatedKeys()).toEqual(expect.arrayContaining([JSON.stringify(["tree"]), JSON.stringify(["node"]), JSON.stringify(["storage"])]));

    await user.click(screen.getByRole("button", { name: "Stop listening" }));
    await waitFor(() => expect(calls.some((c) => c.route === "POST /api/imports/50/cancel")).toBe(true));
    expect(await screen.findByText("Cancelled")).toBeTruthy();
    expect(screen.queryByTestId("import-countdown")).toBeNull();
    expect(screen.getByRole("button", { name: "Start a new window" })).toBeTruthy();
  });

  it("explains how to continue when no bot or account is connected", async () => {
    server({ "GET /api/imports/sources": () => sources({ bots: [], accounts: [] }), "GET /api/nodes/7": () => documents });
    mount();
    const user = userEvent.setup();
    expect(await screen.findByText("No bot connected")).toBeTruthy();
    expect(screen.getByRole("link", { name: /Open Telegram settings/ }).getAttribute("href")).toBe("/settings/telegram");
    await user.click(screen.getByRole("tab", { name: "From chat" }));
    expect(await screen.findByText("No user account connected")).toBeTruthy();
  });

  it("cannot encrypt while the drive is locked", async () => {
    server({ "GET /api/imports/sources": () => sources({ vault_locked: true }), "GET /api/nodes/7": () => documents });
    mount();
    const toggle = await screen.findByRole("switch", { name: /Encrypt files/ });
    expect(toggle.getAttribute("aria-checked")).toBe("false");
    expect((toggle as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(/The drive is locked/)).toBeTruthy();
  });

  it("imports the files chosen from a chat into the chosen folder", async () => {
    const file = (id: string, name: string, size: number): ImportChatFile => ({
      message_id: id,
      chat_id: "-1001",
      access_hash: "hash9",
      filename: name,
      mime: "application/zip",
      size,
      date: "2026-12-10T10:00:00Z",
    });
    const calls = server({
      "GET /api/imports/sources": () => sources(),
      "GET /api/nodes/7": () => documents,
      "GET /api/imports/accounts/5/dialogs": () => ({
        dialogs: [
          { chat_id: "1", access_hash: "h1", kind: "saved", title: "Me", username: "me" },
          { chat_id: "-1001", access_hash: "hash9", kind: "channel", title: "Project files", username: "proj" },
          { chat_id: "22", access_hash: "h22", kind: "group", title: "Family", username: "" },
        ],
      }),
      "GET /api/imports/accounts/5/chats/-1001/files": (_b, q) =>
        q.get("offset_id") === "0" ? { files: [file("30", "a.zip", 1024), file("20", "b.zip", 2048)] } : q.get("offset_id") === "20" ? { files: [file("10", "c.zip", 4096)] } : { files: [] },
      "POST /api/imports/account": () => session({ id: "60", mode: "account", account_id: "5", bot_username: "", source_chat_title: "Project files", state: "queued", expires_at: null, counts: counts({ total: 3, queued: 3 }) }),
      "GET /api/imports": () => ({
        sessions: [session({ id: "60", mode: "account", account_id: "5", bot_username: "", source_chat_title: "Project files", state: "queued", expires_at: null, counts: counts({ total: 3, queued: 2, running: 1 }) })],
      }),
      "GET /api/imports/60": () => ({
        session: session({ id: "60", mode: "account", state: "queued", expires_at: null, counts: counts({ total: 3, queued: 2, running: 1 }) }),
        items: [item("1", "a.zip", "running", { session_id: "60" }), item("2", "b.zip", "queued", { session_id: "60" })],
      }),
    });
    mount();
    const user = userEvent.setup();

    await user.click(await screen.findByRole("tab", { name: "From chat" }));
    // Account picker: search narrows the chat list; kinds are labelled.
    await screen.findByText("Project files");
    expect(screen.getByText("Saved Messages", { selector: "span.block" })).toBeTruthy();
    await user.type(screen.getByRole("textbox", { name: "Search chats" }), "fam");
    expect(screen.queryByText("Project files")).toBeNull();
    await user.clear(screen.getByRole("textbox", { name: "Search chats" }));

    await user.click(await screen.findByRole("button", { name: /Project files/ }));
    await screen.findByText("a.zip");
    expect(screen.getByText("b.zip")).toBeTruthy();

    // "Load more" continues below the lowest message id seen so far.
    await user.click(screen.getByRole("button", { name: "Load more" }));
    await screen.findByText("c.zip");
    expect(calls.filter((c) => c.route === "GET /api/imports/accounts/5/chats/-1001/files").map((c) => c.query.get("offset_id"))).toEqual(["0", "20"]);
    expect(calls.find((c) => c.route.endsWith("/files"))?.query.get("access_hash")).toBe("hash9");

    // Direct import this time; pick everything but the middle file.
    await user.click(screen.getByRole("switch", { name: /Encrypt files/ }));
    await user.click(screen.getByRole("button", { name: "Select all" }));
    expect(screen.getByRole("button", { name: "Import selected (3)" })).toBeTruthy();
    await user.click(screen.getByRole("checkbox", { name: "b.zip" }));
    expect(screen.getByText("2 selected · 5 KB")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Import selected (2)" }));

    await waitFor(() => expect(calls.some((c) => c.route === "POST /api/imports/account")).toBe(true));
    expect(calls.find((c) => c.route === "POST /api/imports/account")?.body).toEqual({
      account_id: "5",
      chat_id: "-1001",
      access_hash: "hash9",
      chat_title: "Project files",
      target_parent_id: "7",
      encrypt: false,
      files: [
        { message_id: "30", filename: "a.zip", mime: "application/zip", size: 1024 },
        { message_id: "10", filename: "c.zip", mime: "application/zip", size: 4096 },
      ],
    });

    // Lands on the queue with the new session opened.
    expect(await screen.findByText("Chat: Project files")).toBeTruthy();
    expect(await screen.findByText("b.zip")).toBeTruthy();
    expect(screen.getAllByTestId("import-item")).toHaveLength(2);
  });

  it("changes the destination folder through the inline picker", async () => {
    const calls = server({
      "GET /api/imports/sources": () => sources(),
      "GET /api/nodes/0": () => ({ ...documents, id: "0", name: "", path: [] }),
      "GET /api/nodes/7": () => documents,
      "GET /api/nodes/0/children": () => ({ items: [documents], next_cursor: null, total: 1 }),
      "GET /api/nodes/7/children": () => ({ items: [], next_cursor: null, total: 0 }),
      "POST /api/imports/bot": () => session({ target_parent_id: "0", target_path: "/" }),
      "GET /api/imports/50": () => ({ session: session({ target_parent_id: "0" }), items: [] }),
      "GET /api/imports": () => ({ sessions: [] }),
    });
    mount();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Change folder" }));
    await user.click(await screen.findByRole("button", { name: "My files" }));
    await user.click(screen.getByRole("button", { name: "Use this folder" }));
    await waitFor(() => expect(screen.getByTestId("import-target").textContent).toBe("/"));
    await user.click(screen.getByRole("button", { name: "Start 5-minute import window" }));
    await waitFor(() => expect(calls.find((c) => c.route === "POST /api/imports/bot")?.body).toMatchObject({ target_parent_id: "0" }));
  });

  it("lists past and running imports with per-file status and cancels an active one", async () => {
    let cancelled = false;
    const running = session({ id: "61", mode: "account", source_chat_title: "Project files", state: "running", expires_at: null, counts: counts({ total: 3, completed: 1, running: 1, queued: 1 }) });
    const done = session({ id: "62", state: "completed", expires_at: null, encrypt: false, counts: counts({ total: 2, completed: 1, failed: 1 }) });
    const calls = server({
      "GET /api/imports/sources": () => sources(),
      "GET /api/imports": () => ({ sessions: cancelled ? [{ ...running, state: "cancelled" }, done] : [running, done] }),
      "GET /api/imports/62": () => ({
        session: done,
        items: [item("7", "ok.pdf", "completed", { session_id: "62" }), item("8", "broken.pdf", "failed", { session_id: "62", error: "file reference expired" }), item("9", "dup.pdf", "skipped", { session_id: "62" })],
      }),
      "POST /api/imports/61/cancel": () => {
        cancelled = true;
        return { ...running, state: "cancelled" };
      },
    });
    mount({ initialTab: "queue" });
    const user = userEvent.setup();

    const rows = await screen.findAllByTestId("import-session");
    expect(rows).toHaveLength(2);
    expect(within(rows[0]!).getByText("Chat: Project files")).toBeTruthy();
    expect(within(rows[0]!).getByText("Importing")).toBeTruthy();
    expect(within(rows[0]!).getByText("1 of 3 done")).toBeTruthy();
    expect(within(rows[1]!).getByText("Bot @import_bot")).toBeTruthy();
    expect(within(rows[1]!).getByText("Completed")).toBeTruthy();
    expect(within(rows[1]!).getByText(/1 failed/)).toBeTruthy();
    // Finished sessions can't be cancelled.
    expect(within(rows[1]!).queryByRole("button", { name: "Cancel import" })).toBeNull();

    await user.click(within(rows[1]!).getByRole("button", { name: /Show files/ }));
    const items = await within(rows[1]!).findAllByTestId("import-item");
    expect(items.map((li) => li.textContent)).toEqual([
      expect.stringContaining("ok.pdf"),
      expect.stringContaining("broken.pdf"),
      expect.stringContaining("dup.pdf"),
    ]);
    expect(within(rows[1]!).getByText("file reference expired")).toBeTruthy();
    expect(within(rows[1]!).getByText("Skipped")).toBeTruthy();

    await user.click(within(rows[0]!).getByRole("button", { name: "Cancel import" }));
    await waitFor(() => expect(calls.some((c) => c.route === "POST /api/imports/61/cancel")).toBe(true));
    expect(await within((await screen.findAllByTestId("import-session"))[0]!).findByText("Cancelled")).toBeTruthy();
  });

  it("invalidates search even when a started import finishes before the first queue poll", async () => {
    const f: ImportChatFile = {
      message_id: "30",
      chat_id: "-1001",
      access_hash: "hash9",
      filename: "fast.pdf",
      mime: "application/pdf",
      size: 1024,
      date: "2026-12-10T10:00:00Z",
    };
    const started = session({
      id: "70",
      mode: "account",
      account_id: "5",
      bot_username: "",
      source_chat_title: "Project files",
      state: "queued",
      expires_at: null,
      counts: counts({ total: 1, queued: 1, completed: 0 }),
    });
    const finished = { ...started, state: "completed" as const, counts: counts({ total: 1, completed: 1 }) };
    server({
      "GET /api/imports/sources": () => sources(),
      "GET /api/nodes/7": () => documents,
      "GET /api/imports/accounts/5/dialogs": () => ({
        dialogs: [{ chat_id: "-1001", access_hash: "hash9", kind: "channel", title: "Project files", username: "proj" }],
      }),
      "GET /api/imports/accounts/5/chats/-1001/files": () => ({ files: [f] }),
      "POST /api/imports/account": () => started,
      // Already completed before the very first queue poll runs.
      "GET /api/imports": () => ({ sessions: [finished] }),
      "GET /api/imports/70": () => ({ session: finished, items: [item("1", "fast.pdf", "completed", { session_id: "70" })] }),
    });
    const { invalidatedKeys } = mount({ initialTab: "account" });
    const user = userEvent.setup();

    await user.click(await screen.findByRole("button", { name: /Project files/ }));
    await user.click(await screen.findByRole("checkbox", { name: "fast.pdf" }));
    await user.click(screen.getByRole("button", { name: "Import selected (1)" }));

    await screen.findByText("Completed");
    await waitFor(() => expect(invalidatedKeys()).toContain(JSON.stringify(["search"])));
  });

  it("keeps polling started imports at the host level after the dialog closes and invalidates search on completion", async () => {
    let polls = 0;
    const f: ImportChatFile = {
      message_id: "31",
      chat_id: "-1001",
      access_hash: "hash9",
      filename: "bg.pdf",
      mime: "application/pdf",
      size: 1024,
      date: "2026-12-10T10:00:00Z",
    };
    const running = session({
      id: "71",
      mode: "account",
      account_id: "5",
      bot_username: "",
      source_chat_title: "Project files",
      state: "running",
      expires_at: null,
      counts: counts({ total: 1, running: 1, completed: 0 }),
    });
    const completed = { ...running, state: "completed" as const, counts: counts({ total: 1, completed: 1 }) };
    server({
      "GET /api/imports/sources": () => sources(),
      "GET /api/nodes/0": () => ({ ...documents, id: "0", name: "", path: [] }),
      "GET /api/imports/accounts/5/dialogs": () => ({
        dialogs: [{ chat_id: "-1001", access_hash: "hash9", kind: "channel", title: "Project files", username: "proj" }],
      }),
      "GET /api/imports/accounts/5/chats/-1001/files": () => ({ files: [f] }),
      "POST /api/imports/account": () => running,
      "GET /api/imports": () => ({ sessions: [polls++ < 2 ? running : completed] }),
      "GET /api/imports/71": () => ({ session: running, items: [] }),
    });
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    qc.setQueryData(["search", "bg"], {});
    render(
      <QueryClientProvider client={qc}>
        <TooltipProvider>
          <MemoryRouter>
            <TelegramImportHost pollMs={30} />
          </MemoryRouter>
        </TooltipProvider>
      </QueryClientProvider>,
    );
    const user = userEvent.setup();
    commands.emit("telegram-import");

    await user.click(await screen.findByRole("tab", { name: "From chat" }));
    await user.click(await screen.findByRole("button", { name: /Project files/ }));
    await user.click(await screen.findByRole("checkbox", { name: "bg.pdf" }));
    await user.click(screen.getByRole("button", { name: "Import selected (1)" }));
    await screen.findByText("Chat: Project files");

    // Close the dialog while the import is still running.
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // Host continues polling in the background and invalidates search when it finishes.
    await waitFor(() => expect(qc.getQueryState(["search", "bg"])?.isInvalidated).toBe(true));
  });
});
