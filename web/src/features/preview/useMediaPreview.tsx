import { Suspense, lazy, useCallback, useEffect, useMemo, useRef, useState, type ComponentType, type ReactNode } from "react";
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
}): { open: (n: DriveNode, opts?: { edit?: boolean }) => void; element: ReactNode } {
  const location = useLocation();
  const navigate = useNavigate();
  const state = location.state as { preview?: Id; edit?: boolean } | null;
  const openId = state?.preview ?? null;
  const openEdit = state?.edit === true;
  const [override, setOverride] = useState<{ openId: Id; node: DriveNode } | null>(null);
  const prevOpenId = useRef<Id | null>(openId);
  useEffect(() => {
    const prev = prevOpenId.current;
    prevOpenId.current = openId;
    if ((prev && !openId) || (openId && override && override.openId !== openId)) {
      setOverride(null);
    }
  }, [openId, override]);
  const media = useMemo(() => items.filter((n) => mediaKind(n) !== null), [items]);
  const activeNode = useMemo(() => {
    if (!openId) return null;
    if (override && override.openId === openId) {
      return media.find((n) => n.id === override.node.id) ?? override.node;
    }
    return media.find((n) => n.id === openId) ?? null;
  }, [openId, override, media]);
  const index = activeNode ? media.findIndex((n) => n.id === activeNode.id) : -1;

  const latest = useRef({ location, navigate, onNavigate });
  latest.current = { location, navigate, onNavigate };
  const closing = useRef(false);
  useEffect(() => {
    closing.current = false;
  }, [openId]);

  const go = useCallback((preview: Id, replace: boolean, edit = false) => {
    const { location: at, navigate: to } = latest.current;
    void to({ pathname: at.pathname, search: at.search }, { replace, state: edit ? { preview, edit } : { preview } });
  }, []);
  const open = useCallback(
    (n: DriveNode, opts?: { edit?: boolean }) => {
      setOverride({ openId: n.id, node: n });
      go(n.id, false, opts?.edit);
    },
    [go],
  );
  const show = useCallback(
    (id: Id) => {
      setOverride(null);
      go(id, true);
      latest.current.onNavigate?.(id);
    },
    [go],
  );
  const onSavedNode = useCallback(
    (saved: DriveNode) => {
      if (openId) setOverride({ openId, node: saved });
    },
    [openId],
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
    activeNode && openId ? (
      <Suspense fallback={<div className="fixed inset-0 z-40 bg-[#0d0f12]" />}>
        <MediaPreviewModal
          node={activeNode}
          sessionKey={openId}
          items={media}
          index={index}
          hasMore={hasMore}
          siblings={items}
          locationOf={locationOf}
          onShow={show}
          onSavedNode={onSavedNode}
          onClose={close}
          initialEdit={openEdit}
        />
      </Suspense>
    ) : null;

  return { open, element };
}
