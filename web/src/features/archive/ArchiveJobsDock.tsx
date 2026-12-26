import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ChevronDown, FileArchive, FolderOpen, PackageOpen, X } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router";
import { archiveJobs } from "@/api/endpoints";
import { errorCodeMessage, errorMessage } from "@/api/errors";
import type { ArchiveJob } from "@/api/types";
import { archiveDockVisible, useArchiveDockVisible } from "@/app/commands";
import { invalidateAndBroadcast } from "@/app/tabSync";
import { IconButton, ProgressBar } from "@/components/ui/controls";
import { toast } from "@/components/ui/toast";
import { cn } from "@/lib/cn";
import { formatBytes, formatNumber } from "@/lib/format";
import { ARCHIVE_JOBS_KEY } from "./keys";

const POLL_MS = 1500;
const isActive = (j: ArchiveJob) => j.state === "queued" || j.state === "running";

/** Explorer caches that show extracted or created files. */
const EXPLORER_KEYS = [["children"], ["node"], ["tree"], ["storage"], ["me"], ["recent"], ["search"], ["trash"]] as const;

/** Server-side extract / compress jobs, above the transfers panel. */
export function ArchiveJobsDock() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const visible = useArchiveDockVisible();
  const [collapsed, setCollapsed] = useState(false);
  const list = useQuery({
    queryKey: ARCHIVE_JOBS_KEY,
    queryFn: ({ signal }) => archiveJobs.list(signal),
    refetchInterval: (q) => (q.state.data?.jobs.some(isActive) ? POLL_MS : false),
  });
  const jobs = list.data?.jobs ?? [];
  const active = jobs.filter(isActive);

  // Refresh listings whenever a job finishes (an extraction that fails moves
  // its folder to the trash, so that counts too).
  const finished = jobs.length - active.length;
  const prevFinished = useRef<number | undefined>(undefined);
  useEffect(() => {
    if (!list.data) return;
    if (prevFinished.current !== undefined && finished > prevFinished.current) {
      invalidateAndBroadcast(qc, EXPLORER_KEYS);
    }
    prevFinished.current = finished;
  }, [finished, list.data, qc]);

  useEffect(() => {
    if (active.length > 0) setCollapsed(false);
  }, [active.length]);

  if (!visible || jobs.length === 0) return null;

  const failed = jobs.filter((j) => j.state === "failed").length;
  const title =
    active.length > 0
      ? t("archiveJobs.dock.working", { count: active.length })
      : failed > 0
        ? t("archiveJobs.dock.failed", { count: failed })
        : t("archiveJobs.dock.done", { count: jobs.length });

  const clearFinished = async () => {
    try {
      await Promise.all(jobs.filter((j) => !isActive(j)).map((j) => archiveJobs.remove(j.id)));
    } catch (e) {
      toast.error(errorMessage(e, t));
    }
    void qc.invalidateQueries({ queryKey: ARCHIVE_JOBS_KEY });
  };

  return (
    <section
      aria-label={t("archiveJobs.dock.label")}
      className="anim-pop w-[min(380px,calc(100vw-2rem))] overflow-hidden rounded-2xl border border-line bg-raised shadow-pop"
    >
      <header className="flex h-12 items-center gap-2 border-b border-line bg-shelf pr-2 pl-4">
        <div className="min-w-0 flex-1 truncate text-sm font-semibold">{title}</div>
        <IconButton label={collapsed ? t("transfers.expand") : t("transfers.collapse")} size="sm" onClick={() => setCollapsed((c) => !c)}>
          <ChevronDown className={cn("size-4 transition-transform", collapsed && "rotate-180")} />
        </IconButton>
        <IconButton
          label={active.length ? t("transfers.hide") : t("transfers.clear")}
          size="sm"
          onClick={() => (active.length ? archiveDockVisible.set(false) : void clearFinished())}
        >
          <X className="size-4" />
        </IconButton>
      </header>
      {!collapsed && (
        <ul className="scroll-thin max-h-[260px] divide-y divide-line overflow-y-auto">
          {jobs.map((j) => (
            <JobRow key={j.id} job={j} />
          ))}
        </ul>
      )}
    </section>
  );
}

function JobRow({ job: j }: { job: ArchiveJob }) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const lang = i18n.language;
  const active = isActive(j);
  const name = j.kind === "extract" ? j.source_name : (j.target_name ?? j.source_name);
  const Icon = j.kind === "extract" ? PackageOpen : FileArchive;

  const refresh = () => void qc.invalidateQueries({ queryKey: ARCHIVE_JOBS_KEY });
  const act = async (fn: () => Promise<unknown>) => {
    try {
      await fn();
    } catch (e) {
      toast.error(errorMessage(e, t));
    }
    refresh();
  };

  const counts =
    j.entries_total !== null
      ? t("archiveJobs.dock.entries", { done: formatNumber(j.entries_done, lang), total: formatNumber(j.entries_total, lang) })
      : null;
  const bytes =
    j.bytes_total !== null
      ? `${formatBytes(j.bytes_done, lang)} / ${formatBytes(j.bytes_total, lang)}`
      : j.bytes_done > 0
        ? formatBytes(j.bytes_done, lang)
        : null;

  let status: string;
  switch (j.state) {
    case "queued":
      status = t("archiveJobs.dock.queued");
      break;
    case "running":
      status = [counts, bytes].filter(Boolean).join(" · ") || t("archiveJobs.dock.starting");
      break;
    case "succeeded":
      status =
        j.kind === "extract"
          ? t("archiveJobs.dock.extracted", { count: j.entries_done, n: formatNumber(j.entries_done, lang) }) +
            (j.entries_skipped > 0 ? ` · ${t("archiveJobs.dock.skipped", { count: j.entries_skipped, n: formatNumber(j.entries_skipped, lang) })}` : "")
          : t("archiveJobs.dock.compressed", { size: formatBytes(j.bytes_done, lang) });
      break;
    case "canceled":
      status = t("archiveJobs.dock.canceled");
      break;
    default:
      status = j.error ? errorCodeMessage(j.error.code, t) : t("errors.unknown");
  }

  const openTarget = () => {
    const folder = j.kind === "extract" ? j.target_id : j.parent_id;
    if (folder) navigate(`/files/${folder}`);
  };

  return (
    <li className="flex items-center gap-3 px-4 py-2.5">
      <Icon className={cn("size-5 shrink-0", j.state === "failed" ? "text-danger" : "text-ink-3")} />
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm" title={name}>
          {name}
        </div>
        <div className={cn("truncate text-2xs tabular", j.state === "failed" ? "text-danger" : "text-ink-2")} title={status}>
          {status}
        </div>
        {j.state === "running" && (
          <ProgressBar
            className="mt-1.5"
            value={j.bytes_total ? j.bytes_done : j.entries_done}
            max={j.bytes_total || j.entries_total || 1}
            indeterminate={!j.bytes_total && !j.entries_total}
            label={name}
          />
        )}
      </div>
      {active ? (
        <IconButton label={t("archiveJobs.dock.cancel")} size="sm" onClick={() => void act(() => archiveJobs.cancel(j.id))}>
          <X className="size-4" />
        </IconButton>
      ) : (
        <>
          {j.state === "succeeded" && (j.target_id || j.kind === "compress") && (
            <IconButton label={t("archiveJobs.dock.open")} size="sm" onClick={openTarget}>
              <FolderOpen className="size-4" />
            </IconButton>
          )}
          <IconButton label={t("archiveJobs.dock.dismiss")} size="sm" onClick={() => void act(() => archiveJobs.remove(j.id))}>
            <X className="size-4" />
          </IconButton>
        </>
      )}
    </li>
  );
}
