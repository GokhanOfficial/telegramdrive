import { ChevronLeft, ChevronRight, Download, FileArchive, FileX2, ImageOff, Info, Lock, RotateCw, VideoOff, VolumeX, WifiOff, X } from "lucide-react";
import { useEffect, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { downloadNodes } from "@/features/explorer/actions";
import { keepKeys } from "./keys";
import type { LoadProblem, MediaKind } from "./media";

export function CinemaButton({
  label,
  onClick,
  children,
  pressed,
  disabled,
  className = "tgd-btn",
}: {
  label: string;
  onClick: () => void;
  children: ReactNode;
  pressed?: boolean;
  disabled?: boolean;
  className?: string;
}) {
  return (
    <button
      type="button"
      className={className}
      aria-label={label}
      aria-pressed={pressed}
      title={label}
      disabled={disabled}
      onClick={onClick}
      onKeyDown={keepKeys}
    >
      {children}
    </button>
  );
}

export function PreviewTopbar({
  name,
  meta,
  position,
  nav,
  infoOpen,
  onInfo,
  onDownload,
  onClose,
}: {
  name: string;
  meta: string[];
  position: string;
  /** Previous / next file buttons, for viewers whose stage has no arrows. */
  nav?: { onPrev?: () => void; onNext?: () => void };
  infoOpen: boolean;
  onInfo: () => void;
  onDownload: () => void;
  onClose: () => void;
}) {
  const { t } = useTranslation();
  return (
    <header className="tgd-topbar">
      <CinemaButton label={t("preview.close")} onClick={onClose}>
        <X />
      </CinemaButton>
      <div className="tgd-topbar-text">
        <div className="tgd-topbar-title" title={name}>
          {name}
        </div>
        <div className="tgd-topbar-meta">
          {meta.map((m) => (
            <span key={m}>{m}</span>
          ))}
        </div>
      </div>
      {nav && (
        <CinemaButton label={t("preview.previousFile")} onClick={() => nav.onPrev?.()} disabled={!nav.onPrev}>
          <ChevronLeft />
        </CinemaButton>
      )}
      <span className="tgd-position" aria-live="polite">
        {position}
      </span>
      {nav && (
        <CinemaButton label={t("preview.nextFile")} onClick={() => nav.onNext?.()} disabled={!nav.onNext}>
          <ChevronRight />
        </CinemaButton>
      )}
      <CinemaButton label={t("actions.download")} onClick={onDownload}>
        <Download />
      </CinemaButton>
      <CinemaButton label={t("preview.info")} onClick={onInfo} pressed={infoOpen}>
        <Info />
      </CinemaButton>
    </header>
  );
}

export function SideArrows({ onPrev, onNext }: { onPrev?: () => void; onNext?: () => void }) {
  const { t } = useTranslation();
  return (
    <>
      {onPrev && (
        <CinemaButton label={t("preview.previous")} onClick={onPrev} className="tgd-arrow tgd-arrow-prev">
          <ChevronLeft />
        </CinemaButton>
      )}
      {onNext && (
        <CinemaButton label={t("preview.next")} onClick={onNext} className="tgd-arrow tgd-arrow-next">
          <ChevronRight />
        </CinemaButton>
      )}
    </>
  );
}

const FORMAT_ICONS = { photo: ImageOff, video: VideoOff, audio: VolumeX, pdf: FileX2, text: FileX2, archive: FileArchive };
const FORMAT_TITLES = {
  photo: "preview.photoFormatTitle",
  video: "preview.videoFormatTitle",
  audio: "preview.audioFormatTitle",
  pdf: "preview.pdfFormatTitle",
  text: "preview.textFormatTitle",
  archive: "preview.archiveFormatTitle",
} as const;

export function PreviewFailure({
  media,
  problem,
  onDownload,
  onRetry,
}: {
  media: MediaKind;
  problem: LoadProblem;
  onDownload: () => void;
  onRetry?: () => void;
}) {
  const { t } = useTranslation();
  const Icon = problem === "locked" ? Lock : problem === "network" ? WifiOff : FORMAT_ICONS[media];
  const title = problem === "format" ? t(FORMAT_TITLES[media]) : t("preview.loadFailedTitle");
  const body =
    problem === "format"
      ? t("preview.formatBody")
      : problem === "locked"
        ? t("preview.lockedBody")
        : problem === "session"
          ? t("preview.sessionBody")
          : t("preview.networkBody");
  return (
    <div className="tgd-failure" role="alert">
      <Icon className="tgd-failure-icon" aria-hidden />
      <h2>{title}</h2>
      <p>{body}</p>
      <div className="tgd-failure-actions">
        <CinemaButton label={t("actions.download")} onClick={onDownload} className="tgd-pill tgd-pill-primary">
          <Download aria-hidden />
          {t("actions.download")}
        </CinemaButton>
        {onRetry && (
          <CinemaButton label={t("common.retry")} onClick={onRetry} className="tgd-pill">
            <RotateCw aria-hidden />
            {t("common.retry")}
          </CinemaButton>
        )}
      </div>
    </div>
  );
}

/** The lightbox chunk is gone (new deploy, offline): fall back to downloading. */
export function DownloadInstead({
  items,
  index,
  onClose,
}: {
  items: Parameters<typeof downloadNodes>[0];
  index: number;
  onClose: () => void;
}) {
  const node = items[index]!;
  useEffect(() => {
    downloadNodes([node]);
    onClose();
  }, [node, onClose]);
  return null;
}
