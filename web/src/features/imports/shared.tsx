import { useQuery } from "@tanstack/react-query";
import { ChevronRight, FolderOpen, HardDrive } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Link } from "react-router";
import { nodes } from "@/api/endpoints";
import type { Id, ImportAccount, ImportItem, ImportItemState, ImportSessionState } from "@/api/types";
import { useSubfolders } from "@/app/FolderTree";
import { FolderGlyph } from "@/components/FileIcon";
import { Badge, Button, EmptyState, Select, Spinner, Switch } from "@/components/ui/controls";
import { cn } from "@/lib/cn";
import { formatBytes } from "@/lib/format";
import { useFolderPath } from "./hooks";

// ---- Target folder + encryption ------------------------------------------------

export function TargetFolder({ target, onChange, disabled }: { target: Id; onChange: () => void; disabled?: boolean }) {
  const { t } = useTranslation();
  const path = useFolderPath(target);
  return (
    <div className="flex items-center gap-3 rounded-lg border border-line bg-paper px-3 py-2">
      <FolderGlyph size={20} />
      <div className="min-w-0 flex-1">
        <p className="text-2xs text-ink-3">{t("imports.target")}</p>
        <p className="truncate text-sm font-medium text-ink" data-testid="import-target" title={path}>
          {path}
        </p>
      </div>
      <Button size="sm" disabled={disabled} onClick={onChange}>
        {t("imports.changeFolder")}
      </Button>
    </div>
  );
}

export function EncryptToggle({
  encrypt,
  onChange,
  available,
  vaultLocked,
  disabled,
}: {
  encrypt: boolean;
  onChange: (v: boolean) => void;
  available: boolean;
  vaultLocked: boolean;
  disabled?: boolean;
}) {
  const { t } = useTranslation();
  const label = t("imports.encrypt");
  const hint = vaultLocked
    ? t("imports.vaultLocked")
    : !available
      ? t("imports.encryptionOff")
      : encrypt
        ? t("imports.encryptOn")
        : t("imports.directOff");
  return (
    <div className="flex items-start gap-3 rounded-lg border border-line bg-paper px-3 py-2.5">
      <div className="mt-0.5">
        <Switch checked={encrypt} onCheckedChange={onChange} disabled={disabled || vaultLocked || !available} label={label} />
      </div>
      <div className="min-w-0 flex-1">
        <p className="text-sm font-medium text-ink">{encrypt ? label : t("imports.direct")}</p>
        <p className={cn("mt-0.5 text-xs", vaultLocked ? "text-warn" : "text-ink-2")}>{hint}</p>
      </div>
    </div>
  );
}

/** In-dialog folder picker; picking never creates or changes anything. */
export function FolderPicker({ start, onPick, onBack }: { start: Id; onPick: (id: Id) => void; onBack: () => void }) {
  const { t } = useTranslation();
  const [at, setAt] = useState<Id>(start);
  const here = useQuery({ queryKey: ["node", at], queryFn: ({ signal }) => nodes.get(at, signal) });
  const subs = useSubfolders(at);
  const path = here.data && at !== "0" ? [...here.data.path.slice(1), { id: here.data.id, name: here.data.name }] : [];
  return (
    <div>
      <h3 className="text-sm font-medium text-ink">{t("imports.chooseFolder")}</h3>
      <nav className="mt-2 flex min-h-8 flex-wrap items-center gap-0.5 text-sm" aria-label={t("browser.breadcrumb")}>
        <button type="button" onClick={() => setAt("0")} className="inline-flex items-center gap-1.5 rounded-md px-1.5 py-1 text-ink-2 hover:bg-hover hover:text-ink">
          <HardDrive className="size-4" /> {t("nav.myFiles")}
        </button>
        {path.map((p, i) => (
          <span key={p.id} className="inline-flex items-center">
            <ChevronRight className="size-3.5 text-ink-3" />
            <button
              type="button"
              onClick={() => setAt(p.id)}
              className={cn("max-w-40 truncate rounded-md px-1.5 py-1 hover:bg-hover", i === path.length - 1 ? "font-medium text-ink" : "text-ink-2")}
            >
              {p.name}
            </button>
          </span>
        ))}
      </nav>
      <div className="scroll-thin mt-2 h-56 overflow-y-auto rounded-lg border border-line bg-paper p-1">
        {subs.isPending && (
          <div className="flex h-full items-center justify-center">
            <Spinner />
          </div>
        )}
        {subs.data?.length === 0 && <p className="flex h-full items-center justify-center text-sm text-ink-3">{t("move.noFolders")}</p>}
        {subs.data?.map((d) => (
          <button
            key={d.id}
            type="button"
            onClick={() => setAt(d.id)}
            className="flex h-9 w-full items-center gap-2.5 rounded-md px-2 text-left text-sm hover:bg-hover"
          >
            <FolderGlyph size={18} />
            <span className="flex-1 truncate">{d.name}</span>
            {d.has_subdirs && <ChevronRight className="size-4 text-ink-3" />}
          </button>
        ))}
      </div>
      <div className="mt-3 flex justify-end gap-2">
        <Button variant="ghost" onClick={onBack}>
          {t("imports.back")}
        </Button>
        <Button variant="primary" icon={<FolderOpen className="size-4" />} disabled={here.isPending} onClick={() => onPick(at)}>
          {t("imports.useFolder")}
        </Button>
      </div>
    </div>
  );
}

// ---- Accounts ------------------------------------------------------------------

export function AccountSelect({
  accounts,
  value,
  onChange,
  prefix,
  disabled,
}: {
  accounts: ImportAccount[];
  value: Id;
  onChange: (id: Id) => void;
  prefix: string;
  disabled?: boolean;
}) {
  const { t } = useTranslation();
  return (
    <div>
      <p className="mb-1 text-xs text-ink-2">{t("imports.account")}</p>
      <Select
        value={value}
        onValueChange={onChange}
        label={t("imports.account")}
        disabled={disabled || accounts.length < 2}
        options={accounts.map((a) => ({ value: a.id, label: `${a.label || a.username}${a.username ? ` (${prefix}${a.username})` : ""}` }))}
      />
    </div>
  );
}

/** Explains that a Telegram account of the needed kind is missing and links to settings. */
export function NoAccounts({ kind, onNavigate }: { kind: "bot" | "account"; onNavigate: () => void }) {
  const { t } = useTranslation();
  return (
    <EmptyState
      className="py-8"
      title={kind === "bot" ? t("imports.noBotsTitle") : t("imports.noAccountsTitle")}
      body={kind === "bot" ? t("imports.noBotsBody") : t("imports.noAccountsBody")}
      action={
        <Link to="/settings/telegram" onClick={onNavigate}>
          <Button variant="primary" tabIndex={-1}>
            {t("imports.openSettings")}
          </Button>
        </Link>
      }
    />
  );
}

// ---- Session / item display -----------------------------------------------------

const stateTone: Record<ImportSessionState, "neutral" | "accent" | "ok" | "warn" | "danger"> = {
  listening: "accent",
  queued: "neutral",
  running: "accent",
  completed: "ok",
  expired: "neutral",
  cancelled: "neutral",
  failed: "danger",
};

export function SessionBadge({ state }: { state: ImportSessionState }) {
  const { t } = useTranslation();
  return <Badge tone={stateTone[state]}>{t(`imports.state.${state}`)}</Badge>;
}

const itemTone: Record<ImportItemState, "neutral" | "accent" | "ok" | "warn" | "danger"> = {
  queued: "neutral",
  running: "accent",
  completed: "ok",
  failed: "danger",
  skipped: "warn",
};

export function ImportItemList({ items, loading }: { items: ImportItem[]; loading?: boolean }) {
  const { t, i18n } = useTranslation();
  if (loading) {
    return (
      <div className="flex justify-center py-4">
        <Spinner />
      </div>
    );
  }
  if (items.length === 0) return <p className="py-3 text-center text-sm text-ink-3">{t("imports.noItems")}</p>;
  return (
    <ul className="divide-y divide-line" aria-label={t("imports.files")}>
      {items.map((it) => (
        <li key={it.id} className="flex items-center gap-2 py-1.5 text-sm" data-testid="import-item">
          <div className="min-w-0 flex-1">
            <p className="truncate text-ink" title={it.filename}>
              {it.filename}
            </p>
            {it.state === "failed" && it.error && <p className="truncate text-xs text-danger">{it.error}</p>}
          </div>
          <span className="shrink-0 text-xs text-ink-3 tabular">{formatBytes(it.size, i18n.language)}</span>
          <Badge tone={itemTone[it.state]}>{t(`imports.itemState.${it.state}`)}</Badge>
        </li>
      ))}
    </ul>
  );
}
