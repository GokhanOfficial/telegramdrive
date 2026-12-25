import { useQuery } from "@tanstack/react-query";
import { AlertCircle, AlertTriangle, Bot, Check, CircleSlash, Clock, FolderOpen, RotateCcw, Sparkles, UserRound, X } from "lucide-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router";
import { accounts } from "@/api/endpoints";
import { errorCodeMessage } from "@/api/errors";
import type { AccountStatus } from "@/api/types";
import { FileIcon } from "@/components/FileIcon";
import { Button, IconButton, ProgressBar, Ring, Tooltip } from "@/components/ui/controls";
import { toast } from "@/components/ui/toast";
import { cn } from "@/lib/cn";
import { formatBytes, formatDuration, formatSpeed, nextFreeName } from "@/lib/format";
import { canRetry, isActive, type UploadView } from "@/upload/manager";
import { useUploadManager } from "@/upload/UploadProvider";

/** Re-renders every second while `active`. */
export function useNow(active: boolean): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!active) return;
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, [active]);
  return now;
}

export function useAccountStatus(enabled: boolean) {
  return useQuery({
    queryKey: ["accounts-status"],
    queryFn: ({ signal }) => accounts.status(signal),
    enabled,
    refetchInterval: enabled ? 10_000 : false,
    staleTime: 5_000,
  });
}

/** Aggregate progress for a header line. */
export function summarize(list: UploadView[]) {
  const active = list.filter(isActive);
  const size = active.reduce((s, u) => s + u.size, 0);
  const sent = active.reduce((s, u) => s + u.sent, 0);
  const speed = active.reduce((s, u) => s + u.speed, 0);
  const eta = speed > 0 ? (size - sent) / speed : null;
  return { active, size, sent, speed, eta };
}

const WAIT_KEYS: Record<string, "flood" | "busy" | "account" | "reconcile" | "vault" | "network"> = {
  flood_wait: "flood",
  upload_busy: "busy",
  account_unavailable: "account",
  upload_outcome_pending: "reconcile",
  vault_pending: "vault",
};

function StatusLine({ u, now }: { u: UploadView; now: number }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  if (u.waitUntil) {
    const secs = Math.max(0, (u.waitUntil - now) / 1000);
    const kind = (u.waitReason && WAIT_KEYS[u.waitReason]) || "network";
    return (
      <span className="inline-flex items-center gap-1.5 text-warn">
        <Clock className="size-3" />
        {t(`transfers.wait.${kind}`, { time: formatDuration(secs) })}
      </span>
    );
  }
  switch (u.state) {
    case "queued":
      return <>{t("transfers.state.queued")}</>;
    case "hashing":
      return <>{t("transfers.state.hashing", { pct: u.size ? Math.floor((u.hashed / u.size) * 100) : 0 })}</>;
    case "creating":
      return <>{t("transfers.state.creating")}</>;
    case "copying":
      return <>{t("transfers.state.copying")}</>;
    case "finishing":
      return <>{t("transfers.state.finishing")}</>;
    case "uploading": {
      const left = u.speed > 0 ? (u.size - u.sent) / u.speed : null;
      return (
        <span className="tabular">
          {t("transfers.progress", { sent: formatBytes(u.sent, lang), size: formatBytes(u.size, lang) })}
          {u.speed > 0 && ` · ${formatSpeed(u.speed, lang)}`}
          {left !== null && left > 1 && ` · ${t("transfers.left", { time: formatDuration(left) })}`}
        </span>
      );
    }
    case "needs_file":
      return <span className="text-warn">{t("transfers.state.needsFile")}</span>;
    case "done":
      return u.deduplicated ? (
        <span className="inline-flex items-center gap-1 text-ok">
          <Sparkles className="size-3" /> {t("transfers.state.dedup")}
        </span>
      ) : (
        <span className="text-ok">{t("transfers.state.done", { size: formatBytes(u.size, lang) })}</span>
      );
    case "canceled":
      return <>{t("transfers.state.canceled")}</>;
    case "error":
      return <span className="text-danger">{errorCodeMessage(u.error ?? "unknown", t)}</span>;
  }
}

function Lead({ u }: { u: UploadView }) {
  const ratio = u.size > 0 ? u.sent / u.size : u.state === "done" ? 1 : 0;
  if (u.state === "done")
    return (
      <span className="inline-flex size-7 items-center justify-center rounded-full bg-[color-mix(in_srgb,var(--ok)_14%,transparent)] text-ok">
        <Check className="size-4" strokeWidth={2.4} />
      </span>
    );
  if (u.state === "error")
    return (
      <span className="inline-flex size-7 items-center justify-center rounded-full bg-danger-soft text-danger">
        <AlertCircle className="size-4" />
      </span>
    );
  if (u.state === "canceled")
    return (
      <span className="inline-flex size-7 items-center justify-center text-ink-3">
        <CircleSlash className="size-4" />
      </span>
    );
  if (u.state === "needs_file") return <FileIcon node={{ kind: "file", name: u.name, mime: "" }} />;
  if (u.state === "hashing") return <Ring value={u.size ? u.hashed / u.size : 0} size={26} tone="ok" />;
  return <Ring value={ratio} size={26} tone={u.waitUntil ? "warn" : "accent"} />;
}

function AccountChip({ u }: { u: UploadView }) {
  const { t } = useTranslation();
  if (!u.account || !isActive(u)) return null;
  const Icon = u.account.kind === "bot" ? Bot : UserRound;
  return (
    <Tooltip label={t("transfers.account", { label: u.account.label || u.account.id })}>
      <span className="inline-flex max-w-28 items-center gap-1 truncate rounded-full bg-hover px-1.5 py-px text-2xs text-ink-2">
        <Icon className="size-3 shrink-0" />
        <span className="truncate">{u.account.label || u.account.id}</span>
      </span>
    </Tooltip>
  );
}

export function TransferRow({ u, now, dense }: { u: UploadView; now: number; dense?: boolean }) {
  const { t } = useTranslation();
  const m = useUploadManager();
  const navigate = useNavigate();
  const picker = useRef<HTMLInputElement>(null);
  return (
    <li className={cn("group grid grid-cols-[28px_minmax(0,1fr)_auto] items-center gap-3", dense ? "px-3 py-2" : "px-4 py-3")}>
      <Lead u={u} />
      <div className="min-w-0">
        <div className="flex min-w-0 items-center gap-2">
          <span className="truncate text-sm" title={u.relDir ? `${u.relDir}/${u.name}` : u.name}>
            {u.name}
          </span>
          {!dense && <AccountChip u={u} />}
        </div>
        <div className="mt-0.5 truncate text-xs text-ink-2">
          {u.relDir && !dense && <span className="mr-1.5 text-ink-3">{u.relDir}/</span>}
          <StatusLine u={u} now={now} />
        </div>
        {!dense && u.state === "uploading" && u.parts.length > 1 && (
          <div className="mt-1.5 flex gap-1" aria-hidden>
            {u.parts.map((p) => (
              <div key={p.no} className="h-1 flex-1 overflow-hidden rounded-full bg-line">
                <div className="h-full bg-accent transition-[width] duration-300" style={{ width: `${((p.confirmed + p.inflight) / p.size) * 100}%` }} />
              </div>
            ))}
          </div>
        )}
      </div>
      <div className="flex items-center gap-0.5">
        {u.state === "done" && u.node && (
          <IconButton
            label={t("transfers.showInFolder")}
            size="sm"
            className="opacity-0 group-hover:opacity-100 focus-visible:opacity-100"
            onClick={() => navigate(u.node!.parent_id && u.node!.parent_id !== "0" ? `/files/${u.node!.parent_id}` : "/files")}
          >
            <FolderOpen className="size-4" />
          </IconButton>
        )}
        {u.state === "error" && u.error === "name_conflict" && (
          <Button size="sm" variant="ghost" onClick={() => m.retryAs(u.key, nextFreeName(u.name, () => false))}>
            {t("transfers.keepBoth")}
          </Button>
        )}
        {canRetry(u) && u.error !== "name_conflict" && (
          <IconButton label={t("common.retry")} size="sm" onClick={() => m.retry(u.key)}>
            <RotateCcw className="size-4" />
          </IconButton>
        )}
        {u.state === "needs_file" && (
          <>
            <Button size="sm" variant="ghost" onClick={() => picker.current?.click()}>
              {t("transfers.resume")}
            </Button>
            <input
              ref={picker}
              type="file"
              hidden
              onChange={(e) => {
                const files = e.currentTarget.files;
                if (files?.length && m.resumeWith(Array.from(files)) === 0) toast.error(t("transfers.resumeMismatch", { name: u.name }));
                e.currentTarget.value = "";
              }}
            />
          </>
        )}
        {(isActive(u) || u.state === "needs_file") && (
          <IconButton label={t("common.cancel")} size="sm" onClick={() => m.cancel(u.key)}>
            <X className="size-4" />
          </IconButton>
        )}
        {(u.state === "error" || u.state === "canceled" || u.state === "done") && (
          <IconButton label={t("transfers.dismiss")} size="sm" className="opacity-0 group-hover:opacity-100 focus-visible:opacity-100" onClick={() => m.dismiss(u.key)}>
            <X className="size-4" />
          </IconButton>
        )}
      </div>
    </li>
  );
}

function AccountMeter({ a, now }: { a: AccountStatus; now: number }) {
  const { t, i18n } = useTranslation();
  const paused = a.paused_until ? new Date(a.paused_until).getTime() - now : 0;
  const ratio = a.daily_quota > 0 ? a.used_today / a.daily_quota : 0;
  const left = Math.max(0, a.daily_quota - a.used_today);
  const usable = a.kind === "bot" || a.premium;
  const missingChannel = a.enabled && usable && a.channels_total > 0 && a.channels_accessible < a.channels_total;
  const showUsername = Boolean(a.username && a.username.toLowerCase() !== (a.label || "").toLowerCase());
  const Icon = a.kind === "bot" ? Bot : UserRound;
  return (
    <div className="flex min-w-0 flex-col">
      <div className="flex items-center gap-1.5 text-xs">
        <Icon className="size-3.5 shrink-0 text-ink-3" />
        <span className={cn("truncate", a.enabled ? "text-ink" : "text-ink-3 line-through")} title={a.label || a.username || a.id}>
          {a.label || a.username || a.id}
        </span>
        {a.active_parts > 0 && <span className="ml-auto size-1.5 shrink-0 rounded-full bg-accent anim-pulse" aria-label={t("transfers.accountBusy")} />}
      </div>
      {showUsername && (
        <div className="truncate pl-5 text-2xs text-ink-3" title={`@${a.username}`}>
          @{a.username}
        </div>
      )}
      <div className="mt-auto pt-1.5">
        <ProgressBar value={a.used_today} max={a.daily_quota} tone={paused > 0 || missingChannel ? "warn" : ratio > 0.9 ? "danger" : "accent"} label={a.label || a.username || a.id} />
      </div>
      <div className="mt-1 truncate text-2xs text-ink-2 tabular">
        {paused > 0 ? (
          <span className="text-warn">{t("transfers.floodWait", { time: formatDuration(paused / 1000) })}</span>
        ) : missingChannel ? (
          <Tooltip label={t("transfers.missingChannelHint")}>
            <span className="inline-flex items-center gap-1 text-warn">
              <AlertTriangle className="size-3 shrink-0" />
              {a.channels_accessible === 0
                ? t("transfers.noChannelAccess")
                : `${t("transfers.partialChannelAccess", { accessible: a.channels_accessible, total: a.channels_total })} · ${t("transfers.quotaLeft", { left: formatBytes(left, i18n.language) })}`}
            </span>
          </Tooltip>
        ) : (
          t("transfers.quotaLeft", { left: formatBytes(left, i18n.language) })
        )}
      </div>
    </div>
  );
}

export function AccountQuotas({ enabled, columns = 3, title }: { enabled: boolean; columns?: number; title?: ReactNode }) {
  const { t } = useTranslation();
  const q = useAccountStatus(enabled);
  const list = q.data?.accounts ?? [];
  const now = useNow(enabled && list.some((a) => a.paused_until));
  if (!enabled || list.length === 0) return null;
  return (
    <div>
      {title}
      <div className="grid gap-x-4 gap-y-3" style={{ gridTemplateColumns: `repeat(${Math.min(columns, list.length)}, minmax(0, 1fr))` }}>
        {list.map((a) => (
          <AccountMeter key={a.id} a={a} now={now} />
        ))}
      </div>
      <p className="sr-only">{t("transfers.quotaHelp")}</p>
    </div>
  );
}

