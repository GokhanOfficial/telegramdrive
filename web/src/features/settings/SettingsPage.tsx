import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, Copy, Globe2, HardDrive, KeyRound, Link2, Monitor, Moon, Plus, ShieldCheck, Sun, Trash2 } from "lucide-react";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Link, NavLink, Navigate, useParams } from "react-router";
import { auth, credentials, type CredentialKind } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { DriveCredential, Locale } from "@/api/types";
import { meKey, useUser } from "@/app/session";
import { Badge, Button, Field, IconButton, Input, Notice, PasswordInput, Spinner } from "@/components/ui/controls";
import { ConfirmDialog, Dialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { QRImage } from "@/features/admin/AddAccount";
import { ChangePasswordDialog } from "./ChangePasswordDialog";
import { applyLocale } from "@/i18n";
import { copyText } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { formatBytes, formatDate } from "@/lib/format";
import { setTheme, useTheme, type ThemePref } from "@/lib/theme";
import { groupSecret, newTotpSecret, otpauthUri } from "@/lib/totp";

const TABS = ["general", "security", "connections"] as const;
type Tab = (typeof TABS)[number];

export function Section({ title, lead, children, action }: { title: ReactNode; lead?: ReactNode; children: ReactNode; action?: ReactNode }) {
  return (
    <section className="border-b border-line py-7 first:pt-2 last:border-b-0">
      <div className="mb-4 flex items-start gap-4">
        <div className="min-w-0 flex-1">
          <h2 className="text-md font-semibold">{title}</h2>
          {lead && <p className="mt-1 max-w-[62ch] text-sm text-ink-2">{lead}</p>}
        </div>
        {action}
      </div>
      {children}
    </section>
  );
}

export function CopyField({ value, label, mono = true, secret }: { value: string; label: string; mono?: boolean; secret?: boolean }) {
  const { t } = useTranslation();
  const [done, setDone] = useState(false);
  return (
    <div className="flex min-w-0 items-center gap-1 rounded-lg border border-line bg-shelf pl-3">
      <span className={cn("min-w-0 flex-1 truncate py-2 text-sm select-all", mono && "font-mono text-xs", secret && "text-ink")} aria-label={label}>
        {value}
      </span>
      <IconButton
        label={done ? t("common.copied") : t("common.copy")}
        size="sm"
        onClick={async () => {
          if (await copyText(value)) {
            setDone(true);
            setTimeout(() => setDone(false), 1500);
          } else toast.error(t("common.copyFailed"));
        }}
      >
        {done ? <Check className="size-4 text-ok" /> : <Copy className="size-4" />}
      </IconButton>
    </div>
  );
}

export function CodeBlock({ code, label }: { code: string; label: string }) {
  const { t } = useTranslation();
  const [done, setDone] = useState(false);
  return (
    <div className="relative min-w-0">
      <pre className="scroll-thin overflow-x-auto rounded-lg border border-line bg-shelf p-3 pr-11 font-mono text-[11.5px] leading-relaxed text-ink" aria-label={label}>
        {code}
      </pre>
      <IconButton
        label={done ? t("common.copied") : t("common.copy")}
        size="sm"
        className="absolute top-1.5 right-1.5"
        onClick={async () => {
          if (await copyText(code)) {
            setDone(true);
            setTimeout(() => setDone(false), 1500);
          }
        }}
      >
        {done ? <Check className="size-4 text-ok" /> : <Copy className="size-4" />}
      </IconButton>
    </div>
  );
}

function Segmented<T extends string>({ value, options, onChange, label }: { value: T; options: { v: T; label: string; icon?: ReactNode }[]; onChange: (v: T) => void; label: string }) {
  return (
    <div role="radiogroup" aria-label={label} className="inline-flex flex-wrap gap-1 rounded-xl bg-hover p-1">
      {options.map((o) => (
        <button
          key={o.v}
          type="button"
          role="radio"
          aria-checked={value === o.v}
          onClick={() => onChange(o.v)}
          className={cn(
            "inline-flex h-8 items-center gap-2 rounded-lg px-3 text-sm transition-colors",
            value === o.v ? "bg-raised font-medium text-ink shadow-[0_1px_2px_rgb(0_0_0/0.08)]" : "text-ink-2 hover:text-ink",
          )}
        >
          {o.icon}
          {o.label}
        </button>
      ))}
    </div>
  );
}

function GeneralTab() {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const user = useUser();
  const theme = useTheme();
  const setLocale = async (l: Locale) => {
    applyLocale(l);
    try {
      qc.setQueryData(meKey, await auth.updateMe({ locale: l }));
    } catch (e) {
      toast.error(errorMessage(e, t));
    }
  };
  return (
    <>
      <Section title={t("settings.language")} lead={t("settings.languageLead")}>
        <Segmented<Locale>
          label={t("settings.language")}
          value={(i18n.language as Locale) ?? "en"}
          onChange={(l) => void setLocale(l)}
          options={[
            { v: "en", label: "English" },
            { v: "tr", label: "Türkçe" },
          ]}
        />
      </Section>
      <Section title={t("settings.theme")} lead={t("settings.themeLead")}>
        <Segmented<ThemePref>
          label={t("settings.theme")}
          value={theme}
          onChange={setTheme}
          options={[
            { v: "system", label: t("settings.themes.system"), icon: <Monitor className="size-4" /> },
            { v: "light", label: t("settings.themes.light"), icon: <Sun className="size-4" /> },
            { v: "dark", label: t("settings.themes.dark"), icon: <Moon className="size-4" /> },
          ]}
        />
      </Section>
      <Section title={t("settings.account")}>
        <dl className="grid max-w-md grid-cols-[auto_1fr] gap-x-6 gap-y-2 text-sm">
          <dt className="text-ink-2">{t("auth.username")}</dt>
          <dd className="font-medium">{user.username}</dd>
          <dt className="text-ink-2">{t("settings.role")}</dt>
          <dd>{t(`roles.${user.role}`)}</dd>
          <dt className="text-ink-2">{t("quota.storage")}</dt>
          <dd className="tabular">
            {user.quota_bytes === null
              ? t("quota.usedUnlimited", { used: formatBytes(user.used_bytes, i18n.language) })
              : t("quota.usedOf", { used: formatBytes(user.used_bytes, i18n.language), total: formatBytes(user.quota_bytes, i18n.language) })}
          </dd>
        </dl>
      </Section>
    </>
  );
}

function TotpDialog({ open, onOpenChange, mode }: { open: boolean; onOpenChange: (o: boolean) => void; mode: "enrol" | "replace" | "remove" }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const user = useUser();
  const secret = useMemo(() => (open ? newTotpSecret() : ""), [open]);
  const uri = secret ? otpauthUri(secret, user.username, `TelegramDrive (${location.hostname})`) : "";
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [current, setCurrent] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    if (!open) {
      setPassword("");
      setCode("");
      setCurrent("");
      setError(null);
    }
  }, [open]);
  const codeInput = (v: string, set: (s: string) => void, autoFocus?: boolean) => (id: string, d?: string) => (
    <Input
      id={id}
      aria-describedby={d}
      autoFocus={autoFocus}
      inputMode="numeric"
      autoComplete="one-time-code"
      maxLength={6}
      className="font-mono tracking-[0.3em]"
      value={v}
      onChange={(e) => set(e.target.value.replace(/\D/g, ""))}
      required
    />
  );
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      width={mode === "remove" ? "sm" : "md"}
      title={mode === "remove" ? t("totp.removeTitle") : mode === "replace" ? t("totp.replaceTitle") : t("totp.enrolTitle")}
      description={mode === "remove" ? t("totp.removeLead") : t("totp.enrolLead")}
      onSubmit={async () => {
        setBusy(true);
        setError(null);
        try {
          await auth.totp(
            mode === "remove"
              ? { password, secret: null, current_code: current }
              : { password, secret, code, current_code: mode === "replace" ? current : undefined },
          );
          toast.success(mode === "remove" ? t("totp.removed") : t("totp.enabled"));
          void qc.invalidateQueries({ queryKey: meKey });
          void qc.invalidateQueries({ queryKey: ["credentials"] });
          onOpenChange(false);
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
          <Button type="submit" variant={mode === "remove" ? "danger" : "primary"} loading={busy}>
            {mode === "remove" ? t("totp.remove") : t("totp.verifyEnable")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        {mode !== "remove" && (
          <div className="flex flex-col items-center gap-4 sm:flex-row sm:items-start">
            <QRImage value={uri} size={168} />
            <div className="min-w-0 flex-1 text-sm">
              <ol className="list-decimal space-y-1.5 pl-4 text-ink-2">
                <li>{t("totp.step1")}</li>
                <li>{t("totp.step2")}</li>
              </ol>
              <p className="mt-3 mb-1.5 text-xs text-ink-2">{t("totp.manual")}</p>
              <CopyField value={groupSecret(secret)} label={t("totp.secret")} />
            </div>
          </div>
        )}
        <Field label={t("auth.password")}>
          {(id) => <PasswordInput id={id} autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} required autoFocus={mode === "remove"} />}
        </Field>
        {mode !== "enrol" && <Field label={t("totp.currentCode")} hint={t("totp.currentCodeHint")}>{codeInput(current, setCurrent)}</Field>}
        {mode !== "remove" && <Field label={t("totp.newCode")}>{codeInput(code, setCode)}</Field>}
        <Notice tone="warn">{t("totp.revokes")}</Notice>
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

function PasswordSection() {
  const { t } = useTranslation();
  const user = useUser();
  const providers = useQuery({ queryKey: ["auth-providers"], queryFn: auth.providers, staleTime: 5 * 60_000 });
  const [open, setOpen] = useState(false);
  const [changed, setChanged] = useState(false);
  // Only a definite "no" hides the form; the server re-checks either way.
  const unavailable = user.has_password === false ? t("password.ssoOnly") : providers.data?.password === false ? t("password.loginDisabled") : null;
  return (
    <Section title={t("settings.password")} lead={unavailable ? undefined : t("password.lead")}>
      {unavailable ? (
        <Notice icon={<KeyRound className="size-4 text-ink-3" />} className="max-w-[62ch]">
          {unavailable}
        </Notice>
      ) : (
        <div className="flex flex-col items-start gap-3">
          {changed && (
            <Notice icon={<Check className="size-4 text-ok" />} className="max-w-[62ch]">
              <span className="text-ink">{t("password.changedNotice")}</span>{" "}
              <Link to="/settings/connections" className="font-medium text-accent hover:underline">
                {t("password.newCredentials")}
              </Link>
            </Notice>
          )}
          <Button variant="secondary" onClick={() => setOpen(true)}>
            {t("password.title")}
          </Button>
        </div>
      )}
      {open && (
        <ChangePasswordDialog
          onClose={() => setOpen(false)}
          onChanged={() => {
            setOpen(false);
            setChanged(true);
            toast.success(t("password.changed"));
          }}
        />
      )}
    </Section>
  );
}

function SecurityTab() {
  const { t } = useTranslation();
  const user = useUser();
  const [dialog, setDialog] = useState<"enrol" | "replace" | "remove" | null>(null);
  const [mode, setMode] = useState<"enrol" | "replace" | "remove">("enrol");
  const openDialog = (m: "enrol" | "replace" | "remove") => {
    setMode(m);
    setDialog(m);
  };
  return (
    <>
      <Section
        title={t("totp.title")}
        lead={t("totp.lead")}
        action={user.totp_enabled ? <Badge tone="ok">{t("totp.on")}</Badge> : <Badge>{t("totp.off")}</Badge>}
      >
        {user.totp_enabled ? (
          <div className="flex flex-wrap gap-2">
            <Button variant="secondary" onClick={() => openDialog("replace")}>
              {t("totp.replace")}
            </Button>
            <Button variant="ghost" className="text-danger" onClick={() => openDialog("remove")}>
              {t("totp.remove")}
            </Button>
          </div>
        ) : (
          <Button variant="primary" icon={<ShieldCheck className="size-4" />} onClick={() => openDialog("enrol")}>
            {t("totp.enrol")}
          </Button>
        )}
      </Section>
      <PasswordSection />
      <TotpDialog open={dialog !== null} onOpenChange={(o) => !o && setDialog(null)} mode={mode} />
    </>
  );
}

interface Created {
  kind: CredentialKind;
  item: DriveCredential;
  secret: string;
}

function CreateCredentialDialog({ kind, open, onOpenChange, onCreated }: { kind: CredentialKind; open: boolean; onOpenChange: (o: boolean) => void; onCreated: (c: Created) => void }) {
  const { t } = useTranslation();
  const user = useUser();
  const [label, setLabel] = useState("");
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    if (!open) {
      setLabel("");
      setPassword("");
      setCode("");
      setError(null);
    }
  }, [open]);
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={kind === "app-passwords" ? t("creds.newAppPassword") : t("creds.newS3")}
      description={t("creds.confirmIdentity")}
      onSubmit={async () => {
        setBusy(true);
        setError(null);
        try {
          const res = await credentials.create(kind, { label: label.trim(), password, totp_code: user.totp_enabled ? code : undefined });
          onCreated({ kind, item: res, secret: res.password ?? res.secret_access_key ?? "" });
          onOpenChange(false);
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
          <Button type="submit" variant="primary" loading={busy} disabled={!label.trim() || !password}>
            {t("common.create")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <Field label={t("creds.label")} hint={t("creds.labelHint")}>
          {(id, d) => <Input id={id} aria-describedby={d} autoFocus maxLength={128} value={label} onChange={(e) => setLabel(e.target.value)} placeholder={kind === "app-passwords" ? "rclone @ laptop" : "backup-server"} required />}
        </Field>
        <Field label={t("auth.password")}>
          {(id) => <PasswordInput id={id} autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} required />}
        </Field>
        {user.totp_enabled && (
          <Field label={t("auth.totpCode")}>
            {(id) => (
              <Input id={id} inputMode="numeric" autoComplete="one-time-code" maxLength={6} className="font-mono tracking-[0.3em]" value={code} onChange={(e) => setCode(e.target.value.replace(/\D/g, ""))} required />
            )}
          </Field>
        )}
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

function snippets(kind: CredentialKind, username: string, id: string, secret: string) {
  const origin = location.origin;
  if (kind === "app-passwords") {
    return {
      endpoint: `${origin}/webdav/`,
      rclone: `rclone config create tgd webdav \\\n  url=${origin}/webdav/ vendor=other \\\n  user=${username} pass=${secret} --obscure`,
    };
  }
  return {
    endpoint: `${origin}/s3`,
    rclone: [
      "[tgd-s3]",
      "type = s3",
      "provider = Other",
      "env_auth = false",
      `access_key_id = ${id}`,
      `secret_access_key = ${secret}`,
      "region = us-east-1",
      `endpoint = ${origin}/s3`,
      "force_path_style = true",
      "list_version = 2",
      "upload_cutoff = 64Mi",
      "chunk_size = 16Mi",
      "upload_concurrency = 2",
    ].join("\n"),
  };
}

function SecretDialog({ created, onClose }: { created: Created | null; onClose: () => void }) {
  const { t } = useTranslation();
  const user = useUser();
  if (!created) return null;
  const s = snippets(created.kind, user.username, created.item.id, created.secret);
  const isS3 = created.kind === "s3-credentials";
  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onClose()}
      width="lg"
      title={t("creds.createdTitle", { label: created.item.label })}
      description={t("creds.createdLead")}
      footer={
        <Button variant="primary" onClick={onClose}>
          {t("creds.done")}
        </Button>
      }
    >
      <div className="flex flex-col gap-4">
        {isS3 && (
          <Field label={t("creds.accessKey")}>{() => <CopyField value={created.item.id} label={t("creds.accessKey")} />}</Field>
        )}
        {!isS3 && <Field label={t("auth.username")}>{() => <CopyField value={user.username} label={t("auth.username")} />}</Field>}
        <Field label={isS3 ? t("creds.secretKey") : t("creds.appPassword")}>{() => <CopyField value={created.secret} label={t("creds.secret")} secret />}</Field>
        <Field label={t("creds.endpoint")}>{() => <CopyField value={s.endpoint} label={t("creds.endpoint")} />}</Field>
        <div>
          <p className="mb-1.5 text-sm font-medium">{isS3 ? t("creds.rcloneS3") : t("creds.rcloneDav")}</p>
          <CodeBlock code={s.rclone} label="rclone" />
        </div>
        {location.protocol !== "https:" && !/^(localhost|127\.|\[::1\])/.test(location.hostname) && <Notice tone="warn">{t("creds.httpsWarn")}</Notice>}
      </div>
    </Dialog>
  );
}

function CredentialList({ kind, onNew }: { kind: CredentialKind; onNew: () => void }) {
  const { t, i18n } = useTranslation();
  const q = useQuery({ queryKey: ["credentials", kind], queryFn: () => credentials.list(kind) });
  const qc = useQueryClient();
  const [revoke, setRevoke] = useState<DriveCredential | null>(null);
  const items = q.data?.items ?? [];
  return (
    <>
      {q.isPending ? (
        <div className="flex h-12 items-center">
          <Spinner />
        </div>
      ) : q.isError ? (
        <Notice tone="danger">{errorMessage(q.error, t)}</Notice>
      ) : items.length === 0 ? (
        <div className="flex items-center justify-between gap-4 rounded-xl border border-dashed border-line px-4 py-4 text-sm text-ink-2">
          <span>{t("creds.none")}</span>
          <Button size="sm" variant="secondary" icon={<Plus className="size-4" />} onClick={onNew}>
            {t("common.create")}
          </Button>
        </div>
      ) : (
        <ul className="divide-y divide-line rounded-xl border border-line">
          {items.map((c) => (
            <li key={c.id} className="flex items-center gap-3 px-4 py-2.5">
              <KeyRound className="size-4 shrink-0 text-ink-3" />
              <div className="min-w-0 flex-1">
                <div className="truncate text-sm">{c.label}</div>
                <div className="truncate text-xs text-ink-2">
                  {kind === "s3-credentials" && <span className="mr-2 font-mono">{c.id}</span>}
                  {t("creds.createdAt", { date: formatDate(c.created_at, i18n.language) })}
                </div>
              </div>
              <IconButton label={t("creds.revoke")} size="sm" onClick={() => setRevoke(c)}>
                <Trash2 className="size-4" />
              </IconButton>
            </li>
          ))}
        </ul>
      )}
      <ConfirmDialog
        open={!!revoke}
        onOpenChange={(o) => !o && setRevoke(null)}
        title={t("creds.revokeTitle", { label: revoke?.label ?? "" })}
        body={t("creds.revokeBody")}
        confirmLabel={t("creds.revoke")}
        danger
        onConfirm={async () => {
          if (!revoke) return;
          try {
            await credentials.revoke(kind, revoke.id);
            toast.success(t("creds.revoked"));
          } catch (e) {
            toast.error(errorMessage(e, t));
          } finally {
            void qc.invalidateQueries({ queryKey: ["credentials", kind] });
          }
        }}
      />
    </>
  );
}

function ConnectionsTab() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const user = useUser();
  const [creating, setCreating] = useState<CredentialKind | null>(null);
  const [created, setCreated] = useState<Created | null>(null);
  const origin = location.origin;
  return (
    <>
      <Section
        title={
          <span className="inline-flex items-center gap-2">
            <HardDrive className="size-4 text-ink-3" /> {t("creds.davTitle")}
          </span>
        }
        lead={t("creds.davLead")}
        action={
          <Button size="sm" variant="secondary" icon={<Plus className="size-4" />} onClick={() => setCreating("app-passwords")}>
            {t("creds.newAppPassword")}
          </Button>
        }
      >
        <div className="mb-4 grid gap-2 sm:grid-cols-2">
          <CopyField value={`${origin}/webdav/`} label={t("creds.endpoint")} />
          <CopyField value={user.username} label={t("auth.username")} mono={false} />
        </div>
        <CredentialList kind="app-passwords" onNew={() => setCreating("app-passwords")} />
      </Section>
      <Section
        title={
          <span className="inline-flex items-center gap-2">
            <Globe2 className="size-4 text-ink-3" /> {t("creds.s3Title")}
          </span>
        }
        lead={t("creds.s3Lead")}
        action={
          <Button size="sm" variant="secondary" icon={<Plus className="size-4" />} onClick={() => setCreating("s3-credentials")}>
            {t("creds.newS3")}
          </Button>
        }
      >
        <dl className="mb-4 grid grid-cols-[auto_1fr] gap-x-6 gap-y-1.5 text-sm">
          <dt className="text-ink-2">{t("creds.endpoint")}</dt>
          <dd className="truncate font-mono text-xs leading-5">{origin}/s3</dd>
          <dt className="text-ink-2">{t("creds.region")}</dt>
          <dd className="font-mono text-xs leading-5">us-east-1</dd>
          <dt className="text-ink-2">{t("creds.bucket")}</dt>
          <dd className="font-mono text-xs leading-5">drive</dd>
          <dt className="text-ink-2">{t("creds.addressing")}</dt>
          <dd className="text-xs leading-5">{t("creds.pathStyle")}</dd>
        </dl>
        <CredentialList kind="s3-credentials" onNew={() => setCreating("s3-credentials")} />
      </Section>
      <p className="flex items-center gap-2 pt-2 text-xs text-ink-3">
        <Link2 className="size-3.5" /> {t("creds.revokeNote")}
      </p>
      {creating && (
        <CreateCredentialDialog
          kind={creating}
          open
          onOpenChange={(o) => !o && setCreating(null)}
          onCreated={(c) => {
            setCreated(c);
            void qc.invalidateQueries({ queryKey: ["credentials", c.kind] });
          }}
        />
      )}
      <SecretDialog created={created} onClose={() => setCreated(null)} />
    </>
  );
}

export default function SettingsPage() {
  const { t } = useTranslation();
  const { tab } = useParams();
  useEffect(() => {
    document.title = `${t("nav.settings")} · TelegramDrive`;
  }, [t]);
  if (tab && !TABS.includes(tab as Tab)) return <Navigate to="/settings" replace />;
  const current: Tab = (tab as Tab) ?? "general";
  return (
    <div className="scroll-thin min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto w-full max-w-3xl px-4 pt-4 pb-16 md:px-8">
        <h1 className="text-lg font-semibold">{t("nav.settings")}</h1>
        <nav className="mt-4 flex gap-1 border-b border-line" aria-label={t("nav.settings")}>
          {TABS.map((v) => (
            <NavLink
              key={v}
              to={v === "general" ? "/settings" : `/settings/${v}`}
              end
              className={({ isActive }) =>
                cn(
                  "-mb-px border-b-2 px-3 pb-2.5 text-sm transition-colors",
                  isActive || (v === "general" && current === "general") ? "border-accent font-medium text-ink" : "border-transparent text-ink-2 hover:text-ink",
                )
              }
            >
              {t(`settings.tabs.${v}`)}
            </NavLink>
          ))}
        </nav>
        <div className="anim-fade" key={current}>
          {current === "general" && <GeneralTab />}
          {current === "security" && <SecurityTab />}
          {current === "connections" && <ConnectionsTab />}
        </div>
      </div>
    </div>
  );
}
