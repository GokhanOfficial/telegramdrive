import { ChevronLeft, ChevronRight, Download, Lock, Maximize, Minus, MoveHorizontal, Plus, RotateCw } from "lucide-react";
import type { PDFDocumentLoadingTask, PDFDocumentProxy, PDFPageProxy, RenderTask } from "pdfjs-dist";
import { useCallback, useEffect, useRef, useState, type FormEvent, type ReactNode, type TouchEvent } from "react";
import { useTranslation } from "react-i18next";
import type { DriveNode } from "@/api/types";
import { probeFailure, type LoadProblem } from "./media";
import { CinemaButton, PreviewFailure } from "./parts";
import { openPdf } from "./pdfEngine";
import { resumePdfPage, savePdfPage } from "./playback";

type Zoom = "width" | "page" | number;

/** PDF points to CSS pixels, so that 100% is the size on paper. */
const CSS_UNITS = 96 / 72;
const ZOOMS = [0.25, 0.5, 0.67, 0.75, 0.9, 1, 1.1, 1.25, 1.5, 1.75, 2, 2.5, 3, 4];
/** Larger canvases fail on iOS and eat memory everywhere. */
const MAX_CANVAS_PIXELS = 16_000_000;
const SWIPE_PX = 60;
/** `PasswordResponses.INCORRECT_PASSWORD`, without loading the library for it. */
const WRONG_PASSWORD = 2;

async function classify(error: unknown, url: string): Promise<LoadProblem> {
  const { name, status } = (error ?? {}) as { name?: string; status?: number };
  if (name === "InvalidPDFException") return "format";
  if (status === 423) return "locked";
  if (status === 401 || status === 403) return "session";
  return probeFailure(url);
}

export default function PdfPreview({
  node,
  src,
  topbar,
  onDownload,
}: {
  node: DriveNode;
  src: string;
  topbar: ReactNode;
  onDownload: () => void;
}) {
  const { t } = useTranslation();
  const stageRef = useRef<HTMLDivElement>(null);
  const holderRef = useRef<HTMLDivElement>(null);
  const [doc, setDoc] = useState<PDFDocumentProxy | null>(null);
  const [page, setPage] = useState(1);
  const [draft, setDraft] = useState<string | null>(null);
  const [zoom, setZoom] = useState<Zoom>(() => (window.matchMedia?.("(max-width: 767px)").matches ? "width" : "page"));
  const [turn, setTurn] = useState(0);
  const [scale, setScale] = useState(1);
  const [box, setBox] = useState({ w: 0, h: 0 });
  const [busy, setBusy] = useState(true);
  const [problem, setProblem] = useState<LoadProblem | null>(null);
  const [locked, setLocked] = useState<{ wrong: boolean; checking: boolean } | null>(null);
  const [password, setPassword] = useState("");
  const [resumed, setResumed] = useState<number | null>(null);
  const [attempt, setAttempt] = useState(0);
  const submit = useRef<(password: string) => void>(() => undefined);
  const shown = useRef<PDFPageProxy | null>(null);

  const pages = doc?.numPages ?? 0;

  // ---- document ---------------------------------------------------------------

  useEffect(() => {
    let cancelled = false;
    let task: PDFDocumentLoadingTask | null = null;
    setProblem(null);
    setBusy(true);
    void (async () => {
      try {
        task = await openPdf(src);
        if (cancelled) return void task.destroy();
        task.onPassword = (update: (password: string) => void, reason: number) => {
          if (cancelled) return;
          submit.current = update;
          setBusy(false);
          setLocked({ wrong: reason === WRONG_PASSWORD, checking: false });
        };
        const loaded = await task.promise;
        if (cancelled) return;
        const at = resumePdfPage(node.uid, loaded.numPages);
        if (at !== null) {
          setPage(at);
          setResumed(at);
        }
        setLocked(null);
        setDoc(loaded);
      } catch (error) {
        if (cancelled) return;
        const found = await classify(error, src);
        if (!cancelled) setProblem(found);
      }
    })();
    return () => {
      cancelled = true;
      shown.current = null;
      setDoc(null);
      void task?.destroy();
    };
  }, [src, node.uid, attempt]);

  // ---- layout -----------------------------------------------------------------

  useEffect(() => {
    const el = stageRef.current;
    if (!el) return;
    const measure = () => setBox((b) => (b.w === el.clientWidth && b.h === el.clientHeight ? b : { w: el.clientWidth, h: el.clientHeight }));
    measure();
    const ro = typeof ResizeObserver === "undefined" ? null : new ResizeObserver(measure);
    ro?.observe(el);
    return () => ro?.disconnect();
  }, []);

  // ---- rendering ----------------------------------------------------------------

  useEffect(() => {
    if (!doc) return;
    let cancelled = false;
    let render: RenderTask | null = null;
    setBusy(true);
    void (async () => {
      try {
        const current = await doc.getPage(page);
        if (cancelled) return;
        const rotation = (current.rotate + turn) % 360;
        const natural = current.getViewport({ scale: 1, rotation });
        const pad = box.w < 640 ? 16 : 48;
        const wide = Math.max(1, box.w - pad) / natural.width;
        const tall = Math.max(1, box.h - pad) / natural.height;
        const next =
          typeof zoom === "number" || !box.w
            ? (typeof zoom === "number" ? zoom : 1) * CSS_UNITS
            : zoom === "width"
              ? wide
              : Math.min(wide, tall);
        const viewport = current.getViewport({ scale: next, rotation });
        const ratio = Math.min(window.devicePixelRatio || 1, Math.sqrt(MAX_CANVAS_PIXELS / (viewport.width * viewport.height)));
        // Drawn off screen, so the previous page stays up until this one is ready.
        const canvas = document.createElement("canvas");
        canvas.width = Math.floor(viewport.width * ratio);
        canvas.height = Math.floor(viewport.height * ratio);
        canvas.style.width = `${Math.floor(viewport.width)}px`;
        canvas.style.height = `${Math.floor(viewport.height)}px`;
        canvas.setAttribute("role", "img");
        canvas.setAttribute("aria-label", `${page} / ${doc.numPages}`);
        render = current.render({ canvas, viewport, transform: ratio !== 1 ? [ratio, 0, 0, ratio, 0, 0] : undefined });
        await render.promise;
        const holder = holderRef.current;
        if (cancelled || !holder) return;
        const old = holder.querySelector("canvas");
        holder.replaceChildren(canvas);
        // Release the old bitmap and page data now rather than at the next GC.
        if (old) old.width = old.height = 0;
        if (shown.current && shown.current !== current) {
          shown.current.cleanup();
          stageRef.current?.scrollTo?.({ top: 0, left: 0 });
        }
        shown.current = current;
        setScale(next / CSS_UNITS);
        setBusy(false);
      } catch (error) {
        if (cancelled || (error as { name?: string })?.name === "RenderingCancelledException") return;
        const found = await classify(error, src);
        if (!cancelled) setProblem(found);
      }
    })();
    return () => {
      cancelled = true;
      render?.cancel();
    };
  }, [doc, page, zoom, turn, box, src]);

  useEffect(() => {
    if (doc) savePdfPage(node.uid, page, doc.numPages);
  }, [doc, node.uid, page]);

  // ---- navigation ---------------------------------------------------------------

  const goTo = useCallback(
    (to: number) => {
      if (pages) setPage(Math.max(1, Math.min(pages, to)));
    },
    [pages],
  );
  const step = useCallback((by: number) => setPage((p) => Math.max(1, Math.min(pages || 1, p + by))), [pages]);
  const scaleRef = useRef(scale);
  scaleRef.current = scale;
  const zoomStep = useCallback((direction: 1 | -1) => {
    const now = scaleRef.current;
    const next =
      direction > 0 ? ZOOMS.find((z) => z > now + 0.005) : [...ZOOMS].reverse().find((z) => z < now - 0.005);
    if (next !== undefined) setZoom(next);
  }, []);
  const rotate = useCallback(() => setTurn((v) => (v + 90) % 360), []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || (e.shiftKey && e.key !== "+")) return;
      if ((e.target as HTMLElement).closest?.("input,textarea,select")) return;
      if (e.key === "ArrowLeft" || e.key === "PageUp") step(-1);
      else if (e.key === "ArrowRight" || e.key === "PageDown") step(1);
      else if (e.key === "Home") goTo(1);
      else if (e.key === "End") goTo(pages);
      else if (e.key === "+" || e.key === "=") zoomStep(1);
      else if (e.key === "-") zoomStep(-1);
      else if (e.key === "0") setZoom(1);
      else if (e.key === "r" || e.key === "R") rotate();
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [step, goTo, pages, zoomStep, rotate]);

  // Swipe turns the page, unless the page is wider than the screen and pans.
  const touch = useRef<{ x: number; y: number } | null>(null);
  const onTouchStart = (e: TouchEvent) => {
    const el = stageRef.current;
    const one = e.touches.length === 1 ? e.touches[0] : undefined;
    touch.current = one && el && el.scrollWidth <= el.clientWidth + 2 ? { x: one.clientX, y: one.clientY } : null;
  };
  const onTouchEnd = (e: TouchEvent) => {
    const from = touch.current;
    const to = e.changedTouches[0];
    touch.current = null;
    if (!from || !to) return;
    const dx = to.clientX - from.x;
    if (Math.abs(dx) > SWIPE_PX && Math.abs(dx) > Math.abs(to.clientY - from.y) * 1.5) step(dx < 0 ? 1 : -1);
  };

  // The Up/Down and Space keys scroll a focused stage.
  useEffect(() => {
    if (doc) stageRef.current?.focus({ preventScroll: true });
  }, [doc]);

  useEffect(() => {
    if (resumed === null) return;
    const id = window.setTimeout(() => setResumed(null), 7000);
    return () => window.clearTimeout(id);
  }, [resumed]);

  const commitPage = () => {
    const wanted = Number.parseInt(draft ?? "", 10);
    if (Number.isFinite(wanted)) goTo(wanted);
    setDraft(null);
  };

  const unlock = (e: FormEvent) => {
    e.preventDefault();
    if (!password) return;
    setLocked({ wrong: false, checking: true });
    setBusy(true);
    submit.current(password);
    setPassword("");
  };

  const percent = `${Math.round(scale * 100)}%`;

  return (
    <div className="tgd-doc tgd-pdf">
      {topbar}
      {doc && !problem && (
        <div className="tgd-docbar tgd-pdfbar" role="toolbar" aria-label={t("preview.pdfControls")}>
          <div className="tgd-docbar-group">
            <CinemaButton label={t("preview.previousPage")} onClick={() => step(-1)} disabled={page <= 1}>
              <ChevronLeft />
            </CinemaButton>
            <label className="tgd-pagebox">
              <span className="sr-only">{t("preview.pageNumber")}</span>
              <input
                type="text"
                inputMode="numeric"
                value={draft ?? String(page)}
                style={{ width: `${String(pages).length + 2}ch` }}
                onFocus={(e) => e.target.select()}
                onChange={(e) => setDraft(e.target.value.replace(/\D/g, ""))}
                onBlur={commitPage}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    commitPage();
                    stageRef.current?.focus({ preventScroll: true });
                  }
                }}
              />
              <span aria-hidden>/ {pages}</span>
            </label>
            <CinemaButton label={t("preview.nextPage")} onClick={() => step(1)} disabled={page >= pages}>
              <ChevronRight />
            </CinemaButton>
          </div>
          <span className="tgd-toolbar-sep" aria-hidden />
          <div className="tgd-docbar-group">
            <CinemaButton label={t("preview.zoomOut")} onClick={() => zoomStep(-1)} disabled={scale <= ZOOMS[0]!}>
              <Minus />
            </CinemaButton>
            <span className="tgd-zoom-readout" aria-live="polite">
              {percent}
            </span>
            <CinemaButton label={t("preview.zoomIn")} onClick={() => zoomStep(1)} disabled={scale >= ZOOMS[ZOOMS.length - 1]!}>
              <Plus />
            </CinemaButton>
          </div>
          <div className="tgd-docbar-group">
            <CinemaButton label={t("preview.fitWidth")} pressed={zoom === "width"} onClick={() => setZoom("width")}>
              <MoveHorizontal />
            </CinemaButton>
            <CinemaButton label={t("preview.fitPage")} pressed={zoom === "page"} onClick={() => setZoom("page")}>
              <Maximize />
            </CinemaButton>
            <CinemaButton
              label={t("preview.actualSize")}
              pressed={zoom === 1}
              onClick={() => setZoom(1)}
              className="tgd-btn tgd-zoom-value"
            >
              1:1
            </CinemaButton>
            <CinemaButton label={t("preview.rotate")} onClick={rotate}>
              <RotateCw />
            </CinemaButton>
          </div>
        </div>
      )}

      <div className="tgd-doc-body">
        <div
          ref={stageRef}
          className="tgd-pdf-stage"
          tabIndex={0}
          role="region"
          aria-label={node.name}
          onTouchStart={onTouchStart}
          onTouchEnd={onTouchEnd}
        >
          <div ref={holderRef} className="tgd-pdf-page" hidden={!!problem} />
        </div>

        {busy && !problem && (
          <div className="tgd-loading tgd-loading-late" role="status">
            <span className="tgd-spinner" aria-hidden />
            <span className="sr-only">{t("preview.loading")}</span>
          </div>
        )}

        {locked && !problem && !locked.checking && (
          <form className="tgd-failure" onSubmit={unlock}>
            <Lock className="tgd-failure-icon" aria-hidden />
            <h2>{t("preview.pdfPasswordTitle")}</h2>
            <p role={locked.wrong ? "alert" : undefined}>
              {t(locked.wrong ? "preview.pdfPasswordWrong" : "preview.pdfPasswordBody")}
            </p>
            <input
              type="password"
              className="tgd-password"
              aria-label={t("preview.pdfPassword")}
              autoComplete="off"
              autoFocus
              value={password}
              onChange={(e) => setPassword(e.target.value)}
            />
            <div className="tgd-failure-actions">
              <button type="submit" className="tgd-pill tgd-pill-primary" disabled={!password}>
                {t("preview.pdfOpen")}
              </button>
              <button type="button" className="tgd-pill" onClick={onDownload}>
                <Download aria-hidden />
                {t("actions.download")}
              </button>
            </div>
          </form>
        )}

        {problem && (
          <PreviewFailure
            media="pdf"
            problem={problem}
            onDownload={onDownload}
            onRetry={
              problem === "network"
                ? () => {
                    setLocked(null);
                    setAttempt((a) => a + 1);
                  }
                : undefined
            }
          />
        )}

        {resumed !== null && !problem && (
          <div className="tgd-chip tgd-chip-doc" role="status">
            <span>{t("preview.resumedPage", { page: resumed })}</span>
            <button
              type="button"
              onClick={() => {
                setPage(1);
                setResumed(null);
              }}
            >
              {t("common.startOver")}
            </button>
          </div>
        )}
      </div>
    </div>
  );
}
