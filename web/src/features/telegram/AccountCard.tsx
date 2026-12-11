import { useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, Bot, MoreHorizontal, Pencil, RefreshCw, Trash2, UserRound } from "lucide-react";
import { useTranslation } from "react-i18next";
import type { AccountsApi } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { AdminAccount, Id } from "@/api/types";
import { Badge, Button, IconButton, Notice, ProgressBar, Switch } from "@/components/ui/controls";
import { DropdownMenu } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { formatBytes, formatDuration, formatRelative } from "@/lib/format";
import { invalidateTelegram } from "./invalidate";

export function AccountCard({
  api,
  a,
  now,
  onEdit,
  onDelete,
  showOwner,
  currentUserId,
  onCheck,
  checking,
}: {
  api: AccountsApi;
  a: AdminAccount;
  now: number;
  onEdit: () => void;
  onDelete: () => void;
  /** Administration lists every user's accounts, so each card names its owner. */
  showOwner?: boolean;
  currentUserId?: Id;
  onCheck?: () => void;
  checking?: boolean;
}) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const lang = i18n.language;
  const paused = a.paused_until ? new Date(a.paused_until).getTime() - now : 0;
  const usable = a.kind === "bot" || a.premium;
  const missingChannels = a.enabled && usable && a.missing_channels.length > 0;
  const Icon = a.kind === "bot" ? Bot : UserRound;
  const name = a.label || a.username || a.id;
  return (
    <li className="flex min-w-0 flex-col gap-3 rounded-xl border border-line bg-raised p-4">
      <div className="flex items-start gap-3">
        <span className="inline-flex size-9 shrink-0 items-center justify-center rounded-full bg-hover text-ink-2">
          <Icon className="size-[18px]" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <span className="truncate text-sm font-medium">{name}</span>
            {a.premium && <Badge tone="accent">{t("accounts.premium")}</Badge>}
            {!usable && <Badge tone="warn">{t("accounts.downloadOnly")}</Badge>}
            {showOwner && a.owner_username && (
              <Badge className="max-w-full">
                <UserRound className="size-3 shrink-0" aria-hidden />
                <span className="truncate">
                  {t(a.owner_user_id === currentUserId ? "accounts.ownerYou" : "accounts.owner", { name: a.owner_username })}
                </span>
              </Badge>
            )}
          </div>
          <div className="truncate text-xs text-ink-2">
            {a.kind === "bot" ? t("accounts.bot") : t("accounts.userSession")}
            {a.username && ` · @${a.username}`}
            {a.telegram_id !== null && <span className="ml-1 font-mono text-ink-3">#{a.telegram_id}</span>}
          </div>
        </div>
        <Switch
          checked={a.enabled}
          label={`${a.enabled ? t("accounts.enabled") : t("accounts.disabled")} · ${name}`}
          onCheckedChange={async (v) => {
            try {
              await api.update(a.id, { enabled: v });
            } catch (e) {
              toast.error(errorMessage(e, t));
            } finally {
              invalidateTelegram(qc);
            }
          }}
        />
        <DropdownMenu
          align="end"
          trigger={
            <IconButton label={t("browser.actionsFor", { name })} size="sm">
              <MoreHorizontal className="size-4" />
            </IconButton>
          }
          entries={[
            { key: "edit", label: t("accounts.edit"), icon: <Pencil className="size-4" />, onSelect: onEdit },
            "separator",
            { key: "delete", label: t("accounts.remove"), icon: <Trash2 className="size-4" />, danger: true, onSelect: onDelete },
          ]}
        />
      </div>
      <div>
        <div className="mb-1 flex items-baseline justify-between gap-2 text-xs text-ink-2 tabular">
          <span>{t("accounts.today", { used: formatBytes(a.used_today, lang), total: formatBytes(a.daily_quota, lang) })}</span>
          {a.active_parts > 0 && <span className="text-accent">{t("accounts.activeParts", { count: a.active_parts })}</span>}
        </div>
        <ProgressBar value={a.used_today} max={a.daily_quota} tone={paused > 0 ? "warn" : a.used_today / Math.max(1, a.daily_quota) > 0.9 ? "danger" : "accent"} label={name} />
      </div>
      <div className="flex flex-wrap gap-x-4 gap-y-1 text-2xs text-ink-3 tabular">
        <span>{t("accounts.rpsShort", { n: a.rps })}</span>
        <span>{t("accounts.parallelShort", { n: a.max_concurrent_parts })}</span>
        {usable && a.channels_total > 0 && (
          <span className={missingChannels ? "text-warn" : undefined}>
            {t("accounts.channelsCount", { accessible: a.channels_accessible, total: a.channels_total })}
          </span>
        )}
        {a.has_custom_api_credentials && <span>{t("apiCredentials.badge", { id: a.custom_app_id ?? "—" })}</span>}
        <span>{t("accounts.added", { when: formatRelative(a.created_at, lang) })}</span>
      </div>
      {missingChannels && (
        <Notice
          tone="warn"
          action={
            onCheck && (
              <Button size="sm" variant="secondary" icon={<RefreshCw className="size-3.5" />} loading={checking} onClick={onCheck}>
                {t("channels.checkAccess")}
              </Button>
            )
          }
        >
          {t("accounts.missingChannels", {
            channels: a.missing_channels.map((c) => c.title || String(c.telegram_id)).join(", "),
            account: a.username ? `@${a.username}` : name,
          })}
        </Notice>
      )}
      {paused > 0 && <Notice tone="warn">{t("transfers.floodWait", { time: formatDuration(paused / 1000) })}</Notice>}
      {a.last_error && (
        <p className="flex items-start gap-1.5 text-xs text-danger">
          <AlertTriangle className="mt-px size-3.5 shrink-0" />
          <span className="min-w-0 break-words">{a.last_error}</span>
        </p>
      )}
    </li>
  );
}
