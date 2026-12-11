import { ChevronLeft, ChevronRight, Download, ImageOff, Info, Lock, RotateCw, VideoOff, WifiOff, X } from "lucide-react";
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
  infoOpen,
  onInfo,
  onDownload,
  onClose,
}: {
  name: string;
  meta: string[];
  position: string;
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
      <span className="tgd-position" aria-live="polite">
        {position}
      </span>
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
  const Icon = problem === "locked" ? Lock : problem === "network" ? WifiOff : media === "video" ? VideoOff : ImageOff;
  const title =
    problem === "format"
      ? t(media === "video" ? "preview.videoFormatTitle" : "preview.photoFormatTitle")
      : t("preview.loadFailedTitle");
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
