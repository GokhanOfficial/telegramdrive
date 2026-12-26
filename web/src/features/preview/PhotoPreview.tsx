import { Minus, Plus, RotateCw } from "lucide-react";
import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type MouseEvent,
  type PointerEvent,
  type ReactNode,
} from "react";
import { useTranslation } from "react-i18next";
import type { DriveNode } from "@/api/types";
import { cancelImage, probeFailure, type LoadProblem } from "./media";
import { CinemaButton, PreviewFailure, SideArrows } from "./parts";

const MAX_SCALE = 8;
const STEP = 1.4;
const SWIPE_PX = 60;
const DOUBLE_TAP_MS = 280;
const CHROME_IDLE_MS = 2800;

interface View {
  id: string;
  scale: number;
  x: number;
  y: number;
  /** Degrees, accumulating so the CSS transition always turns clockwise. */
  turn: number;
}

interface Size {
  w: number;
  h: number;
}

type Gesture =
  | { type: "drag"; x: number; y: number; tx: number; ty: number; moved: boolean }
  | { type: "pinch"; dist: number; scale: number; cx: number; cy: number; tx: number; ty: number }
  | null;

const clamp = (v: number, min: number, max: number) => Math.min(max, Math.max(min, v));

/** Natural size scaled down (never up) to fit the stage, honouring a quarter turn. */
function fitSize(natural: Size | null, stage: Size, turn: number): Size | null {
  if (!natural || !natural.w || !natural.h || !stage.w || !stage.h) return null;
  const sideways = Math.abs(turn / 90) % 2 === 1;
  const k = Math.min(1, stage.w / (sideways ? natural.h : natural.w), stage.h / (sideways ? natural.w : natural.h));
  return { w: natural.w * k, h: natural.h * k };
}

/** Controls fade out while the viewer is only looking. */
function useIdleChrome() {
  const [visible, setVisible] = useState(true);
  const timer = useRef<number | undefined>(undefined);
  const poke = useCallback(() => {
    window.clearTimeout(timer.current);
    setVisible(true);
    timer.current = window.setTimeout(() => setVisible(false), CHROME_IDLE_MS);
  }, []);
  const toggle = useCallback(() => {
    window.clearTimeout(timer.current);
    setVisible((v) => !v);
  }, []);
  useEffect(() => {
    poke();
    window.addEventListener("keydown", poke);
    return () => {
      window.clearTimeout(timer.current);
      window.removeEventListener("keydown", poke);
    };
  }, [poke]);
  return { visible, poke, toggle };
}

export default function PhotoPreview({
  node,
  src,
  preload,
  topbar,
  onPrev,
  onNext,
  onMeta,
  onDownload,
}: {
  node: DriveNode;
  src: string;
  /** Neighbouring photos small enough to fetch ahead. */
  preload: string[];
  topbar: ReactNode;
  onPrev?: () => void;
  onNext?: () => void;
  onMeta: (id: string, width: number, height: number) => void;
  onDownload: () => void;
}) {
  const { t, i18n } = useTranslation();
  const stageRef = useRef<HTMLDivElement>(null);
  const imgRef = useRef<HTMLImageElement>(null);
  const [stage, setStage] = useState<Size>({ w: 0, h: 0 });
  const [loaded, setLoaded] = useState<{ id: string; natural: Size } | null>(null);
  const [failed, setFailed] = useState<{ id: string; problem: LoadProblem } | null>(null);
  const [attempt, setAttempt] = useState(0);
  const initial: View = { id: node.id, scale: 1, x: 0, y: 0, turn: 0 };
  const [stored, setView] = useState<View>(initial);
  const view = stored.id === node.id ? stored : initial;
  const [swipe, setSwipe] = useState(0);
  const [dragging, setDragging] = useState(false);
  const chrome = useIdleChrome();

  const natural = loaded?.id === node.id ? loaded.natural : null;
  const problem = failed?.id === node.id ? failed.problem : null;
  const fit = fitSize(natural, stage, view.turn);

  // Event handlers registered once read the newest geometry from here.
  const geo = useRef({ view, fit, stage });
  geo.current = { view, fit, stage };

  /** Applies a change and keeps the picture from being dragged off the stage. */
  const update = useCallback((change: (v: View) => Partial<View>) => {
    setView((prev) => {
      const { view: current, stage: box } = geo.current;
      const base = prev.id === current.id ? prev : current;
      const next = { ...base, ...change(base) };
      next.scale = clamp(next.scale, 1, MAX_SCALE);
      if (next.scale === 1) {
        next.x = 0;
        next.y = 0;
      } else {
        const size = geo.current.fit;
        if (size) {
          const sideways = Math.abs(next.turn / 90) % 2 === 1;
          const maxX = Math.max(0, ((sideways ? size.h : size.w) * next.scale - box.w) / 2);
          const maxY = Math.max(0, ((sideways ? size.w : size.h) * next.scale - box.h) / 2);
          next.x = clamp(next.x, -maxX, maxX);
          next.y = clamp(next.y, -maxY, maxY);
        }
      }
      return next;
    });
  }, []);

  /** Point relative to the stage centre, the origin of the transform. */
  const fromCentre = useCallback((clientX: number, clientY: number) => {
    const r = stageRef.current?.getBoundingClientRect();
    return r ? { x: clientX - r.left - r.width / 2, y: clientY - r.top - r.height / 2 } : { x: 0, y: 0 };
  }, []);

  /** Zooms while the given point of the picture stays under the cursor. */
  const zoomTo = useCallback(
    (target: number | ((s: number) => number), at = { x: 0, y: 0 }) => {
      update((v) => {
        const scale = clamp(typeof target === "function" ? target(v.scale) : target, 1, MAX_SCALE);
        const k = scale / v.scale;
        return { scale, x: at.x - k * (at.x - v.x), y: at.y - k * (at.y - v.y) };
      });
    },
    [update],
  );
  const reset = useCallback(() => update(() => ({ scale: 1, turn: 0 })), [update]);
  const rotate = useCallback(() => update((v) => ({ turn: v.turn + 90, scale: 1 })), [update]);

  useEffect(() => {
    const el = stageRef.current;
    if (!el) return;
    const measure = () => setStage({ w: el.clientWidth, h: el.clientHeight });
    measure();
    const ro = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    ro?.observe(el);
    // React's wheel listener is passive; zooming has to cancel the page zoom.
    const onWheel = (e: WheelEvent) => {
      e.preventDefault();
      const delta = e.deltaY * (e.deltaMode === 1 ? 16 : 1);
      const speed = e.ctrlKey ? 0.01 : 0.0018;
      zoomTo((s) => s * Math.exp(-delta * speed), fromCentre(e.clientX, e.clientY));
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => {
      ro?.disconnect();
      el.removeEventListener("wheel", onWheel);
    };
  }, [zoomTo, fromCentre]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || e.shiftKey && e.key !== "+") return;
      if ((e.target as HTMLElement).closest?.("input,textarea,select,[role=tablist]")) return;
      if (e.key === "ArrowLeft") onPrev?.();
      else if (e.key === "ArrowRight") onNext?.();
      else if (e.key === "+" || e.key === "=") zoomTo((s) => s * STEP);
      else if (e.key === "-") zoomTo((s) => s / STEP);
      else if (e.key === "0") reset();
      else if (e.key === "r" || e.key === "R") rotate();
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onPrev, onNext, zoomTo, reset, rotate]);

  const loadGen = useRef(0);
  // Leaving a photo that is still downloading cancels it (saves bot quota).
  useEffect(() => {
    const ref = loadGen;
    const gen = ++ref.current;
    setFailed(null);
    const img = imgRef.current;
    if (img && img.getAttribute("src") !== src) img.setAttribute("src", src);
    return () => {
      if (ref.current === gen) ref.current++;
      if (img) cancelImage(img);
    };
  }, [node.id, src, attempt]);

  // Fetch neighbours only once the visible photo has arrived. The ones that stop
  // being neighbours are cancelled, or the next thing opened waits behind them.
  const ready = natural !== null;
  const preloadKey = preload.join("\n");
  const preloads = useRef(new Map<string, HTMLImageElement>());
  useEffect(() => {
    const wanted = preloadKey ? preloadKey.split("\n") : [];
    for (const [url, img] of preloads.current) {
      // While the visible photo is still loading, keep only its own download so
      // earlier neighbours (e.g. B during rapid A->B->C) don't compete with it.
      if (url === src || (ready && wanted.includes(url))) continue;
      cancelImage(img);
      preloads.current.delete(url);
    }
    if (!ready) return;
    for (const url of wanted) {
      if (preloads.current.has(url)) continue;
      const img = new Image();
      img.decoding = "async";
      img.src = url;
      preloads.current.set(url, img);
    }
  }, [ready, preloadKey, src]);
  useEffect(() => {
    const held = preloads.current;
    return () => {
      held.forEach(cancelImage);
      held.clear();
    };
  }, []);

  // ---- pointer gestures: pan, pinch, swipe, double-tap -----------------------

  const pointers = useRef(new Map<number, { x: number; y: number }>());
  const gesture = useRef<Gesture>(null);
  const lastTap = useRef(0);
  const tapTimer = useRef<number | undefined>(undefined);
  const touched = useRef(false);
  useEffect(() => () => window.clearTimeout(tapTimer.current), []);

  const onPointerDown = (e: PointerEvent<HTMLDivElement>) => {
    touched.current = e.pointerType === "touch";
    if (e.button > 0 || (e.target as HTMLElement).closest("button")) return;
    e.currentTarget.setPointerCapture?.(e.pointerId);
    pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
    const points = [...pointers.current.values()];
    const v = geo.current.view;
    if (points.length === 2) {
      const [a, b] = points as [{ x: number; y: number }, { x: number; y: number }];
      const c = fromCentre((a.x + b.x) / 2, (a.y + b.y) / 2);
      gesture.current = { type: "pinch", dist: Math.hypot(a.x - b.x, a.y - b.y) || 1, scale: v.scale, cx: c.x, cy: c.y, tx: v.x, ty: v.y };
      setSwipe(0);
    } else if (points.length === 1) {
      gesture.current = { type: "drag", x: e.clientX, y: e.clientY, tx: v.x, ty: v.y, moved: false };
    }
  };

  const onPointerMove = (e: PointerEvent<HTMLDivElement>) => {
    if (e.pointerType !== "touch") chrome.poke();
    if (!pointers.current.has(e.pointerId)) return;
    pointers.current.set(e.pointerId, { x: e.clientX, y: e.clientY });
    const g = gesture.current;
    if (!g) return;
    if (g.type === "pinch") {
      const [a, b] = [...pointers.current.values()];
      if (!a || !b) return;
      const scale = clamp((g.scale * Math.hypot(a.x - b.x, a.y - b.y)) / g.dist, 1, MAX_SCALE);
      const c = fromCentre((a.x + b.x) / 2, (a.y + b.y) / 2);
      const k = scale / g.scale;
      update(() => ({ scale, x: c.x - k * (g.cx - g.tx), y: c.y - k * (g.cy - g.ty) }));
      return;
    }
    const dx = e.clientX - g.x;
    const dy = e.clientY - g.y;
    if (Math.abs(dx) > 8 || Math.abs(dy) > 8) g.moved = true;
    if (geo.current.view.scale > 1) {
      setDragging(true);
      update(() => ({ x: g.tx + dx, y: g.ty + dy }));
    } else if (e.pointerType === "touch" && g.moved && Math.abs(dx) > Math.abs(dy)) {
      setDragging(true);
      setSwipe(dx);
    }
  };

  const onPointerEnd = (e: PointerEvent<HTMLDivElement>) => {
    if (!pointers.current.delete(e.pointerId)) return;
    const g = gesture.current;
    gesture.current = null;
    setDragging(false);
    setSwipe(0);
    if (!g || g.type !== "drag" || e.type === "pointercancel") return;
    const dx = e.clientX - g.x;
    const dy = e.clientY - g.y;
    if (g.moved) {
      if (e.pointerType === "touch" && geo.current.view.scale === 1 && Math.abs(dx) > SWIPE_PX && Math.abs(dx) > Math.abs(dy) * 1.3) {
        (dx > 0 ? onPrev : onNext)?.();
      }
      return;
    }
    if (e.pointerType !== "touch") return;
    window.clearTimeout(tapTimer.current);
    const now = Date.now();
    if (now - lastTap.current < DOUBLE_TAP_MS) {
      lastTap.current = 0;
      toggleZoom(e.clientX, e.clientY);
    } else {
      lastTap.current = now;
      tapTimer.current = window.setTimeout(chrome.toggle, DOUBLE_TAP_MS);
    }
  };

  function toggleZoom(clientX: number, clientY: number) {
    if (geo.current.view.scale > 1) update(() => ({ scale: 1 }));
    else zoomTo(2, fromCentre(clientX, clientY));
  }

  const onDoubleClick = (e: MouseEvent) => {
    if (touched.current || (e.target as HTMLElement).closest("button,header,.tgd-failure")) return;
    toggleZoom(e.clientX, e.clientY);
  };

  const percent = new Intl.NumberFormat(i18n.language, { style: "percent", maximumFractionDigits: 0 }).format(view.scale);

  return (
    <div className="tgd-photo" data-chrome={chrome.visible || problem !== null} data-zoomed={view.scale > 1}>
      <div
        ref={stageRef}
        className="tgd-photo-canvas"
        data-testid="photo-stage"
        data-dragging={dragging}
        onPointerDown={onPointerDown}
        onPointerMove={onPointerMove}
        onPointerUp={onPointerEnd}
        onPointerCancel={onPointerEnd}
        onDoubleClick={onDoubleClick}
      >
        {!natural && !problem && (
          <div className="tgd-loading" role="status">
            <span className="tgd-spinner" aria-hidden />
            <span className="sr-only">{t("preview.loading")}</span>
          </div>
        )}
        {problem ? (
          <PreviewFailure
            media="photo"
            problem={problem}
            onDownload={onDownload}
            onRetry={
              problem === "network"
                ? () => {
                    setFailed(null);
                    setAttempt((a) => a + 1);
                  }
                : undefined
            }
          />
        ) : (
          <img
            key={`${node.id}:${attempt}`}
            ref={imgRef}
            src={src}
            alt={node.name}
            draggable={false}
            decoding="async"
            className="tgd-photo-img"
            data-ready={ready}
            style={{
              ...(fit ? { width: fit.w, height: fit.h, maxWidth: "none", maxHeight: "none" } : null),
              transform: `translate(${view.x + swipe}px, ${view.y}px) scale(${view.scale}) rotate(${view.turn}deg)`,
            }}
            onLoad={(e) => {
              loadGen.current++;
              setFailed(null);
              const { naturalWidth: w, naturalHeight: h } = e.currentTarget;
              setLoaded({ id: node.id, natural: { w, h } });
              onMeta(node.id, w, h);
            }}
            onError={(e) => {
              // An aborted request (src removed above) is not a failure.
              if (!e.currentTarget.getAttribute("src")) return;
              const gen = loadGen.current;
              const id = node.id;
              void probeFailure(src).then((p) => {
                if (loadGen.current !== gen) return;
                setFailed({ id, problem: p });
              });
            }}
          />
        )}
      </div>

      {topbar}
      <SideArrows onPrev={onPrev} onNext={onNext} />

      {!problem && (
        <div className="tgd-toolbar" role="toolbar" aria-label={t("preview.zoomControls")}>
          <CinemaButton label={t("preview.zoomOut")} onClick={() => zoomTo((s) => s / STEP)} disabled={view.scale <= 1}>
            <Minus />
          </CinemaButton>
          <CinemaButton label={t("preview.zoomReset")} onClick={reset} className="tgd-btn tgd-zoom-value">
            {percent}
          </CinemaButton>
          <CinemaButton label={t("preview.zoomIn")} onClick={() => zoomTo((s) => s * STEP)} disabled={view.scale >= MAX_SCALE}>
            <Plus />
          </CinemaButton>
          <span className="tgd-toolbar-sep" aria-hidden />
          <CinemaButton label={t("preview.rotate")} onClick={rotate}>
            <RotateCw />
          </CinemaButton>
        </div>
      )}
    </div>
  );
}
