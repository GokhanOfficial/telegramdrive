// @vitest-environment jsdom
// Runs the real ArtPlayer: it validates options and control definitions at
// runtime, which the mocked tests next door cannot catch.
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { createRef } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { DriveNode } from "@/api/types";
import i18n from "@/i18n";
import VideoPreview, { type VideoHandle } from "./VideoPreview";

const node = (id: string, name: string): DriveNode => ({
  id,
  uid: `uid-${id}`,
  parent_id: "0",
  name,
  kind: "file",
  size: 1,
  mime: "video/mp4",
  encrypted: false,
  status: "stored",
  part_count: 1,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("ArtPlayer wiring", () => {
  it.each(["en", "tr"])("builds, switches and tears down the real player (%s)", async (language) => {
    // jsdom has no media engine.
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => undefined);
    vi.spyOn(HTMLMediaElement.prototype, "play").mockImplementation(async () => undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => undefined);
    URL.revokeObjectURL ??= () => undefined;
    const errors = vi.spyOn(console, "error");
    await i18n.changeLanguage(language);
    const handle = createRef<VideoHandle | null>();
    const view = (n: DriveNode) => (
      <VideoPreview
        node={n}
        src={`/api/nodes/${n.id}/content?inline=1`}
        subtitles={[{ id: "9", name: "a.srt", url: "/api/nodes/9/content?inline=1", type: "srt" }]}
        topbar={<header className="tgd-topbar" />}
        onNext={() => undefined}
        onMeta={() => undefined}
        onDownload={() => undefined}
        handle={handle}
      />
    );
    const { container, rerender, unmount } = render(view(node("1", "a.mp4")));
    await waitFor(() => expect(container.querySelector(".art-control-subtitles")).toBeTruthy(), { timeout: 4000 });

    const root = container.querySelector<HTMLElement>(".art-video-player.tgd-art")!;
    for (const name of ["seek-back", "seek-forward", "media-next", "setting", "fullscreen"]) {
      expect(root.querySelector(`.art-control-${name}`), name).toBeTruthy();
    }
    expect(root.querySelector(".art-control-media-previous")).toBeNull();
    expect(root.querySelector(".art-control-fullscreen")!.getAttribute("role")).toBe("button");
    expect(root.querySelector(".tgd-host .tgd-topbar")).toBeTruthy();
    expect(root.textContent).toContain(language === "tr" ? "Oynatma Hızı" : "Play Speed");
    expect(handle.current!.closeOverlay()).toBe(false);

    rerender(view(node("2", "b.mp4")));
    await waitFor(() => expect(root.querySelector("video")!.getAttribute("src")).toBe("/api/nodes/2/content?inline=1"));

    await act(async () => unmount());
    expect(document.querySelector(".art-video-player")).toBeNull();
    expect(errors).not.toHaveBeenCalled();
  });
});
