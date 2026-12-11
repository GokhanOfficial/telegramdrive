import { useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, CheckCircle2, ExternalLink, RefreshCw, Unlink } from "lucide-react";
import { useTranslation } from "react-i18next";
import { errorMessage } from "@/api/errors";
import type { Channel, ChannelAccountRef, Id } from "@/api/types";
import { Badge, IconButton, Switch } from "@/components/ui/controls";
import { ConfirmDialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { cn } from "@/lib/cn";
import { formatNumber } from "@/lib/format";
import { invalidateTelegram } from "./invalidate";

function accountName(a: ChannelAccountRef): string {
  const label = a.label || a.id;
  if (!a.username) return label;
  return a.username.toLowerCase() === (a.label || "").toLowerCase() ? `@${a.username}` : `${label} (@${a.username})`;
}

/**
 * One storage channel. Administration passes `showOwner`; a user's own list
 * passes `onCheck`, which also turns on the explicit "ready" state.
 */
export function ChannelRow({
  c,
  update,
  onRemove,
  showOwner,
  onCheck,
  checking,
}: {
  c: Channel;
  update: (id: Id, body: { active: boolean }) => Promise<unknown>;
  onRemove: () => void;
  showOwner?: boolean;
  onCheck?: () => void;
  checking?: boolean;
}) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const self = !!onCheck;
  const noAccess = self && c.admin_accounts === 0;
  const missing = c.missing_accounts.length > 0;
  return (
    <li
      className={cn(
        "grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 px-4 py-3",
        showOwner ? "md:grid-cols-[minmax(0,1.3fr)_minmax(0,0.8fr)_minmax(0,1fr)_auto]" : "md:grid-cols-[minmax(0,1fr)_auto]",
      )}
    >
      <div className="min-w-0">
        <div className="flex min-w-0 items-center gap-2">
          <span className={cn("truncate text-sm font-medium", !c.active && "text-ink-3")}>{c.title}</span>
          <a
            href={`https://t.me/c/${c.telegram_id}`}
            target="_blank"
            rel="noreferrer noopener"
            className="shrink-0 rounded-sm text-ink-3 hover:text-accent"
            aria-label={t("telegram.open")}
          >
            <ExternalLink className="size-3.5" />
          </a>
        </div>
        <div className="truncate font-mono text-2xs text-ink-3">{c.telegram_id}</div>
        {c.active && (noAccess || missing) && (
          <div className="mt-1 flex items-start gap-1 text-2xs text-warn">
            <AlertTriangle className="mt-0.5 size-3 shrink-0" />
            <span className={self ? "min-w-0 break-words" : "truncate"}>
              {missing ? t("channels.missingAccounts", { accounts: c.missing_accounts.map(accountName).join(", ") }) : t("channels.noAccess")}
            </span>
          </div>
        )}
        {self && c.active && !noAccess && (
          <div className="mt-1 flex items-center gap-1 text-2xs text-ok">
            <CheckCircle2 className="size-3 shrink-0" />
            {t("channels.accessCount", { count: c.admin_accounts })}
          </div>
        )}
      </div>
      {showOwner && <div className="hidden truncate text-xs text-ink-2 md:block">{c.owner.username}</div>}
      <div className={cn("col-start-1 flex flex-wrap items-center gap-2 text-xs text-ink-2 tabular", showOwner && "md:col-start-auto")}>
        {t("channels.messages", { count: c.message_count, formatted: formatNumber(c.message_count, i18n.language) })}
        {c.vault_published ? <Badge tone="ok">{t("channels.vault")}</Badge> : <Badge tone="warn">{t("channels.noVault")}</Badge>}
      </div>
      <div
        className={cn(
          "col-start-2 row-start-1 flex items-center gap-2 justify-self-end",
          showOwner ? "md:col-start-auto md:row-start-auto" : "md:row-span-2",
        )}
      >
        {onCheck && (
          <IconButton label={t("channels.checkLabel", { name: c.title })} size="sm" disabled={checking} onClick={onCheck}>
            <RefreshCw className={cn("size-4", checking && "animate-spin")} />
          </IconButton>
        )}
        <Switch
          checked={c.active}
          label={`${c.active ? t("channels.active") : t("channels.inactive")} · ${c.title}`}
          onCheckedChange={async (v) => {
            try {
              await update(c.id, { active: v });
            } catch (e) {
              toast.error(errorMessage(e, t));
            } finally {
              invalidateTelegram(qc);
            }
          }}
        />
        <IconButton label={t("channels.removeLabel", { name: c.title })} size="sm" className="hover:bg-danger-soft hover:text-danger" onClick={onRemove}>
          <Unlink className="size-4" />
        </IconButton>
      </div>
    </li>
  );
}

export function RemoveChannelDialog({ channel, remove, onClose }: { channel: Channel | null; remove: (id: Id) => Promise<unknown>; onClose: () => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  return (
    <ConfirmDialog
      open={!!channel}
      onOpenChange={(o) => !o && onClose()}
      title={t("channels.removeTitle", { name: channel?.title ?? "" })}
      body={t("channels.removeBody")}
      confirmLabel={t("channels.remove")}
      danger
      onConfirm={async () => {
        if (!channel) return;
        try {
          await remove(channel.id);
          toast.success(t("channels.removed"));
        } finally {
          invalidateTelegram(qc);
        }
      }}
    />
  );
}
