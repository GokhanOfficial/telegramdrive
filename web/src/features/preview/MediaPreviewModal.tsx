import * as Dialog from "@radix-ui/react-dialog";
import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState, type ComponentType, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { DriveNode, Id } from "@/api/types";
import { downloadNodes } from "@/features/explorer/actions";
import { DetailsBody } from "@/features/explorer/DetailsPanel";
import { formatBytes } from "@/lib/format";
import { PRELOAD_MAX_BYTES, extension, findSubtitles, mediaKind, previewUrl } from "./media";
import AudioPreview from "./AudioPreview";
import { PreviewFailure, PreviewTopbar } from "./parts";
import PhotoPreview from "./PhotoPreview";
import TextPreview from "./TextPreview";
import VideoPreview, { type VideoHandle } from "./VideoPreview";
import "./player.css";
import "./documents.css";

interface PdfProps {
  node: DriveNode;
  src: string;
  topbar: ReactNode;
  onDownload: () => void;
}

function PdfUnavailable({ topbar, onDownload }: PdfProps) {
  return (
    <div className="tgd-doc">
      {topbar}
      <div className="tgd-doc-body">
        <PreviewFailure media="pdf" problem="network" onDownload={onDownload} />
      </div>
    </div>
  );
}

// pdf.js is large: only people who open a PDF download it.
const PdfPreview = lazy<ComponentType<PdfProps>>(() =>
  import("./PdfPreview").catch(() => ({ default: PdfUnavailable })),
);

export interface MediaPreviewProps {
  /** Previewable files of the current listing, in listing order. */
  items: DriveNode[];
  index: number;
  /** The listing has further pages, so the total is a lower bound. */
  hasMore: boolean;
  /** Every listed node; sidecar subtitles are looked up here. */
  siblings: readonly DriveNode[];
  locationOf: (n: DriveNode) => string;
  onShow: (id: Id) => void;
  onClose: () => void;
}

export default function MediaPreviewModal({
  items,
  index,
  hasMore,
  siblings,
  locationOf,
  onShow,
  onClose,
}: MediaPreviewProps) {
  const { t, i18n } = useTranslation();
  const node = items[index]!;
  const kind = mediaKind(node);
  const src = previewUrl(node.id);
  const contentRef = useRef<HTMLDivElement>(null);
  const opener = useRef<HTMLElement | null>(null);
  const video = useRef<VideoHandle | null>(null);
  const [info, setInfo] = useState(false);
  const [meta, setMeta] = useState<{ id: Id; width: number; height: number } | null>(null);

  const prevId = items[index - 1]?.id;
  const nextId = items[index + 1]?.id;
  const onPrev = useMemo(() => (prevId ? () => onShow(prevId) : undefined), [prevId, onShow]);
  const onNext = useMemo(() => (nextId ? () => onShow(nextId) : undefined), [nextId, onShow]);

  const onMeta = useCallback((id: Id, width: number, height: number) => setMeta({ id, width, height }), []);
  const download = () => downloadNodes([node]);
  const toggleInfo = useCallback(() => {
    // The panel lives outside the player, which is all that fullscreen shows.
    if (document.fullscreenElement) {
      void document.exitFullscreen?.();
      setInfo(true);
    } else setInfo((v) => !v);
  }, []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.ctrlKey || e.metaKey || e.altKey) return;
      const target = e.target as HTMLElement;
      if (target.closest?.("input:not([type=range]),textarea,select")) return;
      const key = e.key.toLowerCase();
      // In documents the Page keys turn pages (PDF) or scroll (text).
      const paging = kind !== "pdf" && kind !== "text" && !target.closest?.("input");
      if ((key === "pageup" && paging) || (e.shiftKey && key === "p")) onPrev?.();
      else if ((key === "pagedown" && paging) || (e.shiftKey && key === "n")) onNext?.();
      else if (key === "i" && !e.shiftKey) toggleInfo();
      else return;
      e.preventDefault();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [kind, onPrev, onNext, toggleInfo]);

  const preload = [items[index + 1], items[index - 1]]
    .filter((n): n is DriveNode => !!n && n.size <= PRELOAD_MAX_BYTES && mediaKind(n) === "photo")
    .map((n) => previewUrl(n.id));

  const type = node.mime && node.mime !== "application/octet-stream" ? node.mime : extension(node.name).toUpperCase();
  const details = [formatBytes(node.size, i18n.language), type];
  if (meta?.id === node.id) details.push(`${meta.width} × ${meta.height}`);

  const topbar = (
    <PreviewTopbar
      name={node.name}
      meta={details.filter(Boolean)}
      position={`${index + 1} / ${items.length}${hasMore ? "+" : ""}`}
      nav={kind === "pdf" || kind === "text" ? { onPrev, onNext } : undefined}
      infoOpen={info}
      onInfo={toggleInfo}
      onDownload={download}
      onClose={onClose}
    />
  );

  return (
    <Dialog.Root open onOpenChange={(open) => !open && onClose()}>
      <Dialog.Portal>
        <Dialog.Overlay className="tgd-cinema-overlay" />
        <Dialog.Content
          ref={contentRef}
          className="tgd-cinema"
          data-kind={kind}
          aria-describedby={undefined}
          onOpenAutoFocus={(e) => {
            e.preventDefault();
            opener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
            contentRef.current?.focus({ preventScroll: true });
          }}
          onCloseAutoFocus={(e) => {
            e.preventDefault();
            const back = opener.current?.isConnected ? opener.current : document.querySelector<HTMLElement>("main [role=listbox]");
            back?.focus({ preventScroll: true });
          }}
          onEscapeKeyDown={(e) => {
            // Esc first closes the player's settings menu.
            if (video.current?.closeOverlay()) e.preventDefault();
          }}
          onInteractOutside={(e) => e.preventDefault()}
        >
          <Dialog.Title className="sr-only">{t("preview.title", { name: node.name })}</Dialog.Title>
          <div className="tgd-stage">
            {kind === "video" ? (
              <VideoPreview
                node={node}
                src={src}
                subtitles={findSubtitles(node, siblings)}
                topbar={topbar}
                onPrev={onPrev}
                onNext={onNext}
                onMeta={onMeta}
                onDownload={download}
                handle={video}
              />
            ) : kind === "audio" ? (
              <AudioPreview
                key={node.id}
                node={node}
                src={src}
                topbar={topbar}
                onPrev={onPrev}
                onNext={onNext}
                onDownload={download}
              />
            ) : kind === "pdf" ? (
              <Suspense
                fallback={
                  <div className="tgd-doc">
                    {topbar}
                    <div className="tgd-doc-body">
                      <div className="tgd-loading" role="status">
                        <span className="tgd-spinner" aria-hidden />
                        <span className="sr-only">{t("preview.loading")}</span>
                      </div>
                    </div>
                  </div>
                }
              >
                <PdfPreview key={node.id} node={node} src={src} topbar={topbar} onDownload={download} />
              </Suspense>
            ) : kind === "text" ? (
              <TextPreview key={node.id} node={node} src={src} topbar={topbar} onDownload={download} />
            ) : (
              <PhotoPreview
                node={node}
                src={src}
                preload={preload}
                topbar={topbar}
                onPrev={onPrev}
                onNext={onNext}
                onMeta={onMeta}
                onDownload={download}
              />
            )}
          </div>
          {info && (
            <aside className="tgd-info" aria-label={t("details.title")}>
              <DetailsBody
                target={{ node, location: locationOf(node), selectionCount: 1, selectionBytes: node.size }}
                onClose={() => setInfo(false)}
              />
            </aside>
          )}
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
