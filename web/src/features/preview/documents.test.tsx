// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { DriveNode } from "@/api/types";
import i18n from "@/i18n";
import { resumePdfPage, resumePosition, savePdfPage, savePosition } from "./playback";
import { TEXT_LIMIT } from "./text";
import { useMediaPreview } from "./useMediaPreview";

// pdf.js needs a real canvas and worker; stand in for the library itself so the
// component and its engine options are what's under test.
const pdf = vi.hoisted(() => ({
  options: [] as Record<string, unknown>[],
  rendered: [] as number[],
  destroyed: 0,
  pages: 12,
  password: "",
  error: null as null | { name: string; status?: number },
}));

vi.mock("pdfjs-dist/legacy/build/pdf.mjs", () => ({
  GlobalWorkerOptions: { workerSrc: "" },
  getDocument: (options: Record<string, unknown>) => {
    pdf.options.push(options);
    const document = {
      numPages: pdf.pages,
      getPage: async (n: number) => ({
        rotate: 0,
        cleanup: () => undefined,
        getViewport: ({ scale, rotation }: { scale: number; rotation: number }) =>
          rotation % 180 ? { width: 800 * scale, height: 600 * scale } : { width: 600 * scale, height: 800 * scale },
        render: () => {
          pdf.rendered.push(n);
          return { promise: Promise.resolve(), cancel: () => undefined };
        },
      }),
    };
    let done: (value: unknown) => void;
    const task = {
      onPassword: null as null | ((update: (p: string) => void, reason: number) => void),
      promise: new Promise((resolve, reject) => {
        done = resolve;
        // The real library answers from its worker, after the caller has
        // attached its handlers.
        setTimeout(() => {
          if (pdf.error) reject(pdf.error);
          else if (!pdf.password) resolve(document);
          else {
            const ask = (reason: number) =>
              task.onPassword?.((typed) => (typed === pdf.password ? done(document) : ask(2)), reason);
            ask(1);
          }
        });
      }),
      destroy: async () => void pdf.destroyed++,
    };
    return task;
  },
}));

await i18n.changeLanguage("en");

const file = (id: string, name: string, size = 100): DriveNode => ({
  id,
  uid: `uid-${id}`,
  parent_id: "0",
  name,
  kind: "file",
  size,
  mime: "application/octet-stream",
  encrypted: false,
  status: "stored",
  part_count: 1,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
});

function Listing({ items }: { items: DriveNode[] }) {
  const preview = useMediaPreview({ items });
  return (
    <>
      {items.map((n) => (
        <button key={n.id} type="button" onClick={() => preview.open(n)}>
          open {n.name}
        </button>
      ))}
      {preview.element}
    </>
  );
}

async function open(items: DriveNode[], name = items[0]!.name) {
  const user = userEvent.setup();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter initialEntries={["/files"]}>
        <Listing items={items} />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  await user.click(screen.getByRole("button", { name: `open ${name}` }));
  await screen.findByRole("dialog", undefined, { timeout: 5000 });
  return user;
}

const requests: { url: string; range: string | null }[] = [];

function serve(body: BodyInit | null, init: ResponseInit = {}) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, options?: RequestInit) => {
      requests.push({ url, range: (options?.headers as Record<string, string> | undefined)?.Range ?? null });
      return new Response(body, init);
    }),
  );
}

const reader = (name: string) => screen.findByRole("region", { name });

beforeEach(() => {
  requests.length = 0;
  Object.assign(pdf, { rendered: [], options: [], destroyed: 0, pages: 12, password: "", error: null });
  localStorage.clear();
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("text preview", () => {
  it("asks for at most 2 MiB and says when the file is longer", async () => {
    serve("x".repeat(TEXT_LIMIT), { status: 206, headers: { "Content-Range": `bytes 0-${TEXT_LIMIT - 1}/${3 * TEXT_LIMIT}` } });
    await open([file("1", "big.log", 3 * TEXT_LIMIT)]);
    await reader("big.log");
    expect(requests).toEqual([{ url: "/api/nodes/1/content?inline=1", range: "bytes=0-2097151" }]);
    expect(screen.getByText(/Showing the first 2 MB of 6 MB/)).toBeTruthy();
  });

  it("stops reading at the cap when the server ignores the Range", async () => {
    serve("y".repeat(TEXT_LIMIT + 10));
    await open([file("1", "big.txt", 0)]);
    expect((await reader("big.txt")).textContent).toHaveLength(TEXT_LIMIT);
    expect(screen.getByText(/Showing the first 2 MB/)).toBeTruthy();
  });

  it.each([416, 200])("shows an empty file as empty (HTTP %i)", async (status) => {
    serve(status === 416 ? "range not satisfiable" : "", { status });
    await open([file("1", "empty.txt", 0)]);
    expect((await reader("empty.txt")).textContent).toBe("This file is empty.");
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("decodes legacy Turkish text", async () => {
    serve(new Uint8Array([0x49, 0xfe, 0xfd, 0x6b]));
    await open([file("1", "tr.txt", 4)]);
    expect((await reader("tr.txt")).textContent).toBe("Işık");
  });

  it("pretty-prints JSON, copies what is shown and switches to the source", async () => {
    serve('{"a":[1,2]}');
    const user = await open([file("1", "a.json")]);
    const copied: string[] = [];
    vi.stubGlobal("isSecureContext", true);
    vi.spyOn(navigator.clipboard, "writeText").mockImplementation(async (v) => void copied.push(v));
    const region = await reader("a.json");
    expect(region.querySelectorAll(".tgd-line")).toHaveLength(6);
    await user.click(screen.getByRole("button", { name: "Copy" }));
    expect(copied).toEqual(['{\n  "a": [\n    1,\n    2\n  ]\n}']);
    expect(await screen.findByRole("button", { name: "Copied" })).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Raw" }));
    expect(region.querySelectorAll(".tgd-line")).toHaveLength(1);
    await user.click(screen.getByRole("button", { name: "Line numbers" }));
    expect(region.querySelector("pre")!.textContent).toBe('{"a":[1,2]}');
  });

  it("keeps invalid JSON raw, without a Pretty toggle", async () => {
    serve("{nope");
    await open([file("1", "bad.json")]);
    expect((await reader("bad.json")).textContent).toBe("{nope");
    expect(screen.queryByRole("button", { name: "Pretty" })).toBeNull();
  });

  it("shows CSV as a table", async () => {
    serve('name,note\n"Doe, Jane","<b>x</b>"\n');
    const user = await open([file("1", "a.csv")]);
    const table = within(await reader("a.csv")).getByRole("table");
    expect(within(table).getAllByRole("columnheader").map((c) => c.textContent)).toEqual(["name", "note"]);
    expect(within(table).getByRole("cell", { name: "Doe, Jane" })).toBeTruthy();
    expect(table.querySelector("b")).toBeNull();
    await user.click(screen.getByRole("button", { name: "Raw" }));
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("renders Markdown without ever executing HTML or unsafe links", async () => {
    serve(
      [
        "# Title **bold** and snake_case_name",
        '<img src=x onerror="boom()"> <script>boom()</script>',
        "[ok](https://example.com/a_b) [bad](javascript:boom()) [data](data:text/html,x) ![pic](https://example.com/p.png)",
        "",
        "- one",
        "- two with `code <i>`",
        "",
        "```js",
        "<script>boom()</script>",
        "```",
        "> quoted",
        "",
        "| h |",
        "|---|",
        "| v |",
      ].join("\n"),
    );
    await open([file("1", "a.md")]);
    const region = await reader("a.md");
    expect(region.querySelector("script,img,i,iframe")).toBeNull();
    expect(region.textContent).toContain('<img src=x onerror="boom()">');
    expect(region.querySelector("h1")!.textContent).toBe("Title bold and snake_case_name");
    expect(region.querySelector("h1 strong")!.textContent).toBe("bold");
    expect(region.querySelector("em")).toBeNull();
    expect([...region.querySelectorAll("a")].map((a) => a.getAttribute("href"))).toEqual([
      "https://example.com/a_b",
      "https://example.com/p.png",
    ]);
    expect(region.querySelector("a")!.getAttribute("rel")).toBe("noopener noreferrer");
    expect(region.querySelectorAll("li")).toHaveLength(2);
    expect(region.querySelector("pre code")!.textContent).toBe("<script>boom()</script>");
    expect(region.querySelector("blockquote")!.textContent).toBe("quoted");
    expect(region.querySelector("td")!.textContent).toBe("v");
  });

  it.each([
    [423, "Encrypted files are locked"],
    [401, "Your session may have ended"],
  ])("explains HTTP %i", async (status, message) => {
    serve("no", { status });
    await open([file("1", "a.txt")]);
    expect((await screen.findByRole("alert")).textContent).toContain(message);
  });

  it("offers a download for binary data behind a text extension", async () => {
    serve(new Uint8Array([0x47, 0, 0, 1]));
    await open([file("1", "movie.ts")]);
    expect((await screen.findByRole("alert")).textContent).toContain("This file isn't readable text");
  });

  it("leaves Page keys to scrolling, and moves between files from the header", async () => {
    serve("hello");
    const user = await open([file("1", "a.txt"), file("2", "b.txt")]);
    await reader("a.txt");
    await user.keyboard("{PageDown}{ArrowRight}");
    expect(screen.getByText("1 / 2")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Next file" }));
    await reader("b.txt");
    await user.keyboard("{Shift>}P{/Shift}");
    await reader("a.txt");
  });
});

describe("audio preview", () => {
  const tracks = [file("1", "talk.mp3"), file("2", "song.flac")];

  beforeEach(() => {
    // jsdom has no media engine.
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => undefined);
    vi.spyOn(HTMLMediaElement.prototype, "play").mockImplementation(async () => undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => undefined);
  });

  function media(duration: number) {
    const el = document.querySelector("audio")!;
    Object.defineProperty(el, "duration", { configurable: true, value: duration });
    fireEvent.loadedMetadata(el);
    return el;
  }

  it("plays the inline URL, seeks with arrows and changes speed", async () => {
    const user = await open(tracks);
    const el = media(100);
    expect(el.getAttribute("src")).toBe("/api/nodes/1/content?inline=1");
    await user.keyboard("{ArrowRight}{ArrowRight}{ArrowLeft}");
    expect(el.currentTime).toBe(5);
    await user.click(screen.getByRole("button", { name: "Forward 10 seconds" }));
    expect(el.currentTime).toBe(15);
    await user.click(screen.getByRole("button", { name: "1.5×" }));
    expect(el.playbackRate).toBe(1.5);
    await user.keyboard("m");
    expect(el.muted).toBe(true);
    // Arrows seek; the next track is a button (or Page Down) away.
    expect(screen.getByText("1 / 2")).toBeTruthy();
    await user.keyboard("{PageDown}");
    expect(document.querySelector("audio")!.getAttribute("src")).toBe("/api/nodes/2/content?inline=1");
    // Speed and mute carry over; the old track stops downloading.
    expect(document.querySelector("audio")!.playbackRate).toBe(1.5);
    expect(el.getAttribute("src")).toBeNull();
  });

  it("resumes recordings over five minutes, but not shorter ones", async () => {
    savePosition("uid-1", 200, 3600, 300);
    savePosition("uid-2", 100, 250, 300);
    expect(resumePosition("uid-2", 250, 300)).toBeNull();
    const user = await open(tracks);
    const el = media(3600);
    expect(el.currentTime).toBe(200);
    await user.click(await screen.findByRole("button", { name: "Start over" }));
    expect(el.currentTime).toBe(0);
  });

  it("offers a download when the codec is unsupported", async () => {
    serve(null, { status: 200 });
    await open(tracks);
    fireEvent.error(document.querySelector("audio")!);
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("This audio format can't be played");
    expect(within(alert).getByRole("button", { name: "Download" })).toBeTruthy();
  });
});

describe("PDF preview", () => {
  const books = [file("1", "book.pdf"), file("2", "next.pdf")];
  const pageBox = () => screen.findByRole<HTMLInputElement>("textbox", { name: "Page number" }, { timeout: 5000 });
  const lastRendered = (n: number) => waitFor(() => expect(pdf.rendered.at(-1)).toBe(n));

  it("streams by range with local assets only, and turns pages", async () => {
    const user = await open(books);
    const box = await pageBox();
    expect(pdf.options[0]).toMatchObject({
      url: "/api/nodes/1/content?inline=1",
      withCredentials: true,
      disableAutoFetch: true,
      disableStream: true,
      rangeChunkSize: 262144,
      enableXfa: false,
    });
    for (const key of ["cMapUrl", "standardFontDataUrl", "wasmUrl", "iccUrl"]) {
      expect(pdf.options[0]![key], key).toMatch(/^\/assets\/pdfjs-[\d.]+\//);
    }
    await lastRendered(1);

    await user.keyboard("{ArrowRight}{PageDown}");
    await lastRendered(3);
    await user.keyboard("{ArrowLeft}");
    await lastRendered(2);
    expect(screen.getByText("1 / 2")).toBeTruthy();

    await user.clear(box);
    await user.type(box, "99{Enter}");
    await lastRendered(12);
    expect(box.value).toBe("12");
    expect(resumePdfPage("uid-1", 12)).toBe(12);

    await user.click(screen.getByRole("button", { name: "Next file" }));
    await waitFor(() => expect(pdf.options).toHaveLength(2));
    expect(pdf.destroyed).toBe(1);
  });

  it("zooms and rotates", async () => {
    const user = await open(books);
    await pageBox();
    const canvas = () => document.querySelector("canvas")!;
    await user.click(screen.getByRole("button", { name: "Actual size (100%)" }));
    await waitFor(() => expect(canvas().style.width).toBe("800px"));
    await user.keyboard("+");
    await waitFor(() => expect(screen.getByText("110%")).toBeTruthy());
    await user.keyboard("0r");
    await waitFor(() => expect(canvas().style.height).toBe("800px"));
    expect(canvas().style.width).toBe("1066px");
  });

  it("reopens a long PDF where it was left", async () => {
    savePdfPage("uid-1", 7, 12);
    const user = await open(books);
    await lastRendered(7);
    await user.click(await screen.findByRole("button", { name: "Start over" }));
    await lastRendered(1);
    expect(resumePdfPage("uid-1", 12)).toBeNull();
    savePdfPage("short", 2, 3);
    expect(resumePdfPage("short", 3)).toBeNull();
  });

  it("asks for the password and says when it is wrong", async () => {
    pdf.password = "secret";
    const user = await open(books);
    const input = await screen.findByLabelText("PDF password");
    await user.type(input, "guess{Enter}");
    expect((await screen.findByRole("alert")).textContent).toContain("didn't work");
    await user.type(screen.getByLabelText("PDF password"), "secret{Enter}");
    await lastRendered(1);
    expect(screen.queryByLabelText("PDF password")).toBeNull();
  });

  it.each([
    [{ name: "InvalidPDFException" }, "may be damaged"],
    [{ name: "ResponseException", status: 423 }, "Encrypted files are locked"],
    [{ name: "ResponseException", status: 401 }, "Your session may have ended"],
  ])("explains why it can't open (%o)", async (error, message) => {
    pdf.error = error;
    await open(books);
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain(message);
    expect(within(alert).getByRole("button", { name: "Download" })).toBeTruthy();
    await act(async () => undefined);
  });
});
