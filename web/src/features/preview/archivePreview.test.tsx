// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ArchiveEntry, ArchiveListing, DriveNode } from "@/api/types";
import i18n from "@/i18n";
import ArchivePreview from "./ArchivePreview";
import { cancelImage } from "./media";

await i18n.changeLanguage("en");

const node: DriveNode = {
  id: "7",
  uid: "uid-7",
  parent_id: "0",
  name: "project.zip",
  kind: "file",
  size: 4096,
  mime: "application/zip",
  encrypted: false,
  status: "stored",
  part_count: 1,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
};

let index = 0;
const entry = (path: string, extra: Partial<ArchiveEntry> = {}): ArchiveEntry => ({
  index: index++,
  path,
  name: path.split("/").filter(Boolean).pop()!,
  dir: path.endsWith("/"),
  size: 1000,
  compressed_size: 400,
  modified_at: "2020-06-15T10:00:00Z",
  method: "deflate",
  encrypted: false,
  ...extra,
});

function listing(entries: ArchiveEntry[], extra: Partial<ArchiveListing> = {}): ArchiveListing {
  return {
    format: "zip",
    total_entries: entries.length,
    truncated: false,
    total_uncompressed: entries.reduce((n, e) => n + e.size, 0),
    total_compressed: entries.reduce((n, e) => n + e.compressed_size, 0),
    entries,
    ...extra,
  };
}

const requests: string[] = [];
let handler: (url: string) => Response | Promise<Response>;

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const apiError = (status: number, code: string) => json({ error: { code, message: code } }, status);

function sample() {
  index = 0;
  return listing([
    entry("README.md", { size: 2000, compressed_size: 800 }),
    entry("src/main.go", { size: 3000, compressed_size: 1000 }),
    entry("src/lib/util.go", { size: 500, compressed_size: 200 }),
    entry("src/secret.txt", { encrypted: true, size: 40, compressed_size: 52 }),
    entry("assets/logo.png", { size: 9000, compressed_size: 9000, method: "store" }),
    entry("assets/huge.log", { size: 2 * 1024 * 1024 }),
    entry("bin/tool.exe", { size: 70000 }),
  ]);
}

function show(l: ArchiveListing | null = sample()) {
  handler = (url) => {
    if (url === "/api/nodes/7/archive") return l ? json(l) : apiError(422, "invalid_archive");
    return new Response("", { status: 404 });
  };
  const onDownload = vi.fn();
  const view = render(<ArchivePreview node={node} topbar={<header>topbar</header>} onDownload={onDownload} />);
  return { user: userEvent.setup(), onDownload, ...view };
}

const names = () =>
  within(screen.getByRole("table"))
    .getAllByRole("row")
    .slice(1)
    .map((r) => within(r).getAllByRole("cell")[0]!.textContent);

beforeEach(() => {
  requests.length = 0;
  localStorage.clear();
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      requests.push(url);
      return handler(url);
    }),
  );
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("archive preview", () => {
  it("lists the root with folders first and a summary of the whole archive", async () => {
    show();
    await screen.findByRole("table");
    expect(requests).toEqual(["/api/nodes/7/archive"]);
    expect(names()).toEqual(["assets2 files", "bin1 file", "src3 files", "README.md"]);
    const bar = screen.getByRole("toolbar", { name: "Archive contents" });
    expect(bar.textContent).toContain("7 entries");
    expect(bar.textContent).toContain("2.1 MB unpacked");
    expect(bar.textContent).toMatch(/packed · \d+% smaller/);
    // Folder totals include everything below them.
    const src = screen.getByRole("button", { name: /^src/ }).closest("tr")!;
    expect(within(src).getAllByRole("cell")[1]!.textContent).toBe("3.5 KB");
    expect(screen.queryByRole("navigation")).toBeNull();
  });

  it("goes into a folder (even one the ZIP never listed) and back through the breadcrumb", async () => {
    const { user } = show();
    await user.click(await screen.findByRole("button", { name: /^src/ }));
    expect(names()).toEqual(["lib1 file", "main.go", "secret.txtEncrypted"]);
    const crumbsNav = screen.getByRole("navigation", { name: "Folder path" });
    expect(within(crumbsNav).getByText("src").getAttribute("aria-current")).toBe("page");

    await user.click(screen.getByRole("button", { name: /^lib/ }));
    expect(names()).toEqual(["util.go"]);
    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: "src" }));
    expect(names()).toEqual(["lib1 file", "main.go", "secret.txtEncrypted"]);
    await user.click(within(screen.getByRole("navigation")).getByRole("button", { name: "project.zip" }));
    expect(names()[0]).toBe("assets2 files");
    expect(screen.queryByRole("navigation")).toBeNull();
  });

  it("filters across every folder, shows where hits live, and restores the folder view", async () => {
    const { user } = show();
    await user.click(await screen.findByRole("button", { name: /^src/ }));
    await user.type(screen.getByRole("searchbox", { name: "Search this archive" }), ".GO");
    expect(names()).toEqual(["util.gosrc/lib", "main.gosrc"]);
    expect(screen.getByRole("status").textContent).toBe("2 matches across the archive");
    expect(screen.queryByRole("navigation")).toBeNull();

    await user.clear(screen.getByRole("searchbox"));
    await user.type(screen.getByRole("searchbox"), "nothing-here");
    expect(screen.getByText("No files match “nothing-here”.")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Clear search" }));
    expect(names()).toEqual(["lib1 file", "main.go", "secret.txtEncrypted"]);
  });

  it("marks encrypted members and offers neither download nor preview for them", async () => {
    const { user } = show();
    await user.click(await screen.findByRole("button", { name: /^src/ }));
    const row = screen.getByText("secret.txt").closest("tr")!;
    expect(within(row).getByText("Encrypted")).toBeTruthy();
    expect(within(row).queryByRole("button")).toBeNull();
    const plain = screen.getByText("main.go").closest("tr")!;
    expect(within(plain).getAllByRole("button").map((b) => b.getAttribute("aria-label"))).toEqual([
      "Preview main.go",
      "Download main.go",
    ]);
  });

  it("only offers a quick preview for small text and images", async () => {
    const { user } = show();
    await user.click(await screen.findByRole("button", { name: /^assets/ }));
    const labels = (name: string) =>
      within(screen.getByText(name).closest("tr")!).getAllByRole("button").map((b) => b.getAttribute("aria-label"));
    expect(labels("logo.png")).toEqual(["Preview logo.png", "Download logo.png"]);
    expect(labels("huge.log")).toEqual(["Download huge.log"]);
  });

  it("downloads one member through its own URL", async () => {
    const { user } = show();
    const clicked: { href: string; download: string }[] = [];
    vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
      clicked.push({ href: this.getAttribute("href")!, download: this.download });
    });
    await user.click(await screen.findByRole("button", { name: "Download README.md" }));
    expect(clicked).toEqual([{ href: "/api/nodes/7/archive/entry?index=0", download: "README.md" }]);
  });

  it("reads a text member inline as plain text and returns to the same folder", async () => {
    const { user } = show();
    handler = (url) =>
      url === "/api/nodes/7/archive"
        ? json(sample())
        : new Response("package main\n// <script>alert(1)</script>\n", { status: 200 });
    await user.click(await screen.findByRole("button", { name: /^src/ }));
    await user.click(screen.getByRole("button", { name: "Preview main.go" }));
    const code = await screen.findByRole("region", { name: "main.go" });
    expect(requests.at(-1)).toBe("/api/nodes/7/archive/entry?index=1&inline=1");
    expect(code.querySelector("pre")!.textContent).toContain("<script>alert(1)</script>");
    expect(code.querySelector("script")).toBeNull();

    await user.click(screen.getByRole("button", { name: "Back to archive" }));
    expect(names()).toEqual(["lib1 file", "main.go", "secret.txtEncrypted"]);
  });

  it("renders Markdown members without executing HTML", async () => {
    const { user } = show();
    handler = (url) =>
      url === "/api/nodes/7/archive"
        ? json(sample())
        : new Response("# Hello\n\n<img src=x onerror=alert(1)>\n\n[x](javascript:alert(1))", { status: 200 });
    await user.click(await screen.findByRole("button", { name: "Preview README.md" }));
    const region = await screen.findByRole("region", { name: "README.md" });
    await waitFor(() => expect(within(region).getByRole("heading", { name: "Hello" })).toBeTruthy());
    expect(region.querySelector("img, script")).toBeNull();
    expect(region.querySelector("a[href^='javascript']")).toBeNull();
  });

  it("shows an image member through the inline URL", async () => {
    const { user } = show();
    await user.click(await screen.findByRole("button", { name: /^assets/ }));
    await user.click(screen.getByRole("button", { name: "Preview logo.png" }));
    const img = await screen.findByRole("img", { name: "logo.png" });
    expect(img.getAttribute("src")).toBe("/api/nodes/7/archive/entry?index=4&inline=1");
  });

  it("cancels a picture that is still downloading when the viewer goes back", async () => {
    const { user } = show();
    await user.click(await screen.findByRole("button", { name: /^assets/ }));
    await user.click(screen.getByRole("button", { name: "Preview logo.png" }));
    const img = await screen.findByRole<HTMLImageElement>("img", { name: "logo.png" });
    // Exercise cancellation's error event while the img is still mounted and React's onError is attached.
    cancelImage(img);
    expect(img.getAttribute("src")).toBeNull();
    fireEvent.error(img);
    expect(requests.filter((u) => u.includes("/entry"))).toEqual([]);

    // Re-open and verify navigating back itself cancels an in-flight image via ref cleanup.
    await user.click(screen.getByRole("button", { name: "Back to archive" }));
    await user.click(screen.getByRole("button", { name: "Preview logo.png" }));
    const img2 = await screen.findByRole<HTMLImageElement>("img", { name: "logo.png" });
    expect(img2.getAttribute("src")).toBe("/api/nodes/7/archive/entry?index=4&inline=1");
    await user.click(screen.getByRole("button", { name: "Back to archive" }));
    expect(img2.getAttribute("src")).toBeNull();
  });

  it("says when a member can't be read as text", async () => {
    const { user } = show();
    handler = (url) => (url === "/api/nodes/7/archive" ? json(sample()) : new Response(new Uint8Array([1, 0, 2]), { status: 200 }));
    await user.click(await screen.findByRole("button", { name: "Preview README.md" }));
    expect((await screen.findByRole("alert")).textContent).toContain("This file isn't readable text");
    await user.click(screen.getByRole("button", { name: "Back to archive" }));
    expect(screen.getByRole("table")).toBeTruthy();
  });

  it("warns when the server cut the listing short and offers the whole archive", async () => {
    const l = sample();
    const { user, onDownload } = show({ ...l, truncated: true, total_entries: 20000 });
    const banner = await screen.findByText(/Showing the first 7 of 20,000 entries/);
    await user.click(within(banner.closest(".tgd-banner") as HTMLElement).getByRole("button", { name: "Download" }));
    expect(onDownload).toHaveBeenCalledOnce();
  });

  it("explains a damaged archive and still lets the file be downloaded", async () => {
    const { user, onDownload } = show(null);
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("This archive can't be read");
    expect(screen.queryByRole("table")).toBeNull();
    expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
    await user.click(within(alert).getByRole("button", { name: "Download" }));
    expect(onDownload).toHaveBeenCalledOnce();
  });

  it("tells apart a locked drive, an ended session and a network failure", async () => {
    for (const [status, code, text] of [
      [423, "key_locked", "Encrypted files are locked"],
      [401, "unauthorized", "Your session may have ended"],
      [502, "internal", "Check your connection"],
    ] as const) {
      handler = () => apiError(status, code);
      const { unmount } = render(<ArchivePreview node={node} topbar={null} onDownload={() => undefined} />);
      expect((await screen.findByRole("alert")).textContent).toContain(text);
      expect(!!screen.queryByRole("button", { name: "Retry" })).toBe(status === 502);
      unmount();
    }
  });

  it("retries a failed listing", async () => {
    let calls = 0;
    handler = () => (calls++ ? json(sample()) : apiError(502, "internal"));
    const user = userEvent.setup();
    render(<ArchivePreview node={node} topbar={null} onDownload={() => undefined} />);
    await user.click(await screen.findByRole("button", { name: "Retry" }));
    expect(await screen.findByRole("table")).toBeTruthy();
  });
});
