import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertTriangle, ExternalLink, Lock, LockOpen, Plus, RefreshCw, RotateCcw, Unlink } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { admin } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { Channel, Job, JobState, Setting, SettingValue } from "@/api/types";
import { setKeyLocked, useKeyLocked, useMe } from "@/app/session";
import { Badge, Button, Field, IconButton, Input, Notice, PasswordInput, Select, Spinner, Switch } from "@/components/ui/controls";
import { ConfirmDialog, Dialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { NewPasswordFields, passwordOk } from "@/features/auth/passwords";
import i18n from "@/i18n";
import { parseChannelId } from "@/lib/channel";
import { cn } from "@/lib/cn";
import { formatBytes, formatDateTime, formatNumber, formatRelative } from "@/lib/format";
import { BytesInput, QueryState, Rows, SectionHeader } from "./common";

/** Translates a dynamic key, falling back to the given text. */
function tx(key: string, fallback: string, opts?: Record<string, unknown>): string {
  return i18n.exists(key) ? (i18n.t as unknown as (k: string, o?: object) => string)(key, opts) : fallback;
}

// ---- channels ---------------------------------------------------------------

function AddChannelDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (o: boolean) => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const users = useQuery({ queryKey: ["admin", "users"], queryFn: admin.users, enabled: open });
  const [owner, setOwner] = useState("");
  const [mode, setMode] = useState<"existing" | "create">("existing");
  const [raw, setRaw] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const id = parseChannelId(raw);
  const options = (users.data?.users ?? []).filter((u) => !u.disabled).map((u) => ({ value: u.id, label: u.username }));
  useEffect(() => {
    if (!owner && options[0]) setOwner(options[0].value);
  }, [owner, options]);
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={t("channels.add")}
      onSubmit={async () => {
        setBusy(true);
        setError(null);
        try {
          await admin.addChannel({ owner_user_id: owner, telegram_id: mode === "existing" ? id! : undefined });
          toast.success(t("channels.added"));
          void qc.invalidateQueries({ queryKey: ["admin", "channels"] });
          void qc.invalidateQueries({ queryKey: ["setup"] });
          onOpenChange(false);
          setRaw("");
        } catch (e) {
          setError(errorMessage(e, t));
        } finally {
          setBusy(false);
        }
      }}
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={!owner || (mode === "existing" && id === null)}>
            {mode === "create" ? t("setup.chCreateAction") : t("setup.chConnect")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <Field label={t("channels.owner")} hint={t("channels.ownerHint")}>
          {(fid) => (options.length ? <Select id={fid} label={t("channels.owner")} value={owner} onValueChange={setOwner} options={options} /> : <Spinner />)}
        </Field>
        <div className="grid grid-cols-2 gap-1 rounded-xl bg-hover p-1" role="radiogroup">
          {(["existing", "create"] as const).map((m) => (
            <button
              key={m}
              type="button"
              role="radio"
              aria-checked={mode === m}
              onClick={() => setMode(m)}
              className={cn("h-8 rounded-lg text-xs font-medium", mode === m ? "bg-raised text-ink shadow-[0_1px_2px_rgb(0_0_0/0.08)]" : "text-ink-2 hover:text-ink")}
            >
              {m === "create" ? t("setup.chCreate") : t("setup.chExisting")}
            </button>
          ))}
        </div>
        {mode === "existing" ? (
          <Field label={t("setup.chId")} hint={t("setup.chIdHint")} error={raw && id === null ? t("setup.chIdInvalid") : undefined}>
            {(fid, d) => <Input id={fid} aria-describedby={d} inputMode="numeric" className="font-mono" placeholder="-1001234567890" value={raw} onChange={(e) => setRaw(e.target.value)} required />}
          </Field>
        ) : (
          <p className="text-sm text-ink-2">{t("setup.chCreateBody")}</p>
        )}
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

export function ChannelsSection() {
  const { t, i18n: inst } = useTranslation();
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["admin", "channels"], queryFn: admin.channels });
  const [adding, setAdding] = useState(false);
  const [checking, setChecking] = useState(false);
  const [removing, setRemoving] = useState<Channel | null>(null);
  const list = q.data?.channels ?? [];
  return (
    <>
      <SectionHeader
        title={t("admin.channels")}
        lead={t("channels.lead")}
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
                    void qc.invalidateQueries({ queryKey: ["admin", "channels"] });
                    void qc.invalidateQueries({ queryKey: ["admin", "accounts"] });
                    void qc.invalidateQueries({ queryKey: ["accounts-status"] });
                  } catch (e) {
                    toast.error(errorMessage(e, t));
                  } finally {
                    setChecking(false);
                  }
                }}
              >
                {t("channels.checkAccess")}
              </Button>
            )}
            <Button variant="primary" icon={<Plus className="size-4" />} onClick={() => setAdding(true)}>
              {t("channels.add")}
            </Button>
          </div>
        }
      />
      <QueryState q={q}>
        {list.length === 0 ? (
          <Notice tone="warn">{t("channels.none")}</Notice>
        ) : (
          <Rows>
            {list.map((c) => (
              <li key={c.id} className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 px-4 py-3 md:grid-cols-[minmax(0,1.3fr)_minmax(0,0.8fr)_minmax(0,1fr)_auto]">
                <div className="min-w-0">
                  <div className="flex min-w-0 items-center gap-2">
                    <span className={cn("truncate text-sm font-medium", !c.active && "text-ink-3")}>{c.title}</span>
                    <a
                      href={`https://t.me/c/${c.telegram_id}`}
                      target="_blank"
                      rel="noreferrer noopener"
                      className="shrink-0 text-ink-3 hover:text-accent"
                      aria-label={t("telegram.open")}
                    >
                      <ExternalLink className="size-3.5" />
                    </a>
                  </div>
                  <div className="truncate font-mono text-2xs text-ink-3">{c.telegram_id}</div>
                  {c.active && c.missing_accounts.length > 0 && (
                    <div className="mt-1 flex items-center gap-1 text-2xs text-warn">
                      <AlertTriangle className="size-3 shrink-0" />
                      <span className="truncate">
                        {t("channels.missingAccounts", {
                          accounts: c.missing_accounts
                            .map((a) => (a.username && a.username.toLowerCase() !== (a.label || "").toLowerCase() ? `${a.label || a.id} (@${a.username})` : a.username ? `@${a.username}` : a.label || a.id))
                            .join(", "),
                        })}
                      </span>
                    </div>
                  )}
                </div>
                <div className="hidden text-xs text-ink-2 md:block">{c.owner.username}</div>
                <div className="col-start-1 flex flex-wrap items-center gap-2 text-xs text-ink-2 tabular md:col-start-auto">
                  {t("channels.messages", { count: c.message_count, formatted: formatNumber(c.message_count, inst.language) })}
                  {c.vault_published ? <Badge tone="ok">{t("channels.vault")}</Badge> : <Badge tone="warn">{t("channels.noVault")}</Badge>}
                </div>
                <div className="col-start-2 row-start-1 flex items-center gap-2 justify-self-end md:col-start-auto md:row-start-auto">
                  <Switch
                    checked={c.active}
                    label={c.active ? t("channels.active") : t("channels.inactive")}
                    onCheckedChange={async (v) => {
                      try {
                        await admin.updateChannel(c.id, { active: v });
                      } catch (e) {
                        toast.error(errorMessage(e, t));
                      } finally {
                        void qc.invalidateQueries({ queryKey: ["admin", "channels"] });
                      }
                    }}
                  />
                  <IconButton label={t("channels.removeLabel", { name: c.title })} size="sm" className="hover:bg-danger-soft hover:text-danger" onClick={() => setRemoving(c)}>
                    <Unlink className="size-4" />
                  </IconButton>
                </div>
              </li>
            ))}
          </Rows>
        )}
      </QueryState>
      <AddChannelDialog open={adding} onOpenChange={setAdding} />
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t("channels.removeTitle", { name: removing?.title ?? "" })}
        body={t("channels.removeBody")}
        confirmLabel={t("channels.remove")}
        danger
        onConfirm={async () => {
          if (!removing) return;
          try {
            await admin.deleteChannel(removing.id);
            toast.success(t("channels.removed"));
          } finally {
            void qc.invalidateQueries({ queryKey: ["admin", "channels"] });
            void qc.invalidateQueries({ queryKey: ["admin", "accounts"] });
            void qc.invalidateQueries({ queryKey: ["accounts-status"] });
            void qc.invalidateQueries({ queryKey: ["setup"] });
          }
        }}
      />
    </>
  );
}

// ---- runtime settings -----------------------------------------------------------

function SettingRow({ s, value, onChange }: { s: Setting; value: SettingValue; onChange: (v: SettingValue) => void }) {
  const { t } = useTranslation();
  const lang = i18n.language;
  const label = tx(`runtime.keys.${s.key}.label`, s.key);
  const help = tx(`runtime.keys.${s.key}.help`, "");
  const id = `setting-${s.key}`;
  const changed = value !== s.default;
  const fmt = (v: SettingValue) => (s.type === "bytes" ? formatBytes(Number(v), lang) : s.type === "enum" ? tx(`runtime.options.${v}`, String(v)) : formatNumber(Number(v), lang));
  return (
    <li className="grid gap-3 px-4 py-4 md:grid-cols-[minmax(0,1fr)_260px] md:items-start">
      <div className="min-w-0">
        <label htmlFor={id} className="flex items-center gap-2 text-sm font-medium">
          {label}
          {s.locked && (
            <Badge>
              <Lock className="size-3" /> {t("runtime.locked")}
            </Badge>
          )}
        </label>
        {help && <p className="mt-0.5 text-xs text-ink-2">{help}</p>}
        <p className="mt-1 font-mono text-2xs text-ink-3">
          {s.key}
          {s.locked && s.source && ` · ${t("runtime.source", { source: s.source })}`}
          {!s.locked && changed && ` · ${t("runtime.default", { value: fmt(s.default) })}`}
        </p>
      </div>
      <div className="flex items-center gap-1.5">
        <div className="min-w-0 flex-1">
          {s.type === "enum" ? (
            <Select id={id} label={label} value={String(value)} disabled={s.locked} onValueChange={onChange} options={(s.options ?? []).map((o) => ({ value: o, label: tx(`runtime.options.${o}`, o) }))} />
          ) : s.type === "bytes" ? (
            <BytesInput id={id} value={Number(value)} disabled={s.locked} onChange={onChange} label={label} />
          ) : (
            <Input id={id} type="number" disabled={s.locked} min={s.min ?? 0} max={s.max} value={String(value)} onChange={(e) => onChange(e.target.value === "" ? "" : Number(e.target.value))} className="tabular" />
          )}
        </div>
        {!s.locked && changed && (
          <Button size="sm" variant="quiet" className="px-1.5" aria-label={t("runtime.reset")} title={t("runtime.reset")} onClick={() => onChange(s.default)}>
            <RotateCcw className="size-3.5" />
          </Button>
        )}
      </div>
    </li>
  );
}

export function SettingsSection() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["admin", "settings"], queryFn: admin.settings });
  const [draft, setDraft] = useState<Record<string, SettingValue>>({});
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const settings = useMemo(() => q.data?.settings ?? [], [q.data]);
  const groups = useMemo(() => {
    const m = new Map<string, Setting[]>();
    for (const s of settings) m.set(s.group, [...(m.get(s.group) ?? []), s]);
    return [...m];
  }, [settings]);
  const dirty = Object.entries(draft).filter(([k, v]) => settings.find((s) => s.key === k)?.value !== v);
  return (
    <>
      <SectionHeader title={t("admin.settings")} lead={t("runtime.lead")} />
      <QueryState q={q}>
        <div className="flex flex-col gap-8 pb-20">
          {groups.map(([group, list]) => (
            <div key={group}>
              <h3 className="mb-2 text-sm font-semibold text-ink-2">{tx(`runtime.groups.${group}`, group)}</h3>
              <Rows>
                {list.map((s) => (
                  <SettingRow key={s.key} s={s} value={draft[s.key] ?? s.value} onChange={(v) => setDraft((d) => ({ ...d, [s.key]: v }))} />
                ))}
              </Rows>
            </div>
          ))}
        </div>
      </QueryState>
      {dirty.length > 0 && (
        <div className="anim-pop sticky bottom-4 z-10 mx-auto flex max-w-xl flex-wrap items-center gap-3 rounded-2xl border border-line bg-raised px-4 py-3 shadow-[var(--shadow-pop)]">
          <span className="min-w-0 flex-1 text-sm">{t("runtime.unsaved", { count: dirty.length })}</span>
          {error && <span className="w-full text-xs text-danger">{error}</span>}
          <Button variant="ghost" onClick={() => setDraft({})}>
            {t("runtime.discard")}
          </Button>
          <Button
            variant="primary"
            loading={busy}
            onClick={async () => {
              setBusy(true);
              setError(null);
              try {
                const res = await admin.updateSettings(Object.fromEntries(dirty));
                qc.setQueryData(["admin", "settings"], res);
                void qc.invalidateQueries({ queryKey: ["me"] });
                setDraft({});
                toast.success(t("common.saved"));
              } catch (e) {
                setError(errorMessage(e, t));
              } finally {
                setBusy(false);
              }
            }}
          >
            {t("common.save")}
          </Button>
        </div>
      )}
    </>
  );
}

// ---- encryption ---------------------------------------------------------------

export function EncryptionSection() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const locked = useKeyLocked();
  const encrypted = useMe().data?.encryption_enabled !== false;
  const [unlockPass, setUnlockPass] = useState("");
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState<"unlock" | "rewrap" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [open, setOpen] = useState(false);
  return (
    <>
      <SectionHeader title={t("admin.encryption")} lead={t("vault.lead")} />
      {!encrypted ? (
        <Notice>{t("vault.disabled")}</Notice>
      ) : (
        <div className="flex flex-col gap-6">
          <div className="rounded-xl border border-line bg-raised p-5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="text-sm font-semibold">{t("vault.statusTitle")}</h3>
              <span role="status">
                {locked ? (
                  <Badge tone="warn">
                    <Lock className="size-3" /> {t("vault.locked")}
                  </Badge>
                ) : (
                  <Badge tone="ok">
                    <LockOpen className="size-3" /> {t("vault.unlocked")}
                  </Badge>
                )}
              </span>
            </div>
            <p className="mt-1 text-sm text-ink-2">{locked ? t("vault.lockedNow") : t("vault.unlockedNow")}</p>
            {locked && (
              <form
                className="mt-4 flex flex-col gap-2 sm:flex-row"
                onSubmit={async (e) => {
                  e.preventDefault();
                  setBusy("unlock");
                  try {
                    await admin.unlock(unlockPass);
                    setKeyLocked(false);
                    setUnlockPass("");
                    toast.success(t("unlock.done"));
                    // Refetches "me" and anything that failed while locked.
                    void qc.invalidateQueries();
                  } catch (err) {
                    toast.error(errorMessage(err, t));
                  } finally {
                    setBusy(null);
                  }
                }}
              >
                <div className="w-full sm:max-w-sm">
                  <PasswordInput value={unlockPass} onChange={(e) => setUnlockPass(e.target.value)} aria-label={t("setup.passphrase")} placeholder={t("setup.passphrase")} autoComplete="off" />
                </div>
                <Button type="submit" variant="primary" loading={busy === "unlock"} disabled={!unlockPass}>
                  {t("unlock.action")}
                </Button>
              </form>
            )}
          </div>
          <div className="rounded-xl border border-line bg-raised p-5">
            <h3 className="text-sm font-semibold">{t("vault.rewrapTitle")}</h3>
            <p className="mt-1 text-sm text-ink-2">{t("vault.rewrapLead")}</p>
            <Button className="mt-4" variant="secondary" onClick={() => setOpen(true)}>
              {t("vault.rewrap")}
            </Button>
          </div>
        </div>
      )}
      <Dialog
        open={open}
        onOpenChange={(o) => {
          setOpen(o);
          if (!o) {
            setCurrent("");
            setNext("");
            setConfirm("");
            setError(null);
          }
        }}
        title={t("vault.rewrapTitle")}
        description={t("vault.rewrapWarn")}
        onSubmit={async () => {
          setBusy("rewrap");
          setError(null);
          try {
            await admin.rewrapVault({ current_passphrase: current, new_passphrase: next });
            toast.success(t("vault.rewrapped"));
            setOpen(false);
          } catch (e) {
            setError(errorMessage(e, t));
          } finally {
            setBusy(null);
          }
        }}
        footer={
          <>
            <Button variant="ghost" onClick={() => setOpen(false)}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" variant="primary" loading={busy === "rewrap"} disabled={!current || !passwordOk(next, confirm)}>
              {t("vault.rewrap")}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <Field label={t("vault.current")}>{(id) => <PasswordInput id={id} autoComplete="off" value={current} onChange={(e) => setCurrent(e.target.value)} required />}</Field>
          <NewPasswordFields password={next} confirm={confirm} onPassword={setNext} onConfirm={setConfirm} label={t("vault.next")} confirmLabel={t("setup.confirmPassphrase")} autoComplete="off" />
          {error && <Notice tone="danger">{error}</Notice>}
        </div>
      </Dialog>
    </>
  );
}

// ---- jobs -----------------------------------------------------------------------

const JOB_STATES: (JobState | "all")[] = ["all", "running", "queued", "retrying", "failed", "done"];
const STATE_TONE: Record<JobState, "neutral" | "accent" | "warn" | "danger" | "ok"> = {
  queued: "neutral",
  running: "accent",
  retrying: "warn",
  failed: "danger",
  done: "ok",
};

function JobRow({ j }: { j: Job }) {
  const { t } = useTranslation();
  const lang = i18n.language;
  const [open, setOpen] = useState(false);
  return (
    <li className="px-4 py-3">
      <button type="button" className="grid w-full grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 text-left md:grid-cols-[180px_minmax(0,1fr)_90px_120px]" onClick={() => setOpen((o) => !o)} aria-expanded={open}>
        <span className="truncate font-mono text-xs">{j.kind}</span>
        <span className="order-3 col-span-2 truncate text-sm text-ink-2 md:order-none md:col-span-1">{j.summary || "—"}</span>
        <span className="justify-self-end md:justify-self-start">
          <Badge tone={STATE_TONE[j.state]}>{t(`jobs.states.${j.state}`)}</Badge>
        </span>
        <span className="hidden text-xs text-ink-2 tabular md:block" title={formatDateTime(j.updated_at, lang)}>
          {formatRelative(j.updated_at, lang)}
        </span>
      </button>
      {open && (
        <dl className="anim-fade mt-3 grid grid-cols-[auto_1fr] gap-x-6 gap-y-1 rounded-lg bg-shelf p-3 text-xs">
          <dt className="text-ink-2">ID</dt>
          <dd className="font-mono">{j.id}</dd>
          <dt className="text-ink-2">{t("jobs.attempts")}</dt>
          <dd className="tabular">{j.attempts}</dd>
          <dt className="text-ink-2">{t("jobs.runAt")}</dt>
          <dd className="tabular">{formatDateTime(j.run_at, lang)}</dd>
          <dt className="text-ink-2">{t("jobs.created")}</dt>
          <dd className="tabular">{formatDateTime(j.created_at, lang)}</dd>
          {j.last_error && (
            <>
              <dt className="text-ink-2">{t("jobs.lastError")}</dt>
              <dd className="font-mono break-words text-danger">{j.last_error}</dd>
            </>
          )}
        </dl>
      )}
    </li>
  );
}

export function JobsSection() {
  const { t } = useTranslation();
  const [state, setState] = useState<JobState | "all">("all");
  const q = useInfiniteQuery({
    queryKey: ["admin", "jobs", state],
    initialPageParam: null as string | null,
    queryFn: ({ pageParam }) => admin.jobs(state === "all" ? undefined : state, pageParam),
    getNextPageParam: (last) => last.next_cursor ?? undefined,
    refetchInterval: 5000,
  });
  const jobs = q.data?.pages.flatMap((p) => p.items) ?? [];
  return (
    <>
      <SectionHeader title={t("admin.jobs")} lead={t("jobs.lead")} />
      <div role="tablist" className="mb-4 flex flex-wrap gap-1.5">
        {JOB_STATES.map((s) => (
          <button
            key={s}
            role="tab"
            type="button"
            aria-selected={state === s}
            onClick={() => setState(s)}
            className={cn("h-7 rounded-full border px-3 text-xs transition-colors", state === s ? "border-accent bg-accent-soft font-medium text-accent" : "border-line text-ink-2 hover:bg-hover hover:text-ink")}
          >
            {s === "all" ? t("jobs.all") : t(`jobs.states.${s}`)}
          </button>
        ))}
      </div>
      <QueryState q={q}>
        {jobs.length === 0 ? (
          <p className="rounded-xl border border-dashed border-line px-4 py-6 text-center text-sm text-ink-2">{t("jobs.none")}</p>
        ) : (
          <>
            <Rows>
              {jobs.map((j) => (
                <JobRow key={j.id} j={j} />
              ))}
            </Rows>
            {q.hasNextPage && (
              <div className="mt-3 flex justify-center">
                <Button variant="secondary" size="sm" loading={q.isFetchingNextPage} onClick={() => void q.fetchNextPage()}>
                  {t("jobs.more")}
                </Button>
              </div>
            )}
          </>
        )}
      </QueryState>
    </>
  );
}
