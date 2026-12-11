import type Artplayer from "artplayer";
import { Pause, Play, RotateCcw, RotateCw } from "lucide-react";
import { useCallback, useEffect, useRef, useState, type ReactNode, type RefObject } from "react";
import { createPortal } from "react-dom";
import { useTranslation } from "react-i18next";
import type { DriveNode } from "@/api/types";
import { formatDuration } from "@/lib/format";
import { keepKeys } from "./keys";
import { probeFailure, type LoadProblem, type SubtitleSource } from "./media";
import { CinemaButton, PreviewFailure, SideArrows } from "./parts";
import { clearPosition, resumePosition, sanitizeVtt, savePosition, subtitleEncoding } from "./playback";
import { PLAYER_ICONS, controlButton, escapeHtml } from "./playerIcons";

/** What the surrounding dialog needs from the player. */
export interface VideoHandle {
  /** Closes an open player menu. False when there was nothing to close. */
  closeOverlay: () => boolean;
}

type Problem = LoadProblem | "player";
type Zone = "left" | "center" | "right";

const BUILT_IN_CONTROLS =
  ".art-icon-play, .art-icon-pause, .art-icon-volume, .art-icon-volumeClose, .art-control-setting, .art-control-pip, .art-control-fullscreen";
const IGNORE_TOUCH = ".art-bottom, .art-settings, .art-contextmenus, .tgd-topbar, .tgd-failure, button, input";
const TAP_MS = 320;
const SAVE_EVERY_MS = 5000;
const NETWORK_RETRIES = 2;

function addControl(art: Artplayer, control: Parameters<Artplayer["controls"]["add"]>[0] & { name: string }) {
  removeControl(art, control.name);
  art.controls?.add?.(control);
}

function removeControl(art: Artplayer, name: string) {
  if (art.controls && name in art.controls) art.controls.remove?.(name);
}

/**
 * ArtPlayer driving one `<video>` for as long as the preview stays on videos,
 * so moving to the next one keeps volume, speed and fullscreen.
 */
export default function VideoPreview({
  node,
  src,
  subtitles,
  topbar,
  onPrev,
  onNext,
  onMeta,
  onDownload,
  handle,
}: {
  node: DriveNode;
  src: string;
  subtitles: SubtitleSource[];
  topbar: ReactNode;
  onPrev?: () => void;
  onNext?: () => void;
  onMeta: (id: string, width: number, height: number) => void;
  onDownload: () => void;
  handle: RefObject<VideoHandle | null>;
}) {
  const { t, i18n } = useTranslation();
  const language = i18n.language.startsWith("tr") ? "tr" : "en";
  const surfaceRef = useRef<HTMLDivElement>(null);
  const containerRef = useRef<HTMLDivElement>(null);
  const artRef = useRef<Artplayer | null>(null);
  /** The file the player currently holds, which lags `node` during a switch. */
  const loadedRef = useRef({ id: node.id, uid: node.uid, src, resumed: false });
  const latest = useRef({ node, src, onPrev, onNext, onMeta, t });
  latest.current = { node, src, onPrev, onNext, onMeta, t };

  const [art, setArt] = useState<Artplayer | null>(null);
  /** Inside ArtPlayer's root, so React overlays stay visible in fullscreen. */
  const [host, setHost] = useState<HTMLElement | null>(null);
  const [failure, setFailure] = useState<{ id: string; problem: Problem } | null>(null);
  const [silentPicture, setSilentPicture] = useState<string | null>(null);
  const [resumed, setResumed] = useState<{ id: string; at: number } | null>(null);
  const [subtitle, setSubtitle] = useState<{ id: string; track: string }>({ id: node.id, track: "" });
  const [ripple, setRipple] = useState<{ key: number; zone: Zone; seconds: number; playing: boolean } | null>(null);
  const [reload, setReload] = useState(0);

  const problem = failure?.id === node.id ? failure.problem : null;
  const track = subtitle.id === node.id ? subtitle.track : "";

  // ---- player lifecycle -----------------------------------------------------

  useEffect(() => {
    const container = containerRef.current;
    if (!container) return;
    let cancelled = false;
    let instance: Artplayer | null = null;
    let savedAt = 0;
    let retries = 0;

    const save = () => {
      if (instance) savePosition(loadedRef.current.uid, instance.currentTime, instance.duration);
    };

    void (async () => {
      let Player: typeof Artplayer;
      let dictionary: Record<string, string> | null = null;
      try {
        const [core, tr] = await Promise.all([
          import("artplayer"),
          language === "tr" ? import("artplayer/i18n/tr") : null,
        ]);
        Player = core.default;
        dictionary = (tr?.default as Record<string, string> | undefined) ?? null;
      } catch {
        if (!cancelled) setFailure({ id: latest.current.node.id, problem: "player" });
        return;
      }
      if (cancelled) return;

      Player.MOBILE_DBCLICK_PLAY = false; // replaced by the three-zone double tap
      Player.LOG_VERSION = false;
      Player.RECONNECT_TIME_MAX = 0; // retries are handled below, per error kind
      Player.SETTING_ITEM_HEIGHT = 44;
      Player.SETTING_WIDTH = 280;
      Player.SETTING_ITEM_WIDTH = 230;

      const current = latest.current;
      loadedRef.current = { id: current.node.id, uid: current.node.uid, src: current.src, resumed: false };
      const player = new Player({
        container,
        url: current.src,
        autoplay: true,
        playsInline: true,
        setting: true,
        playbackRate: true,
        aspectRatio: true,
        pip: true,
        fullscreen: true,
        fullscreenWeb: false, // the dialog already fills the viewport
        miniProgressBar: true,
        hotkey: true,
        mutex: true,
        backdrop: true,
        gesture: false,
        fastForward: false,
        autoPlayback: false,
        theme: "#7ea2f5",
        icons: {
          loading: PLAYER_ICONS.loading,
          state: PLAYER_ICONS.state,
          play: PLAYER_ICONS.play,
          pause: PLAYER_ICONS.pause,
          volume: PLAYER_ICONS.volume,
          volumeClose: PLAYER_ICONS.volumeClose,
          setting: PLAYER_ICONS.setting,
          pip: PLAYER_ICONS.pip,
          fullscreenOn: PLAYER_ICONS.fullscreenOn,
          fullscreenOff: PLAYER_ICONS.fullscreenOff,
        },
        lang: language,
        ...(dictionary ? { i18n: { tr: dictionary } } : null),
        moreVideoAttr: { playsInline: true, preload: "metadata" },
        subtitle: { url: "", type: "vtt", escape: true, onVttLoad: sanitizeVtt },
      });
      instance = player;
      artRef.current = player;

      const root = player.template.$player;
      root.classList.add("tgd-art");
      // ArtPlayer's controls are bare divs: give them the role, the tab stop and
      // the keys of the buttons they look like.
      for (const control of root.querySelectorAll<HTMLElement>(BUILT_IN_CONTROLS)) {
        control.setAttribute("role", "button");
        control.tabIndex = 0;
        control.addEventListener("keydown", (e) => {
          if (e.target !== control || (e.key !== "Enter" && e.key !== " ")) return;
          e.preventDefault();
          e.stopPropagation();
          control.click();
        });
      }
      // Same for our own buttons: Space must press them, not toggle playback.
      root.querySelector(".art-controls")?.addEventListener("keydown", (e) => {
        const key = (e as KeyboardEvent).key;
        if ((e.target as Element).closest("button") && (key === "Enter" || key === " ")) e.stopPropagation();
      });
      player.video.setAttribute("aria-label", current.node.name);
      player.video.setAttribute("playsinline", "");

      const overlay = document.createElement("div");
      overlay.className = "tgd-host";
      root.appendChild(overlay);

      player.on("video:loadedmetadata", () => {
        if (cancelled) return;
        const { id, uid } = loadedRef.current;
        const { videoWidth: w, videoHeight: h } = player.video;
        if (w && h) latest.current.onMeta(id, w, h);
        // Sound without a picture: the video codec (often HEVC) is unsupported.
        else setSilentPicture(id);
        if (loadedRef.current.resumed) return;
        loadedRef.current.resumed = true;
        const at = resumePosition(uid, player.duration);
        if (at !== null) {
          player.currentTime = at;
          setResumed({ id, at });
        }
      });
      player.on("video:playing", () => {
        retries = 0;
      });
      player.on("video:timeupdate", () => {
        if (Date.now() - savedAt < SAVE_EVERY_MS) return;
        savedAt = Date.now();
        save();
      });
      player.on("video:pause", save);
      player.on("video:ended", () => clearPosition(loadedRef.current.uid));
      player.on("video:error", () => {
        if (cancelled) return;
        const { id, src: url } = loadedRef.current;
        const video = player.video;
        // A dropped connection is worth another try from the same spot.
        if (video.error?.code === 2 && retries < NETWORK_RETRIES) {
          retries++;
          const at = video.currentTime;
          video.addEventListener("loadedmetadata", () => (video.currentTime = at), { once: true });
          video.load();
          return;
        }
        const code = video.error?.code;
        void probeFailure(url).then((found) => {
          if (cancelled || loadedRef.current.id !== id) return;
          setFailure({ id, problem: found === "format" && code === 2 ? "network" : found });
        });
      });

      setArt(player);
      setHost(overlay);
    })();

    return () => {
      cancelled = true;
      save();
      artRef.current = null;
      setArt(null);
      setHost(null);
      if (instance && !instance.isDestroy) instance.destroy(true);
    };
  }, [language, reload]);

  // Another video was chosen: swap the source inside the same player.
  useEffect(() => {
    if (!art || art.isDestroy || loadedRef.current.id === node.id) return;
    savePosition(loadedRef.current.uid, art.currentTime, art.duration);
    loadedRef.current = { id: node.id, uid: node.uid, src, resumed: false };
    art.template.$player.classList.remove("art-error");
    if (art.subtitle) art.subtitle.show = false;
    art.video.setAttribute("aria-label", node.name);
    art.url = src;
    setSilentPicture(null);
    setResumed(null);
    setFailure(null);
  }, [art, node.id, node.uid, node.name, src]);

  const retry = useCallback(() => {
    setFailure(null);
    const player = artRef.current;
    if (player && !player.isDestroy) {
      const video = player.video;
      const at = video.currentTime;
      player.template.$player.classList.remove("art-error");
      if (at > 0) video.addEventListener("loadedmetadata", () => (video.currentTime = at), { once: true });
      video.load();
      void video.play()?.catch(() => undefined);
    } else {
      setReload((n) => n + 1);
    }
  }, []);

  // ---- control bar ----------------------------------------------------------

  const hasPrev = Boolean(onPrev);
  const hasNext = Boolean(onNext);

  useEffect(() => {
    if (!art || art.isDestroy) return;
    const label = latest.current.t;
    const seek = (name: string, index: number, text: string, icon: string, by: number) =>
      addControl(art, {
        name,
        position: "left",
        index,
        tooltip: text,
        html: controlButton(text, icon),
        click: () => {
          art.currentTime = Math.max(0, Math.min(art.duration || Infinity, art.currentTime + by));
        },
      });
    seek("seek-back", 12, label("preview.seekBack"), PLAYER_ICONS.back, -10);
    seek("seek-forward", 14, label("preview.seekForward"), PLAYER_ICONS.forward, 10);
  }, [art, language]);

  useEffect(() => {
    if (!art || art.isDestroy) return;
    const label = latest.current.t;
    removeControl(art, "media-previous");
    removeControl(art, "media-next");
    if (hasPrev) {
      addControl(art, {
        name: "media-previous",
        position: "right",
        index: 6,
        tooltip: label("preview.previous"),
        html: controlButton(label("preview.previous"), PLAYER_ICONS.previous),
        click: () => latest.current.onPrev?.(),
      });
    }
    if (hasNext) {
      addControl(art, {
        name: "media-next",
        position: "right",
        index: 8,
        tooltip: label("preview.next"),
        html: controlButton(label("preview.next"), PLAYER_ICONS.next),
        click: () => latest.current.onNext?.(),
      });
    }
  }, [art, language, hasPrev, hasNext]);

  // ---- sidecar subtitles ----------------------------------------------------

  const subtitlesRef = useRef(subtitles);
  subtitlesRef.current = subtitles;
  const subtitleKey = subtitles.map((s) => `${s.id}:${s.name}`).join("|");

  useEffect(() => {
    if (!art || art.isDestroy) return;
    const label = latest.current.t;
    const list = subtitlesRef.current;
    const id = node.id;
    const choose = (next: string) => setSubtitle({ id, track: next });
    if (art.setting?.find?.("sidecar")) art.setting.remove("sidecar");
    removeControl(art, "subtitles");
    if (list.length === 0) return;
    addControl(art, {
      name: "subtitles",
      position: "right",
      index: 12,
      tooltip: label("preview.subtitles"),
      html: controlButton(label("preview.subtitles"), PLAYER_ICONS.subtitles),
      click: () => choose(track ? "" : list[0]!.id),
    });
    art.template.$player.querySelector(".art-control-subtitles .tgd-ctl")?.setAttribute("aria-pressed", String(!!track));
    const off = label("preview.subtitlesOff");
    const active = list.find((s) => s.id === track);
    art.setting?.add?.({
      name: "sidecar",
      html: escapeHtml(label("preview.subtitles")),
      tooltip: escapeHtml(active?.type.toUpperCase() ?? off),
      selector: [
        { html: escapeHtml(off), default: !active, track: "" },
        // Menu entries are HTML and these are user-chosen file names.
        ...list.map((s) => ({ html: escapeHtml(s.name), default: s.id === track, track: s.id })),
      ],
      onSelect(item) {
        const picked = item as unknown as { track: string; html: string };
        choose(picked.track);
        return picked.html;
      },
    });
  }, [art, language, node.id, subtitleKey, track]);

  useEffect(() => {
    if (!art || art.isDestroy || !art.subtitle) return;
    const source = subtitlesRef.current.find((s) => s.id === track);
    if (!source) {
      art.subtitle.show = false;
      return;
    }
    const abort = new AbortController();
    void (async () => {
      try {
        const res = await fetch(source.url, { credentials: "same-origin", signal: abort.signal });
        if (!res.ok) throw new Error(String(res.status));
        const encoding = subtitleEncoding(await res.arrayBuffer(), language);
        if (abort.signal.aborted || art.isDestroy) return;
        await art.subtitle.switch(source.url, { type: source.type, encoding, escape: true, onVttLoad: sanitizeVtt });
        if (!abort.signal.aborted) art.subtitle.show = true;
      } catch {
        if (!abort.signal.aborted && !art.isDestroy) art.notice.show = latest.current.t("preview.subtitleFailed");
      }
    })();
    return () => abort.abort();
  }, [art, track, language]);

  // ---- keyboard ---------------------------------------------------------------

  // ArtPlayer's own hotkeys only run after a click inside it. This covers the
  // rest (just opened, focus on the dialog) and skips keys already handled.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const player = artRef.current;
      if (!player || player.isDestroy || e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return;
      const target = e.target as HTMLElement;
      if (target.closest?.("input,textarea,select,[role=tablist]")) return;
      const onButton = !!target.closest?.("button,a,[role=button]");
      const key = e.key.toLowerCase();
      if ((key === " " && !onButton) || key === "k") player.toggle();
      else if (key === "arrowleft") player.backward = 5;
      else if (key === "arrowright") player.forward = 5;
      else if (key === "j") player.backward = 10;
      else if (key === "l") player.forward = 10;
      else if (key === "arrowup") player.volume += 0.1;
      else if (key === "arrowdown") player.volume -= 0.1;
      else if (key === "m") player.muted = !player.muted;
      else if (key === "f") player.fullscreen = !player.fullscreen;
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  useEffect(() => {
    handle.current = {
      closeOverlay: () => {
        const setting = artRef.current?.setting;
        if (!setting?.show) return false;
        setting.show = false;
        return true;
      },
    };
    return () => {
      handle.current = null;
    };
  }, [handle]);

  // ---- touch: double tap left / centre / right ------------------------------

  useEffect(() => {
    const surface = surfaceRef.current;
    if (!surface) return;
    let start: { x: number; y: number; zone: Zone } | null = null;
    let last: { time: number; zone: Zone; run: number } | null = null;

    const onStart = (e: TouchEvent) => {
      start = null;
      const touch = e.touches[0];
      if (e.touches.length !== 1 || !touch || (e.target as Element).closest?.(IGNORE_TOUCH)) return;
      const rect = surface.getBoundingClientRect();
      if (rect.width <= 0) return;
      const at = (touch.clientX - rect.left) / rect.width;
      start = { x: touch.clientX, y: touch.clientY, zone: at < 1 / 3 ? "left" : at > 2 / 3 ? "right" : "center" };
    };
    const onMove = (e: TouchEvent) => {
      const touch = e.touches[0];
      if (start && touch && Math.hypot(touch.clientX - start.x, touch.clientY - start.y) > 10) start = null;
    };
    const onEnd = (e: TouchEvent) => {
      const player = artRef.current;
      if (!start || !player || player.isDestroy) {
        last = null;
        return;
      }
      const { zone } = start;
      start = null;
      const now = Date.now();
      if (!last || last.zone !== zone || now - last.time > TAP_MS) {
        last = { time: now, zone, run: 0 };
        return;
      }
      e.preventDefault();
      // Keeps counting while the taps keep coming: 10, 20, 30…
      const run = last.run + 1;
      last = zone === "center" ? null : { time: now, zone, run };
      if (zone === "center") {
        const playing = !player.playing;
        player.toggle();
        setRipple({ key: now, zone, seconds: 0, playing });
        return;
      }
      if (zone === "left") player.currentTime = Math.max(0, player.currentTime - 10);
      else player.currentTime = Math.min(player.duration || Infinity, player.currentTime + 10);
      setRipple({ key: now, zone, seconds: run * (zone === "left" ? -10 : 10), playing: false });
    };

    surface.addEventListener("touchstart", onStart, { passive: true });
    surface.addEventListener("touchmove", onMove, { passive: true });
    surface.addEventListener("touchend", onEnd, { passive: false });
    return () => {
      surface.removeEventListener("touchstart", onStart);
      surface.removeEventListener("touchmove", onMove);
      surface.removeEventListener("touchend", onEnd);
    };
  }, []);

  useEffect(() => {
    if (!ripple) return;
    const id = window.setTimeout(() => setRipple(null), 650);
    return () => window.clearTimeout(id);
  }, [ripple]);

  useEffect(() => {
    if (!resumed) return;
    const id = window.setTimeout(() => setResumed(null), 7000);
    return () => window.clearTimeout(id);
  }, [resumed]);

  useEffect(() => {
    if (host?.parentElement) host.parentElement.dataset.failed = String(problem !== null);
  }, [host, problem]);

  const failureCard = problem && (
    <>
      <PreviewFailure
        media="video"
        problem={problem === "player" ? "network" : problem}
        onDownload={onDownload}
        onRetry={problem === "network" || problem === "player" ? retry : undefined}
      />
      <SideArrows onPrev={onPrev} onNext={onNext} />
    </>
  );

  const overlays = (
    <>
      {topbar}
      {failureCard}
      {!problem && silentPicture === node.id && (
        <div className="tgd-chip tgd-chip-warn" role="status">
          <span>{t("preview.noPicture")}</span>
          <button type="button" onClick={onDownload} onKeyDown={keepKeys}>
            {t("actions.download")}
          </button>
        </div>
      )}
      {!problem && resumed?.id === node.id && (
        <div className="tgd-chip" role="status">
          <span>{t("preview.resumed", { time: formatDuration(resumed.at) })}</span>
          <CinemaButton
            label={t("common.startOver")}
            className="tgd-chip-action"
            onClick={() => {
              if (artRef.current) artRef.current.currentTime = 0;
              clearPosition(node.uid);
              setResumed(null);
            }}
          >
            {t("common.startOver")}
          </CinemaButton>
        </div>
      )}
      {ripple && (
        <div key={ripple.key} className="tgd-ripple" data-zone={ripple.zone} aria-hidden>
          {ripple.zone === "left" ? <RotateCcw /> : ripple.zone === "right" ? <RotateCw /> : ripple.playing ? <Play /> : <Pause />}
          {ripple.seconds !== 0 && (
            <span>{t("preview.seconds", { value: `${ripple.seconds > 0 ? "+" : ""}${ripple.seconds}` })}</span>
          )}
        </div>
      )}
    </>
  );

  return (
    <div ref={surfaceRef} className="tgd-video" data-testid="video-stage">
      <div ref={containerRef} className="tgd-video-container" />
      {host ? (
        createPortal(overlays, host)
      ) : (
        <div className="tgd-video-pending">
          {topbar}
          {failureCard || (
            <div className="tgd-loading" role="status">
              <span className="tgd-spinner" aria-hidden />
              <span className="sr-only">{t("preview.loading")}</span>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
