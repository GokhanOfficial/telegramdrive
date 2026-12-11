import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, type ComponentType, type ReactNode } from "react";
import { useLocation, useNavigate } from "react-router";
import type { DriveNode, Id } from "@/api/types";
import { mediaKind } from "./media";
import { DownloadInstead } from "./parts";
import type { MediaPreviewProps } from "./MediaPreviewModal";

// The lightbox is fetched on first use so plain browsing stays light.
const MediaPreviewModal = lazy<ComponentType<MediaPreviewProps>>(() =>
  import("./MediaPreviewModal").catch(() => ({ default: DownloadInstead })),
);

const rootLocation = () => "/";

/**
 * The preview of a listing. The open file lives in the history entry, so the
 * browser's (or phone's) Back button closes the lightbox.
 */
export function useMediaPreview({
  items,
  hasMore = false,
  loadMore,
  locationOf = rootLocation,
  onNavigate,
}: {
  items: readonly DriveNode[];
  hasMore?: boolean;
  loadMore?: () => void;
  locationOf?: (n: DriveNode) => string;
  /** Called when the viewer moves to another file, to follow along in the list. */
  onNavigate?: (id: Id) => void;
}): { open: (n: DriveNode) => void; element: ReactNode } {
  const location = useLocation();
  const navigate = useNavigate();
  const openId = (location.state as { preview?: Id } | null)?.preview ?? null;
  const media = useMemo(() => items.filter((n) => mediaKind(n) !== null), [items]);
  const index = openId ? media.findIndex((n) => n.id === openId) : -1;

  const latest = useRef({ location, navigate, onNavigate });
  latest.current = { location, navigate, onNavigate };
  const closing = useRef(false);
  useEffect(() => {
    closing.current = false;
  }, [openId]);

  const go = useCallback((preview: Id, replace: boolean) => {
    const { location: at, navigate: to } = latest.current;
    void to({ pathname: at.pathname, search: at.search }, { replace, state: { preview } });
  }, []);
  const open = useCallback((n: DriveNode) => go(n.id, false), [go]);
  const show = useCallback(
    (id: Id) => {
      go(id, true);
      latest.current.onNavigate?.(id);
    },
    [go],
  );
  const close = useCallback(() => {
    // Esc held down must not walk further back through history.
    if (closing.current) return;
    closing.current = true;
    const { location: at, navigate: to } = latest.current;
    const idx = (window.history.state as { idx?: number } | null)?.idx;
    if (typeof idx === "number" && idx <= 0) {
      void to({ pathname: at.pathname, search: at.search }, { replace: true, state: null });
      return;
    }
    void to(-1);
  }, []);

  // Near the end of a paged listing, fetch on so Next keeps going.
  const nearEnd = index >= 0 && index >= media.length - 3;
  useEffect(() => {
    if (nearEnd && hasMore) loadMore?.();
  }, [nearEnd, hasMore, loadMore, items.length]);

  const element =
    index >= 0 ? (
      <Suspense fallback={<div className="fixed inset-0 z-40 bg-[#0d0f12]" />}>
        <MediaPreviewModal
          items={media}
          index={index}
          hasMore={hasMore}
          siblings={items}
          locationOf={locationOf}
          onShow={show}
          onClose={close}
        />
      </Suspense>
    ) : null;

  return { open, element };
}
