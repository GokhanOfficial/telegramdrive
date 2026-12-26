// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { DriveNode } from "@/api/types";
import i18n from "@/i18n";
import { resumePosition, savePosition } from "./playback";
import { useMediaPreview } from "./useMediaPreview";

// A stand-in for ArtPlayer: real DOM nodes where the component touches them,
// and recorded calls everywhere else.
const players = vi.hoisted(() => [] as FakePlayerShape[]);

interface FakePlayerShape {
  option: Record<string, unknown> & { url: string };
  video: HTMLVideoElement;
  template: { $player: HTMLElement };
  controls: Record<string, { name: string; html: string; click: () => void }>;
  settings: Map<string, { selector: { html: string; track: string }[]; onSelect: (item: unknown) => unknown }>;
  urls: string[];
  seeks: number[];
  isDestroy: boolean;
  currentTime: number;
  duration: number;
  emit: (name: string) => void;
}

vi.mock("artplayer", () => {
  class FakePlayer {
    option;
    video = document.createElement("video");
    template;
    controls: Record<string, unknown> & { add: (c: { name: string }) => void; remove: (n: string) => void };
    settings = new Map<string, unknown>();
    setting;
    subtitle = { show: false, switch: vi.fn(async () => "") };
    notice = { show: "" };
    urls: string[] = [];
    seeks: number[] = [];
    handlers = new Map<string, (() => void)[]>();
    isDestroy = false;
    currentTime = 0;
    duration = 600;
    volume = 1;
    muted = false;
    fullscreen = false;
    playing = true;
    toggle = vi.fn();

    constructor(option: { container: HTMLElement; url: string }) {
      this.option = option;
      const $player = document.createElement("div");
      $player.className = "art-video-player";
      const bar = document.createElement("div");
      bar.className = "art-controls";
      $player.append(this.video, bar);
      option.container.appendChild($player);
      this.template = { $player };
      const controls = {
        add: (c: { name: string; html: string; click: () => void }) => {
          this.controls[c.name] = c;
        },
        remove: (name: string) => {
          delete this.controls[name];
        },
      };
      this.controls = Object.defineProperties({}, {
        add: { value: controls.add },
        remove: { value: controls.remove },
      }) as FakePlayer["controls"];
      this.setting = {
        show: false,
        add: (s: { name: string }) => void this.settings.set(s.name, s),
        remove: (name: string) => void this.settings.delete(name),
        find: (name: string) => this.settings.get(name),
      };
      players.push(this as unknown as FakePlayerShape);
    }
    set url(value: string) {
      this.urls.push(value);
    }
    set forward(s: number) {
      this.seeks.push(s);
    }
    set backward(s: number) {
      this.seeks.push(-s);
    }
    on(name: string, fn: () => void) {
      this.handlers.set(name, [...(this.handlers.get(name) ?? []), fn]);
    }
    emit(name: string) {
      this.handlers.get(name)?.forEach((fn) => fn());
    }
    destroy() {
      this.isDestroy = true;
      this.template.$player.remove();
    }
  }
  return { default: FakePlayer };
});

await i18n.changeLanguage("en");

const MiB = 1024 * 1024;

const file = (id: string, name: string, extra: Partial<DriveNode> = {}): DriveNode => ({
  id,
  uid: `uid-${id}`,
  parent_id: "0",
  name,
  kind: "file",
  size: MiB,
  mime: "application/octet-stream",
  encrypted: false,
  status: "stored",
  part_count: 1,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
  ...extra,
});

const photos = [
  file("1", "a.jpg"),
  file("2", "notes.rar"),
  file("3", "b.png"),
  file("4", "huge.png", { size: 40 * MiB }),
];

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

async function openPreview(items: DriveNode[], name: string) {
  const user = userEvent.setup();
  render(
    <MemoryRouter initialEntries={["/files"]}>
      <Listing items={items} />
    </MemoryRouter>,
  );
  await user.click(screen.getByRole("button", { name: `open ${name}` }));
  await screen.findByRole("dialog");
  return user;
}

const picture = (name: string) => screen.getByRole("img", { name }) as HTMLImageElement;

const preloaded: string[] = [];
const downloaded: string[] = [];
/** The off-screen images of the preloader; jsdom never finishes loading them. */
const fetching: HTMLImageElement[] = [];
const stillFetching = () => fetching.map((i) => i.getAttribute("src")).filter(Boolean);

beforeEach(() => {
  players.length = 0;
  preloaded.length = 0;
  fetching.length = 0;
  downloaded.length = 0;
  localStorage.clear();
  vi.stubGlobal("Image", function () {
    const img = document.createElement("img");
    Object.defineProperty(img, "src", {
      set(v: string) {
        preloaded.push(v);
        img.setAttribute("src", v);
      },
    });
    fetching.push(img);
    return img;
  });
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (this: HTMLAnchorElement) {
    downloaded.push(this.getAttribute("href") ?? "");
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("photo lightbox", () => {
  it("steps through previewable files only, with buttons and arrow keys, then closes on Esc", async () => {
    const user = await openPreview(photos, "a.jpg");
    expect(picture("a.jpg").getAttribute("src")).toBe("/api/nodes/1/content?inline=1");
    expect(screen.getByText("1 / 3")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Previous" })).toBeNull();

    await user.keyboard("{ArrowRight}");
    expect(picture("b.png")).toBeTruthy();
    expect(screen.getByText("2 / 3")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "Next" }));
    expect(picture("huge.png")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Next" })).toBeNull();
    await user.keyboard("{ArrowLeft}");
    expect(picture("b.png")).toBeTruthy();

    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("zooms, rotates and resets, and starts the next photo unzoomed", async () => {
    const user = await openPreview(photos, "a.jpg");
    const zoom = () => screen.getByRole("button", { name: "Reset view" }).textContent;
    expect(zoom()).toBe("100%");

    await user.keyboard("+");
    expect(zoom()).toBe("140%");
    await user.click(screen.getByRole("button", { name: "Zoom out" }));
    expect(zoom()).toBe("100%");
    fireEvent.doubleClick(screen.getByTestId("photo-stage"));
    expect(zoom()).toBe("200%");
    fireEvent.wheel(screen.getByTestId("photo-stage"), { deltaY: -200 });
    expect(Number.parseInt(zoom()!, 10)).toBeGreaterThan(200);
    await user.keyboard("0");
    expect(zoom()).toBe("100%");

    await user.keyboard("r");
    expect(picture("a.jpg").style.transform).toContain("rotate(90deg)");
    await user.keyboard("+{ArrowRight}");
    expect(zoom()).toBe("100%");
    expect(picture("b.png").style.transform).toContain("rotate(0deg)");
  });

  it("preloads neighbours only after the photo arrived and only up to 10 MiB", async () => {
    const user = await openPreview(photos, "a.jpg");
    await user.keyboard("{ArrowRight}");
    expect(preloaded).toEqual([]);
    fireEvent.load(picture("b.png"));
    // The previous photo (1 MiB) is fetched ahead, the 40 MiB next one is not.
    expect(preloaded).toEqual(["/api/nodes/1/content?inline=1"]);
  });

  it("cancels neighbours that are still downloading once they are left behind", async () => {
    const url = (id: string) => `/api/nodes/${id}/content?inline=1`;
    const user = await openPreview([file("1", "a.jpg"), file("2", "b.jpg"), file("3", "c.jpg")], "b.jpg");
    fireEvent.load(picture("b.jpg"));
    expect(stillFetching()).toEqual([url("3"), url("1")]);

    // c is two steps away now and goes; a, now on screen, is left to finish.
    await user.keyboard("{ArrowLeft}");
    expect(stillFetching()).toEqual([url("1")]);
    fireEvent.load(picture("a.jpg"));
    expect(stillFetching()).toEqual([url("1"), url("2")]);

    // Moving on to the one being fetched keeps that download, closing ends it.
    await user.keyboard("{ArrowRight}");
    expect(picture("b.jpg").getAttribute("src")).toBe(url("2"));
    expect(stillFetching()).toEqual([url("2")]);
    await user.keyboard("{Escape}");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(stillFetching()).toEqual([]);
  });

  it("cancels B's preload on rapid A→B→C while C is still loading", async () => {
    const url = (id: string) => `/api/nodes/${id}/content?inline=1`;
    const user = await openPreview([file("1", "a.jpg"), file("2", "b.jpg"), file("3", "c.jpg")], "a.jpg");
    fireEvent.load(picture("a.jpg"));
    expect(stillFetching()).toEqual([url("2")]);

    // Move to B (still downloading B), then immediately to C before B loads.
    await user.keyboard("{ArrowRight}");
    expect(stillFetching()).toEqual([url("2")]);
    await user.keyboard("{ArrowRight}");
    expect(picture("c.jpg").getAttribute("src")).toBe(url("3"));
    // B must not keep downloading and competing with C while C is loading.
    expect(stillFetching()).toEqual([]);

    // Once C loads, its neighbour B may be preloaded again.
    fireEvent.load(picture("c.jpg"));
    expect(stillFetching()).toEqual([url("2")]);
  });

  it("ignores a delayed failure probe after reopening a photo that now loads", async () => {
    let resolveProbe!: (res: Response) => void;
    vi.stubGlobal(
      "fetch",
      vi.fn(
        () =>
          new Promise<Response>((r) => {
            resolveProbe = r;
          }),
      ),
    );
    const user = await openPreview([file("1", "a.jpg"), file("2", "b.jpg")], "a.jpg");
    // Photo A fails and starts a slow HEAD probe.
    fireEvent.error(picture("a.jpg"));
    // Navigate A -> B -> A and load A cleanly before the old probe finishes.
    await user.keyboard("{ArrowRight}");
    expect(picture("b.jpg")).toBeTruthy();
    await user.keyboard("{ArrowLeft}");
    fireEvent.load(picture("a.jpg"));
    // Now the stale probe from the earlier attempt settles.
    await act(async () => {
      resolveProbe(new Response(null, { status: 423 }));
      await Promise.resolve();
    });
    expect(screen.queryByRole("alert")).toBeNull();
    expect(picture("a.jpg")).toBeTruthy();
  });

  it("offers a download when the browser can't decode the image", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(null, { status: 200 })));
    const user = await openPreview(photos, "a.jpg");
    fireEvent.error(picture("a.jpg"));
    expect(await screen.findByRole("alert")).toHaveProperty(
      "textContent",
      expect.stringContaining("This image format can't be shown in your browser"),
    );
    await user.click(screen.getAllByRole("button", { name: "Download" })[1]!);
    expect(downloaded).toEqual(["/api/nodes/1/content"]);
  });

  it("says the drive is locked instead of blaming the format", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(null, { status: 423 })));
    await openPreview(photos, "a.jpg");
    fireEvent.error(picture("a.jpg"));
    expect((await screen.findByRole("alert")).textContent).toContain("Encrypted files are locked");
  });
});

describe("video preview", () => {
  const videos = [
    file("10", "one.mp4"),
    file("11", "two.mkv"),
    file("13", "pic.jpg"),
    // Subtitles are readable as text too, so they count as previewable.
    file("12", "one.srt", { size: 100 }),
  ];

  async function openVideo(items = videos, name = "one.mp4") {
    const user = await openPreview(items, name);
    await waitFor(() => expect(players).toHaveLength(1));
    await waitFor(() => expect(players[0]!.controls["media-next"]).toBeTruthy());
    return { user, player: players[0]! };
  }

  it("creates the player with the cinema options and its own controls", async () => {
    const { player } = await openVideo();
    expect(player.option).toMatchObject({
      url: "/api/nodes/10/content?inline=1",
      autoplay: true,
      playsInline: true,
      hotkey: true,
      fullscreen: true,
      fullscreenWeb: false,
      gesture: false,
      fastForward: false,
      autoPlayback: false,
      lang: "en",
    });
    expect(Object.keys(player.controls).sort()).toEqual(["media-next", "seek-back", "seek-forward", "subtitles"]);
    // The title bar lives inside the player root, so fullscreen keeps it.
    expect(player.template.$player.querySelector(".tgd-topbar")).toBeTruthy();
  });

  it("keeps arrow keys for seeking, and switches videos inside the same player", async () => {
    const { user, player } = await openVideo();
    await user.keyboard("{ArrowRight}{ArrowLeft}");
    expect(player.seeks).toEqual([5, -5]);
    expect(screen.getByText("1 / 4")).toBeTruthy();

    act(() => player.controls["media-next"]!.click());
    await waitFor(() => expect(player.urls).toEqual(["/api/nodes/11/content?inline=1"]));
    expect(players).toHaveLength(1);
    expect(screen.getByText("2 / 4")).toBeTruthy();
    // two.mkv has no sidecar file.
    await waitFor(() => expect(player.controls.subtitles).toBeUndefined());

    await user.keyboard("{PageDown}");
    expect(await screen.findByRole("img", { name: "pic.jpg" })).toBeTruthy();
    expect(player.isDestroy).toBe(true);
  });

  it("shows the codec fallback with a download when playback fails", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(null, { status: 200 })));
    const { user, player } = await openVideo();
    Object.defineProperty(player.video, "error", { configurable: true, value: { code: 4 } });
    act(() => player.emit("video:error"));
    expect((await screen.findByRole("alert")).textContent).toContain(
      "This video format or codec can't be played in your browser",
    );
    await user.click(screen.getByRole("button", { name: "Next" }));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
  });

  it("escapes file names in the subtitle menu", async () => {
    const name = '<img src=x onerror="boom">';
    const { player } = await openVideo(
      [file("20", `${name}.mp4`), file("21", `${name}.vtt`), file("22", "z.mp4")],
      `${name}.mp4`,
    );
    await waitFor(() => expect(player.settings.get("sidecar")).toBeTruthy());
    const entries = player.settings.get("sidecar")!.selector.map((s) => s.html);
    expect(entries).toHaveLength(2);
    expect(entries[1]).not.toContain("<img");
  });

  it("resumes long videos where they were left, and lets the viewer start over", async () => {
    savePosition("uid-10", 300, 600);
    const { user, player } = await openVideo();
    act(() => player.emit("video:loadedmetadata"));
    expect(player.currentTime).toBe(300);
    await user.click(await screen.findByRole("button", { name: "Start over" }));
    expect(player.currentTime).toBe(0);
    expect(resumePosition("uid-10", 600)).toBeNull();
  });

  it("remembers the position on close and forgets watched or short videos", async () => {
    const { user, player } = await openVideo();
    player.currentTime = 200;
    await user.keyboard("{Escape}");
    await waitFor(() => expect(player.isDestroy).toBe(true));
    expect(resumePosition("uid-10", 600)).toBe(200);

    savePosition("uid-10", 590, 600);
    expect(resumePosition("uid-10", 600)).toBeNull();
    savePosition("short", 60, 100);
    expect(resumePosition("short", 100)).toBeNull();
  });

  it("keeps playing a video navigated to via Next when a list refresh pushes it off the page", async () => {
    const page1 = [file("199", "clip-199.mp4"), file("200", "clip-200.mp4")];
    const refreshed = [file("201", "new-upload.mp4"), file("199", "clip-199.mp4")];
    const user = userEvent.setup();
    const { rerender } = render(
      <MemoryRouter initialEntries={["/search?q=clip"]}>
        <Listing items={page1} />
      </MemoryRouter>,
    );
    await user.click(screen.getByRole("button", { name: "open clip-199.mp4" }));
    await waitFor(() => expect(players).toHaveLength(1));
    await waitFor(() => expect(players[0]!.controls["media-next"]).toBeTruthy());

    // Step to video 200 of 200 via Next.
    act(() => players[0]!.controls["media-next"]!.click());
    await waitFor(() => expect(players[0]!.urls).toEqual(["/api/nodes/200/content?inline=1"]));
    expect(screen.getByText("2 / 2")).toBeTruthy();

    // A matching upload refreshes the page and pushes video 200 off the list.
    rerender(
      <MemoryRouter initialEntries={["/search?q=clip"]}>
        <Listing items={refreshed} />
      </MemoryRouter>,
    );
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(players).toHaveLength(1);
    expect(players[0]!.isDestroy).toBe(false);
    expect(screen.getByText("clip-200.mp4")).toBeTruthy();
  });
});
