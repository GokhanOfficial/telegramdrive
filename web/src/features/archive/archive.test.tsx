// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ArchiveInspection, ArchiveJob, DriveNode } from "@/api/types";
import { archiveDockVisible } from "@/app/commands";
import { TooltipProvider } from "@/components/ui/controls";
import i18n from "@/i18n";
import { ExtractDialog } from "./ArchiveDialogs";
import { ArchiveJobsDock } from "./ArchiveJobsDock";

await i18n.changeLanguage("en");

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const problem = (status: number, code: string) => json({ error: { code, message: code } }, status);

const node = { id: "7", name: "lectures.part1.rar", kind: "file", size: 10, mime: "", parent_id: "1" } as DriveNode;
const inspection = (over: Partial<ArchiveInspection> = {}): ArchiveInspection => ({
  format: "rar",
  volumes: [
    { id: "7", name: "lectures.part1.rar", size: 10 },
    { id: "8", name: "lectures.part2.rar", size: 10 },
  ],
  encrypted: false,
  needs_password: false,
  entry_count: 1200,
  dir_count: 3,
  total_uncompressed: 3 * 1024 ** 3,
  limits: { max_entries: 10000, max_total_bytes: 50 * 1024 ** 3, max_disk_bytes: 10 * 1024 ** 3, max_memory_bytes: 1024 ** 3 },
  ...over,
});
const job = (over: Partial<ArchiveJob>): ArchiveJob => ({
  id: "1",
  kind: "extract",
  state: "running",
  source_name: "lectures.part1.rar",
  target_id: "9",
  target_name: "lectures",
  parent_id: "1",
  entries_done: 0,
  entries_total: null,
  entries_skipped: 0,
  bytes_done: 0,
  bytes_total: null,
  error: null,
  created_at: "2026-12-19T10:00:00Z",
  updated_at: "2026-12-19T10:00:00Z",
  finished_at: null,
  ...over,
});

type Call = { url: string; method: string; body: Record<string, unknown> | null };
function stubFetch(handler: (c: Call) => Response) {
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init: RequestInit = {}) => {
      const c = { url, method: init.method ?? "GET", body: init.body ? JSON.parse(init.body as string) : null };
      calls.push(c);
      return handler(c);
    }),
  );
  return calls;
}

const wrap = (ui: ReactNode) =>
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <TooltipProvider>
        <MemoryRouter>{ui}</MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  );

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("ExtractDialog", () => {
  it("summarises a multi-volume archive and queues the job", async () => {
    const calls = stubFetch((c) => (c.url === "/api/archive/inspect" ? json(inspection()) : json({ job: job({ state: "queued" }) }, 202)));
    archiveDockVisible.set(false);
    const onOpenChange = vi.fn();
    wrap(<ExtractDialog node={node} onOpenChange={onOpenChange} />);

    expect(await screen.findByText("RAR · 2 volumes")).toBeTruthy();
    expect(screen.getByText("1,200 files · 3 folders")).toBeTruthy();
    expect(screen.queryByLabelText("Password")).toBeNull();
    await userEvent.setup().click(screen.getByRole("button", { name: "Extract" }));

    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
    expect(calls.find((c) => c.url === "/api/archive/extract")?.body).toEqual({ node_id: "7" });
    expect(archiveDockVisible.get()).toBe(true);
  });

  it("keeps asking on a wrong password and sends the right one only with the job request", async () => {
    const calls = stubFetch((c) => {
      if (c.url === "/api/archive/inspect") {
        if (!c.body?.password) return json(inspection({ encrypted: true, needs_password: true, entry_count: 0, dir_count: 0, total_uncompressed: null }));
        return c.body.password === "right horse" ? json(inspection({ encrypted: true })) : problem(422, "wrong_password");
      }
      return json({ job: job({ state: "queued" }) }, 202);
    });
    const onOpenChange = vi.fn();
    wrap(<ExtractDialog node={node} onOpenChange={onOpenChange} />);
    const user = userEvent.setup();

    const field = await screen.findByLabelText("Password");
    expect(screen.queryByText(/files/)).toBeNull(); // header-encrypted: nothing to count yet
    await user.type(field, "wrong");
    await user.click(screen.getByRole("button", { name: "Extract" }));
    expect(await screen.findByText("Wrong password.")).toBeTruthy();
    expect(calls.some((c) => c.url === "/api/archive/extract")).toBe(false);
    expect(onOpenChange).not.toHaveBeenCalled();

    await user.clear(field);
    await user.type(field, "right horse");
    await user.click(screen.getByRole("button", { name: "Extract" }));
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false));
    expect(calls.find((c) => c.url === "/api/archive/extract")?.body).toEqual({ node_id: "7", password: "right horse" });
  });

  it("explains why an archive can't be extracted and offers no Extract button", async () => {
    stubFetch(() => problem(422, "too_many_entries"));
    wrap(<ExtractDialog node={node} onOpenChange={() => undefined} />);
    expect(await screen.findByText("This archive has more files than the server allows to extract at once.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Extract" })).toBeNull();
  });
});

describe("ArchiveJobsDock", () => {
  it("shows live progress and translated failures, and cancels a running job", async () => {
    const jobs = [
      job({ id: "1", entries_done: 40, entries_total: 1200, bytes_done: 1024 ** 3, bytes_total: 3 * 1024 ** 3 }),
      job({ id: "2", state: "failed", source_name: "bomb.zip", target_id: null, error: { code: "ratio_exceeded", message: "x" }, finished_at: "2026-12-19T10:01:00Z" }),
    ];
    const calls = stubFetch((c) => (c.url === "/api/archive/jobs" ? json({ jobs }) : json({ job: job({ state: "canceled" }) })));
    archiveDockVisible.set(true);
    wrap(<ArchiveJobsDock />);

    expect(await screen.findByText("1 archive job running")).toBeTruthy();
    expect(screen.getByText("40 / 1,200 files · 1 GB / 3 GB")).toBeTruthy();
    expect(screen.getByText("Extraction stopped: the archive expands suspiciously far (possible ZIP bomb).")).toBeTruthy();

    await userEvent.setup().click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(calls.some((c) => c.url === "/api/archive/jobs/1/cancel" && c.method === "POST")).toBe(true));
  });
});
