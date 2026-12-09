import { useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, Bot, MoreHorizontal, Pencil, Plus, RefreshCw, Trash2, UserRound } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { isApiError } from "@/api/client";
import { admin } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { AdminAccount } from "@/api/types";
import { Badge, Button, Field, IconButton, Input, Notice, ProgressBar, Switch } from "@/components/ui/controls";
import { ConfirmDialog, Dialog, DropdownMenu } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { useNow } from "@/features/transfers/parts";
import { formatBytes, formatDuration, formatRelative } from "@/lib/format";
import { AddAccountPanel } from "./AddAccount";
import { BytesInput, QueryState, SectionHeader } from "./common";

function EditAccountDialog({ account, onClose }: { account: AdminAccount; onClose: () => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [label, setLabel] = useState(account.label);
  const [quota, setQuota] = useState(account.daily_quota);
  const [rps, setRps] = useState(String(account.rps));
  const [parts, setParts] = useState(String(account.max_concurrent_parts));
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={t("accounts.editTitle", { name: account.label || account.id })}
      onSubmit={async () => {
        setBusy(true);
        setError(null);
        try {
          await admin.updateAccount(account.id, { label: label.trim(), daily_quota: quota, rps: Number(rps), max_concurrent_parts: Number(parts) });
          toast.success(t("common.saved"));
          void qc.invalidateQueries({ queryKey: ["admin", "accounts"] });
          void qc.invalidateQueries({ queryKey: ["accounts-status"] });
          onClose();
        } catch (e) {
          setError(errorMessage(e, t));
        } finally {
          setBusy(false);
        }
      }}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy}>
            {t("common.save")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <Field label={t("accounts.label")}>{(id) => <Input id={id} value={label} maxLength={128} onChange={(e) => setLabel(e.target.value)} />}</Field>
        <Field label={t("accounts.dailyQuota")} hint={t("accounts.dailyQuotaHint")}>
          {(id) => <BytesInput id={id} value={quota} onChange={setQuota} label={t("accounts.dailyQuota")} />}
        </Field>
        <div className="grid grid-cols-2 gap-3">
          <Field label={t("accounts.rps")} hint={t("accounts.rpsHint")}>
            {(id, d) => <Input id={id} aria-describedby={d} type="number" min={1} max={100} value={rps} onChange={(e) => setRps(e.target.value)} required />}
          </Field>
          <Field label={t("accounts.parallel")} hint={t("accounts.parallelHint")}>
            {(id, d) => <Input id={id} aria-describedby={d} type="number" min={1} max={8} value={parts} onChange={(e) => setParts(e.target.value)} required />}
          </Field>
        </div>
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

function AccountCard({ a, now, onEdit, onDelete }: { a: AdminAccount; now: number; onEdit: () => void; onDelete: () => void }) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const lang = i18n.language;
  const paused = a.paused_until ? new Date(a.paused_until).getTime() - now : 0;
  const usable = a.kind === "bot" || a.premium;
  const missingChannels = a.enabled && usable && a.missing_channels.length > 0;
  const Icon = a.kind === "bot" ? Bot : UserRound;
  return (
    <li className="flex flex-col gap-3 rounded-xl border border-line bg-raised p-4">
      <div className="flex items-start gap-3">
        <span className="inline-flex size-9 shrink-0 items-center justify-center rounded-full bg-hover text-ink-2">
          <Icon className="size-[18px]" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <span className="truncate text-sm font-medium">{a.label || a.username || a.id}</span>
            {a.premium && <Badge tone="accent">{t("accounts.premium")}</Badge>}
            {!usable && <Badge tone="warn">{t("accounts.downloadOnly")}</Badge>}
          </div>
          <div className="truncate text-xs text-ink-2">
            {a.kind === "bot" ? t("accounts.bot") : t("accounts.userSession")}
            {a.username && ` · @${a.username}`}
            {a.telegram_id !== null && <span className="ml-1 font-mono text-ink-3">#{a.telegram_id}</span>}
          </div>
        </div>
        <Switch
          checked={a.enabled}
          label={a.enabled ? t("accounts.enabled") : t("accounts.disabled")}
          onCheckedChange={async (v) => {
            try {
              await admin.updateAccount(a.id, { enabled: v });
            } catch (e) {
              toast.error(errorMessage(e, t));
            } finally {
              void qc.invalidateQueries({ queryKey: ["admin", "accounts"] });
            }
          }}
        />
        <DropdownMenu
          align="end"
          trigger={
            <IconButton label={t("browser.moreActions")} size="sm">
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
        <ProgressBar value={a.used_today} max={a.daily_quota} tone={paused > 0 ? "warn" : a.used_today / Math.max(1, a.daily_quota) > 0.9 ? "danger" : "accent"} label={a.label} />
      </div>
      <div className="flex flex-wrap gap-x-4 gap-y-1 text-2xs text-ink-3 tabular">
        <span>{t("accounts.rpsShort", { n: a.rps })}</span>
        <span>{t("accounts.parallelShort", { n: a.max_concurrent_parts })}</span>
        {usable && a.channels_total > 0 && (
          <span className={missingChannels ? "text-warn" : undefined}>
            {t("accounts.channelsCount", { accessible: a.channels_accessible, total: a.channels_total })}
          </span>
        )}
        <span>{t("accounts.added", { when: formatRelative(a.created_at, lang) })}</span>
      </div>
      {missingChannels && (
        <Notice tone="warn">
          {t("accounts.missingChannels", {
            channels: a.missing_channels.map((c) => c.title || String(c.telegram_id)).join(", "),
            account: a.username ? `@${a.username}` : a.label || a.id,
          })}
        </Notice>
      )}
      {paused > 0 && <Notice tone="warn">{t("transfers.floodWait", { time: formatDuration(paused / 1000) })}</Notice>}
      {a.last_error && (
        <p className="flex items-start gap-1.5 text-xs text-danger">
          <AlertTriangle className="mt-px size-3.5 shrink-0" />
          <span className="break-words">{a.last_error}</span>
        </p>
      )}
    </li>
  );
}

export function AccountsSection() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["admin", "accounts"], queryFn: admin.accounts, refetchInterval: 10_000 });
  const list = q.data?.accounts ?? [];
  const now = useNow(list.some((a) => a.paused_until));
  const [adding, setAdding] = useState(false);
  const [checking, setChecking] = useState(false);
  const [editing, setEditing] = useState<AdminAccount | null>(null);
  const [deleting, setDeleting] = useState<AdminAccount | null>(null);
  return (
    <>
      <SectionHeader
        title={t("admin.accounts")}
        lead={t("accounts.lead")}
        action={
          <div className="flex flex-wrap items-center gap-2">
            {list.length > 0 && (
              <Button
                variant="ghost"
                icon={<RefreshCw className="size-4" />}
                loading={checking}
                onClick={async () => {
                  setChecking(true);
                  try {
                    const res = await admin.checkChannelAccess();
                    if (res.missing > 0) {
                      toast.info(t("accounts.checkDoneMissing", { count: res.missing }));
                    } else {
                      toast.success(t("accounts.checkDoneAllOk"));
                    }
                    void qc.invalidateQueries({ queryKey: ["admin", "accounts"] });
                    void qc.invalidateQueries({ queryKey: ["admin", "channels"] });
                    void qc.invalidateQueries({ queryKey: ["accounts-status"] });
                  } catch (e) {
                    toast.error(errorMessage(e, t));
                  } finally {
                    setChecking(false);
                  }
                }}
              >
                {t("accounts.checkChannels")}
              </Button>
            )}
            <Button variant="primary" icon={<Plus className="size-4" />} onClick={() => setAdding(true)}>
              {t("accounts.add")}
            </Button>
          </div>
        }
      />
      <QueryState q={q}>
        {list.length === 0 ? (
          <Notice tone="warn">{t("accounts.none")}</Notice>
        ) : (
          <ul className="grid gap-3 lg:grid-cols-2">
            {list.map((a) => (
              <AccountCard key={a.id} a={a} now={now} onEdit={() => setEditing(a)} onDelete={() => setDeleting(a)} />
            ))}
          </ul>
        )}
      </QueryState>
      <Dialog open={adding} onOpenChange={setAdding} title={t("accounts.add")} width="lg">
        <AddAccountPanel
          onAdded={(a) => {
            toast.success(t("accounts.addedToast", { name: a.label || a.username || a.id }));
            void qc.invalidateQueries({ queryKey: ["admin", "accounts"] });
            void qc.invalidateQueries({ queryKey: ["setup"] });
            setAdding(false);
          }}
        />
      </Dialog>
      {editing && <EditAccountDialog account={editing} onClose={() => setEditing(null)} />}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={t("accounts.removeTitle", { name: deleting?.label || deleting?.id || "" })}
        body={t("accounts.removeBody")}
        confirmLabel={t("accounts.remove")}
        danger
        onConfirm={async () => {
          if (!deleting) return;
          try {
            await admin.deleteAccount(deleting.id);
            toast.success(t("accounts.removed"));
          } catch (e) {
            toast.error(isApiError(e, "account_in_use") ? t("accounts.inUse") : errorMessage(e, t));
          } finally {
            void qc.invalidateQueries({ queryKey: ["admin", "accounts"] });
          }
        }}
      />
    </>
  );
}
