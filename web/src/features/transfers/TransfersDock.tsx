import { ChevronDown, X } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { IconButton } from "@/components/ui/controls";
import { dockVisible, useDockVisible } from "@/app/commands";
import { cn } from "@/lib/cn";
import { formatDuration } from "@/lib/format";
import { isActive } from "@/upload/manager";
import { useUploadManager, useUploads } from "@/upload/UploadProvider";
import { AccountQuotas, summarize, TransferRow, useNow } from "./parts";

/** Bottom-right transfers panel (desktop). Collapses to its header. */
export function TransfersDock() {
  const { t } = useTranslation();
  const list = useUploads();
  const m = useUploadManager();
  const [collapsed, setCollapsed] = useState(false);
  const visible = useDockVisible();
  const { active, eta } = summarize(list);
  const now = useNow(list.some((u) => u.waitUntil) || active.length > 0);
  const prevActive = useRef(active.length);

  // New uploads bring the panel back after it was dismissed.
  useEffect(() => {
    if (active.length > prevActive.current) {
      dockVisible.set(true);
      setCollapsed(false);
    }
    prevActive.current = active.length;
  }, [active.length]);

  // Once everything has finished cleanly, fold down to the header so the
  // panel stops covering the file list. Failures stay open for attention.
  const allClean = list.length > 0 && list.every((u) => u.state === "done" || u.state === "canceled");
  useEffect(() => {
    if (!allClean) return;
    const id = setTimeout(() => setCollapsed(true), 4000);
    return () => clearTimeout(id);
  }, [allClean]);

  if (list.length === 0 || !visible) return null;
  const waiting = list.filter((u) => u.state === "needs_file").length;
  const failed = list.filter((u) => u.state === "error").length;
  const done = list.filter((u) => u.state === "done").length;
  const title =
    active.length > 0
      ? t("transfers.uploading", { count: active.length })
      : failed > 0
        ? t("transfers.failed", { count: failed })
        : waiting > 0
          ? t("transfers.interrupted", { count: waiting })
          : t("transfers.complete", { count: done });

  // Most relevant first: active, then waiting/failed, then finished.
  const rank = (s: string) => (s === "uploading" || s === "hashing" || s === "creating" || s === "copying" || s === "finishing" ? 0 : s === "queued" ? 1 : s === "error" || s === "needs_file" ? 2 : 3);
  const sorted = [...list].sort((a, b) => rank(a.state) - rank(b.state));

  return (
    <section
      aria-label={t("nav.transfers")}
      className="anim-pop hidden w-[380px] overflow-hidden rounded-2xl border border-line bg-raised shadow-pop md:block"
    >
      <header className="flex h-12 items-center gap-2 border-b border-line bg-shelf pr-2 pl-4">
        <div className="min-w-0 flex-1">
          <div className="truncate text-sm font-semibold">{title}</div>
          {active.length > 0 && eta !== null && (
            <div className="text-2xs text-ink-2 tabular">{t("transfers.left", { time: formatDuration(eta) })}</div>
          )}
        </div>
        <IconButton label={collapsed ? t("transfers.expand") : t("transfers.collapse")} size="sm" onClick={() => setCollapsed((c) => !c)}>
          <ChevronDown className={cn("size-4 transition-transform", collapsed && "rotate-180")} />
        </IconButton>
        <IconButton
          label={active.length ? t("transfers.hide") : t("transfers.clear")}
          size="sm"
          onClick={() => {
            if (active.length || waiting || failed) {
              dockVisible.set(false);
            } else {
              m.clearFinished();
            }
          }}
        >
          <X className="size-4" />
        </IconButton>
      </header>
      {!collapsed && (
        <>
          <ul className="scroll-thin max-h-[300px] divide-y divide-line overflow-y-auto">
            {sorted.slice(0, 200).map((u) => (
              <TransferRow key={u.key} u={u} now={now} dense />
            ))}
          </ul>
          {list.some(isActive) && (
            <div className="scroll-thin max-h-[220px] overflow-y-auto border-t border-line bg-shelf px-4 pt-3 pb-3.5">
              <AccountQuotas enabled columns={2} />
            </div>
          )}
        </>
      )}
    </section>
  );
}
