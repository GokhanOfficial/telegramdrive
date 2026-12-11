import { Music4, Pause, Play, RotateCcw, RotateCw, SkipBack, SkipForward, Volume2, VolumeX } from "lucide-react";
import { useCallback, useEffect, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { DriveNode } from "@/api/types";
import { formatBytes, formatDuration, formatNumber, splitExt } from "@/lib/format";
import { readPref, writePref } from "@/lib/storage";
import { extension, probeFailure, type LoadProblem } from "./media";
import { CinemaButton, PreviewFailure } from "./parts";
import { clearPosition, resumePosition, savePosition } from "./playback";

const SPEEDS = [0.75, 1, 1.25, 1.5, 2];
/** Songs start from the beginning; talks and audiobooks resume. */
const RESUME_MIN = 5 * 60;
const SAVE_EVERY_MS = 5000;
const KEY = "tgd.audio";

interface AudioPrefs {
  volume: number;
  muted: boolean;
  rate: number;
}

const DEFAULTS: AudioPrefs = { volume: 1, muted: false, rate: 1 };
const isPrefs = (v: unknown): v is AudioPrefs => {
  const p = v as AudioPrefs | null;
  return !!p && typeof p.volume === "number" && p.volume >= 0 && p.volume <= 1 && SPEEDS.includes(p.rate);
};

const clock = (seconds: number) => formatDuration(Math.floor(seconds));

export default function AudioPreview({
  node,
  src,
  topbar,
  onPrev,
  onNext,
  onDownload,
}: {
  node: DriveNode;
  src: string;
  topbar: ReactNode;
  onPrev?: () => void;
  onNext?: () => void;
  onDownload: () => void;
}) {
  const { t, i18n } = useTranslation();
  const audioRef = useRef<HTMLAudioElement>(null);
  const [prefs, setPrefs] = useState<AudioPrefs>(() => readPref(KEY, DEFAULTS, isPrefs));
  const [time, setTime] = useState(0);
  const [duration, setDuration] = useState(0);
  const [playing, setPlaying] = useState(false);
  const [waiting, setWaiting] = useState(true);
  const [problem, setProblem] = useState<LoadProblem | null>(null);
  const [resumed, setResumed] = useState<number | null>(null);
  const [attempt, setAttempt] = useState(0);
  const savedAt = useRef(0);
  const hasResumed = useRef(false);
  const prefsRef = useRef(prefs);
  prefsRef.current = prefs;

  const save = useCallback(() => {
    const el = audioRef.current;
    if (el) savePosition(node.uid, el.currentTime, el.duration, RESUME_MIN);
  }, [node.uid]);

  useEffect(() => {
    const el = audioRef.current;
    if (!el) return;
    hasResumed.current = false;
    el.setAttribute("src", src);
    el.volume = prefsRef.current.volume;
    el.muted = prefsRef.current.muted;
    el.defaultPlaybackRate = el.playbackRate = prefsRef.current.rate;
    // Autoplay may be refused; the Play button is right there.
    void el.play()?.catch(() => undefined);
    return () => {
      save();
      el.pause();
      // Stop the download (saves bot quota).
      el.removeAttribute("src");
      el.load();
    };
  }, [src, attempt, save]);

  const update = useCallback((next: Partial<AudioPrefs>) => {
    const merged = { ...prefsRef.current, ...next };
    prefsRef.current = merged;
    setPrefs(merged);
    writePref(KEY, merged);
    const el = audioRef.current;
    if (!el) return;
    el.volume = merged.volume;
    el.muted = merged.muted;
    el.defaultPlaybackRate = el.playbackRate = merged.rate;
  }, []);

  const toggle = useCallback(() => {
    const el = audioRef.current;
    if (!el) return;
    if (el.paused) void el.play()?.catch(() => undefined);
    else el.pause();
  }, []);

  const seekTo = useCallback((to: number) => {
    const el = audioRef.current;
    if (!el) return;
    const end = Number.isFinite(el.duration) ? el.duration : Infinity;
    el.currentTime = Math.max(0, Math.min(end, to));
    setTime(el.currentTime);
  }, []);
  const seekBy = useCallback((by: number) => seekTo((audioRef.current?.currentTime ?? 0) + by), [seekTo]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return;
      const target = e.target as HTMLElement;
      if (target.closest?.("input:not([type=range]),textarea,select")) return;
      const onVolume = target.dataset?.slider === "volume";
      const key = e.key.toLowerCase();
      if (key === " " && target.closest?.("button,a")) return;
      if (key === " " || key === "k") toggle();
      else if ((key === "arrowleft" || key === "arrowright") && !onVolume) seekBy(key === "arrowleft" ? -5 : 5);
      else if (key === "j") seekBy(-10);
      else if (key === "l") seekBy(10);
      else if ((key === "arrowup" || key === "arrowdown") && !target.closest?.("input")) {
        const volume = prefsRef.current.volume + (key === "arrowup" ? 0.1 : -0.1);
        update({ volume: Math.round(Math.max(0, Math.min(1, volume)) * 100) / 100, muted: false });
      } else if (key === "m") update({ muted: !prefsRef.current.muted });
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [toggle, seekBy, update]);

  useEffect(() => {
    if (resumed === null) return;
    const id = window.setTimeout(() => setResumed(null), 7000);
    return () => window.clearTimeout(id);
  }, [resumed]);

  const readDuration = () => {
    const d = audioRef.current?.duration ?? 0;
    setDuration(Number.isFinite(d) ? d : 0);
  };

  const [title] = splitExt(node.name);
  const silent = prefs.muted || prefs.volume === 0;
  const progress = duration > 0 ? (time / duration) * 100 : 0;

  return (
    <div className="tgd-audio" data-playing={playing}>
      {topbar}
      <audio
        ref={audioRef}
        preload="metadata"
        onLoadedMetadata={() => {
          const el = audioRef.current!;
          readDuration();
          setWaiting(false);
          if (hasResumed.current) return;
          hasResumed.current = true;
          const at = resumePosition(node.uid, el.duration, RESUME_MIN);
          if (at !== null) {
            el.currentTime = at;
            setTime(at);
            setResumed(at);
          }
        }}
        onDurationChange={readDuration}
        onTimeUpdate={() => {
          setTime(audioRef.current!.currentTime);
          if (Date.now() - savedAt.current < SAVE_EVERY_MS) return;
          savedAt.current = Date.now();
          save();
        }}
        onPlay={() => setPlaying(true)}
        onPause={() => {
          setPlaying(false);
          save();
        }}
        onWaiting={() => setWaiting(true)}
        onPlaying={() => setWaiting(false)}
        onCanPlay={() => setWaiting(false)}
        onEnded={() => {
          setPlaying(false);
          clearPosition(node.uid);
        }}
        onError={() => {
          const el = audioRef.current;
          // Removing the source (above) is not a failure.
          if (!el?.getAttribute("src")) return;
          const code = el.error?.code;
          setPlaying(false);
          void probeFailure(src).then((found) => setProblem(found === "format" && code === 2 ? "network" : found));
        }}
      />

      {problem ? (
        <PreviewFailure
          media="audio"
          problem={problem}
          onDownload={onDownload}
          onRetry={
            problem === "network"
              ? () => {
                  setProblem(null);
                  setWaiting(true);
                  setAttempt((a) => a + 1);
                }
              : undefined
          }
        />
      ) : (
        <div className="tgd-audio-card">
          <div className="tgd-audio-art" aria-hidden>
            <Music4 />
            <span className="tgd-audio-bars">
              {[0, 1, 2, 3, 4].map((i) => (
                <i key={i} />
              ))}
            </span>
          </div>
          <h2 className="tgd-audio-title" title={node.name}>
            {title}
          </h2>
          <p className="tgd-audio-meta">
            {[extension(node.name).toUpperCase(), formatBytes(node.size, i18n.language)].filter(Boolean).join(" · ")}
          </p>

          <input
            type="range"
            className="tgd-range tgd-audio-seek"
            aria-label={t("preview.seek")}
            aria-valuetext={`${clock(time)} / ${clock(duration)}`}
            min={0}
            max={duration || 1}
            step="any"
            value={Math.min(time, duration || 1)}
            disabled={!duration}
            style={{ "--tgd-fill": `${progress}%` } as CSSProperties}
            onChange={(e) => seekTo(Number(e.target.value))}
          />
          <div className="tgd-audio-times">
            <span>{clock(time)}</span>
            <span>{duration ? clock(duration) : "–:––"}</span>
          </div>

          <div className="tgd-audio-transport">
            <CinemaButton label={t("preview.previous")} onClick={() => onPrev?.()} disabled={!onPrev}>
              <SkipBack />
            </CinemaButton>
            <CinemaButton label={t("preview.seekBack")} onClick={() => seekBy(-10)}>
              <RotateCcw />
            </CinemaButton>
            <CinemaButton
              label={playing ? t("preview.pause") : t("preview.play")}
              onClick={toggle}
              className="tgd-audio-play"
            >
              {waiting && playing ? <span className="tgd-spinner" aria-hidden /> : playing ? <Pause /> : <Play />}
            </CinemaButton>
            <CinemaButton label={t("preview.seekForward")} onClick={() => seekBy(10)}>
              <RotateCw />
            </CinemaButton>
            <CinemaButton label={t("preview.next")} onClick={() => onNext?.()} disabled={!onNext}>
              <SkipForward />
            </CinemaButton>
          </div>

          <div className="tgd-audio-extras">
            <div className="tgd-segment" role="group" aria-label={t("preview.speed")}>
              {SPEEDS.map((rate) => (
                <button key={rate} type="button" aria-pressed={prefs.rate === rate} onClick={() => update({ rate })}>
                  {formatNumber(rate, i18n.language)}×
                </button>
              ))}
            </div>
            <div className="tgd-audio-volume">
              <CinemaButton
                label={silent ? t("preview.unmute") : t("preview.mute")}
                onClick={() => update(silent ? { muted: false, volume: prefs.volume || 1 } : { muted: true })}
              >
                {silent ? <VolumeX /> : <Volume2 />}
              </CinemaButton>
              <input
                type="range"
                className="tgd-range"
                data-slider="volume"
                aria-label={t("preview.volume")}
                min={0}
                max={1}
                step={0.05}
                value={prefs.muted ? 0 : prefs.volume}
                style={{ "--tgd-fill": `${(prefs.muted ? 0 : prefs.volume) * 100}%` } as CSSProperties}
                onChange={(e) => update({ volume: Number(e.target.value), muted: false })}
              />
            </div>
          </div>

          {resumed !== null && (
            <div className="tgd-audio-resumed" role="status">
              <span>{t("preview.resumed", { time: clock(resumed) })}</span>
              <button
                type="button"
                onClick={() => {
                  seekTo(0);
                  clearPosition(node.uid);
                  setResumed(null);
                }}
              >
                {t("common.startOver")}
              </button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
