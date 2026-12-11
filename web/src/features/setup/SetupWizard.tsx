import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Bot, Check, LogIn, ShieldAlert, ShieldCheck, UserRound } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Navigate, useNavigate, useSearchParams } from "react-router";
import { admin, adminAccounts, auth, setup } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { AdminAccount, SetupStep } from "@/api/types";
import { FullPageLoader } from "@/app/App";
import { meKey, useMe } from "@/app/session";
import { Badge, Button, CheckboxField, Field, Input, Notice, PasswordInput } from "@/components/ui/controls";
import { AddAccountPanel } from "@/features/admin/AddAccount";
import { AuthLayout } from "@/features/auth/AuthLayout";
import { NewPasswordFields, passwordOk } from "@/features/auth/passwords";
import { parseChannelId } from "@/lib/channel";
import { cn } from "@/lib/cn";

const STEPS: SetupStep[] = ["admin", "encryption", "accounts", "channel", "done"];

function Progress({ step }: { step: SetupStep }) {
  const { t } = useTranslation();
  const at = STEPS.indexOf(step);
  return (
    <ol className="mb-6 flex items-center gap-2" aria-label={t("setup.progress")}>
      {STEPS.slice(0, 4).map((s, i) => (
        <li key={s} className="flex min-w-0 flex-1 flex-col gap-1.5" aria-current={i === at ? "step" : undefined}>
          <span className={cn("h-1 rounded-full transition-colors", i < at ? "bg-accent" : i === at ? "bg-accent/60" : "bg-line")} />
          <span className={cn("truncate text-2xs", i === at ? "font-medium text-ink" : "text-ink-3")}>{t(`setup.steps.${s}`)}</span>
        </li>
      ))}
    </ol>
  );
}

function Panel({ title, lead, children }: { title: ReactNode; lead?: ReactNode; children: ReactNode }) {
  return (
    <section className="anim-fade rounded-2xl border border-line bg-raised px-6 pt-7 pb-6 shadow-[0_1px_2px_rgb(0_0_0/0.04)] md:px-8">
      <h1 className="text-xl font-semibold tracking-[-0.01em]">{title}</h1>
      {lead && <p className="mt-1.5 text-sm text-ink-2">{lead}</p>}
      <div className="mt-6">{children}</div>
    </section>
  );
}

function AdminStep({ onDone }: { onDone: () => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [params] = useSearchParams();
  const oidcFlow = params.get("oidc") === "1";
  const oidcErrorCode = params.get("oidc_error");
  const oidcErrorMessage = oidcErrorCode
    ? t(`auth.oidcErrors.${oidcErrorCode}`, { defaultValue: t("errors.unknown") })
    : null;

  const providers = useQuery({ queryKey: ["auth-providers"], queryFn: auth.providers });
  const pending = useQuery({
    queryKey: ["setup-oidc-pending"],
    queryFn: setup.oidcPending,
    enabled: oidcFlow,
    staleTime: 0,
  });

  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [setupToken, setSetupToken] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (pending.data?.pending && pending.data.suggested_username && !username) {
      setUsername(pending.data.suggested_username);
    }
  }, [pending.data, username]);

  if (oidcFlow && pending.data?.pending) {
    return (
      <Panel title={t("setup.oidcAdminTitle")} lead={t("setup.oidcAdminLead")}>
        <form
          className="flex flex-col gap-4"
          onSubmit={async (e) => {
            e.preventDefault();
            setBusy(true);
            setError(null);
            try {
              const me = await setup.oidcAdmin({ setup_token: setupToken.trim(), username: username.trim() });
              qc.setQueryData(meKey, me);
              onDone();
            } catch (err) {
              setError(errorMessage(err, t));
            } finally {
              setBusy(false);
            }
          }}
        >
          {pending.data.email && <Notice tone="accent">{t("setup.oidcSignedInAs", { email: pending.data.email })}</Notice>}
          <Field label={t("auth.username")} hint={t("auth.usernameHint")}>
            {(id, d) => (
              <Input id={id} aria-describedby={d} autoComplete="username" autoCapitalize="none" spellCheck={false} value={username} onChange={(e) => setUsername(e.target.value)} pattern="[A-Za-z0-9._\-]{1,32}" required />
            )}
          </Field>
          <Field label={t("setup.oidcSetupKey")}>
            {(id) => <PasswordInput id={id} autoFocus autoComplete="off" value={setupToken} onChange={(e) => setSetupToken(e.target.value)} required />}
          </Field>
          {error && <Notice tone="danger">{error}</Notice>}
          <Button type="submit" variant="primary" loading={busy} disabled={!username.trim() || !setupToken.trim()} className="mt-1">
            {t("setup.oidcClaimAdmin")}
          </Button>
        </form>
      </Panel>
    );
  }

  const canStartOIDC = providers.data?.oidc.enabled === true && providers.data.setup_token_configured;
  const oidcHref = `${providers.data?.oidc.login_url ?? "/api/auth/oidc/login"}?next=${encodeURIComponent("/setup")}`;

  return (
    <Panel title={t("setup.adminTitle")} lead={t("setup.adminLead")}>
      {oidcErrorMessage && !error && (
        <div className="mb-4">
          <Notice tone="danger">{oidcErrorMessage}</Notice>
        </div>
      )}
      {canStartOIDC && (
        <div className="mb-4 flex flex-col gap-4">
          <Button
            type="button"
            variant="secondary"
            className="w-full"
            icon={<LogIn className="size-4" />}
            onClick={() => {
              window.location.assign(oidcHref);
            }}
          >
            {t("setup.oidcStart", { provider: providers.data?.oidc.display_name || "SSO" })}
          </Button>
          <div className="flex items-center gap-3 text-xs text-ink-3">
            <span className="h-px flex-1 bg-line" />
            <span>{t("setup.oidcOrLocal")}</span>
            <span className="h-px flex-1 bg-line" />
          </div>
        </div>
      )}
      <form
        className="flex flex-col gap-4"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          setError(null);
          try {
            const me = await setup.admin({ username: username.trim(), password });
            qc.setQueryData(meKey, me);
            onDone();
          } catch (err) {
            setError(errorMessage(err, t));
          } finally {
            setBusy(false);
          }
        }}
      >
        <Field label={t("auth.username")} hint={t("auth.usernameHint")}>
          {(id, d) => (
            <Input id={id} aria-describedby={d} autoFocus autoComplete="username" autoCapitalize="none" spellCheck={false} value={username} onChange={(e) => setUsername(e.target.value)} pattern="[A-Za-z0-9._\-]{1,64}" required />
          )}
        </Field>
        <NewPasswordFields password={password} confirm={confirm} onPassword={setPassword} onConfirm={setConfirm} />
        {error && <Notice tone="danger">{error}</Notice>}
        <Button type="submit" variant="primary" loading={busy} disabled={!username.trim() || !passwordOk(password, confirm)} className="mt-1">
          {t("setup.createAdmin")}
        </Button>
      </form>
    </Panel>
  );
}

function EncryptionStep({ onDone }: { onDone: () => void }) {
  const { t } = useTranslation();
  const [mode, setMode] = useState<"encrypt" | "plain">("encrypt");
  const [pass, setPass] = useState("");
  const [confirm, setConfirm] = useState("");
  const [stored, setStored] = useState(false);
  const [plainOk, setPlainOk] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const ready = mode === "encrypt" ? passwordOk(pass, confirm) && stored : plainOk;
  const choice = (v: "encrypt" | "plain", icon: ReactNode, title: string, body: string) => (
    <label
      className={cn(
        "flex cursor-pointer gap-3 rounded-xl border p-4 transition-colors",
        mode === v ? "border-accent bg-accent-soft/60" : "border-line hover:bg-hover",
      )}
    >
      <input type="radio" name="enc" className="sr-only" checked={mode === v} onChange={() => setMode(v)} />
      <span className={cn("mt-0.5 shrink-0", mode === v ? "text-accent" : "text-ink-3")}>{icon}</span>
      <span>
        <span className="block text-sm font-medium">{title}</span>
        <span className="mt-0.5 block text-xs text-ink-2">{body}</span>
      </span>
    </label>
  );
  return (
    <Panel title={t("setup.encTitle")} lead={t("setup.encLead")}>
      <form
        className="flex flex-col gap-4"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          setError(null);
          try {
            await setup.encryption({ passphrase: mode === "encrypt" ? pass : null });
            onDone();
          } catch (err) {
            setError(errorMessage(err, t));
          } finally {
            setBusy(false);
          }
        }}
      >
        <div role="radiogroup" className="grid gap-2">
          {choice("encrypt", <ShieldCheck className="size-5" />, t("setup.encOn"), t("setup.encOnBody"))}
          {choice("plain", <ShieldAlert className="size-5" />, t("setup.encOff"), t("setup.encOffBody"))}
        </div>
        {mode === "encrypt" ? (
          <>
            <NewPasswordFields password={pass} confirm={confirm} onPassword={setPass} onConfirm={setConfirm} label={t("setup.passphrase")} confirmLabel={t("setup.confirmPassphrase")} autoComplete="off" />
            <Notice tone="warn">{t("setup.passphraseWarn")}</Notice>
            <CheckboxField checked={stored} onCheckedChange={setStored} label={t("setup.passphraseStored")} />
          </>
        ) : (
          <CheckboxField checked={plainOk} onCheckedChange={setPlainOk} label={t("setup.plainConfirm")} />
        )}
        {error && <Notice tone="danger">{error}</Notice>}
        <Button type="submit" variant="primary" loading={busy} disabled={!ready} className="mt-1">
          {mode === "encrypt" ? t("setup.encrypt") : t("setup.continuePlain")}
        </Button>
      </form>
    </Panel>
  );
}

function AccountRow({ a }: { a: AdminAccount }) {
  const { t } = useTranslation();
  const usable = a.enabled && (a.kind === "bot" || a.premium);
  return (
    <li className="flex items-center gap-3 py-2.5">
      <span className="inline-flex size-8 items-center justify-center rounded-full bg-hover text-ink-2">
        {a.kind === "bot" ? <Bot className="size-4" /> : <UserRound className="size-4" />}
      </span>
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm">{a.label || a.username || a.id}</div>
        <div className="truncate text-xs text-ink-2">{a.username ? `@${a.username}` : a.kind === "bot" ? t("accounts.bot") : t("accounts.userSession")}</div>
      </div>
      {a.premium && <Badge tone="accent">{t("accounts.premium")}</Badge>}
      {usable ? <Check className="size-4 text-ok" aria-label={t("setup.usable")} /> : <Badge tone="warn">{t("setup.notUsable")}</Badge>}
    </li>
  );
}

function AccountsStep({ onDone }: { onDone: () => void }) {
  const { t } = useTranslation();
  const list = useQuery({ queryKey: ["admin", "accounts"], queryFn: adminAccounts.list });
  const accounts = list.data?.accounts ?? [];
  return (
    <Panel title={t("setup.accTitle")} lead={t("setup.accLead")}>
      {accounts.length > 0 && (
        <ul className="mb-6 divide-y divide-line border-y border-line">
          {accounts.map((a) => (
            <AccountRow key={a.id} a={a} />
          ))}
        </ul>
      )}
      <AddAccountPanel
        api={adminAccounts}
        serverApiConfigured={list.data?.server_api_configured}
        onAdded={() => {
          void list.refetch();
          onDone();
        }}
      />
    </Panel>
  );
}

function ChannelStep({ onDone }: { onDone: () => void }) {
  const { t } = useTranslation();
  const me = useMe();
  const accounts = useQuery({ queryKey: ["admin", "accounts"], queryFn: adminAccounts.list });
  const canCreate = (accounts.data?.accounts ?? []).some(
    (a) => a.kind === "user" && a.premium && a.enabled && (!a.owner_user_id || a.owner_user_id === me.data?.user.id),
  );
  const [mode, setMode] = useState<"existing" | "create">("existing");
  const [raw, setRaw] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    if (canCreate) setMode("create");
  }, [canCreate]);
  const id = parseChannelId(raw);
  return (
    <Panel title={t("setup.chTitle")} lead={t("setup.chLead")}>
      <form
        className="flex flex-col gap-4"
        onSubmit={async (e) => {
          e.preventDefault();
          if (!me.data) return;
          setBusy(true);
          setError(null);
          try {
            await admin.addChannel({ owner_user_id: me.data.user.id, telegram_id: mode === "existing" ? id! : undefined });
            onDone();
          } catch (err) {
            setError(errorMessage(err, t));
          } finally {
            setBusy(false);
          }
        }}
      >
        {canCreate && (
          <div className="grid grid-cols-2 gap-1 rounded-xl bg-hover p-1" role="radiogroup">
            {(["create", "existing"] as const).map((m) => (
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
        )}
        {mode === "create" ? (
          <p className="text-sm text-ink-2">{t("setup.chCreateBody")}</p>
        ) : (
          <>
            <ol className="list-decimal space-y-1 pl-5 text-sm text-ink-2">
              <li>{t("setup.chHow1")}</li>
              <li>{t("setup.chHow2")}</li>
              <li>{t("setup.chHow3")}</li>
            </ol>
            <Field label={t("setup.chId")} hint={t("setup.chIdHint")} error={raw && id === null ? t("setup.chIdInvalid") : undefined}>
              {(fid, d) => (
                <Input id={fid} aria-describedby={d} inputMode="numeric" className="font-mono" placeholder="-1001234567890" value={raw} onChange={(e) => setRaw(e.target.value)} required />
              )}
            </Field>
          </>
        )}
        {error && <Notice tone="danger">{error}</Notice>}
        <Button type="submit" variant="primary" loading={busy} disabled={mode === "existing" && id === null} className="mt-1">
          {mode === "create" ? t("setup.chCreateAction") : t("setup.chConnect")}
        </Button>
      </form>
    </Panel>
  );
}

function DoneStep() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  return (
    <Panel title={t("setup.doneTitle")} lead={t("setup.doneLead")}>
      <div className="flex flex-wrap gap-2">
        <Button variant="primary" onClick={() => navigate("/files")}>
          {t("setup.openDrive")}
        </Button>
        <Button variant="secondary" onClick={() => navigate("/admin/users")}>
          {t("setup.inviteUsers")}
        </Button>
      </div>
    </Panel>
  );
}

export function SetupWizard() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const status = useQuery({ queryKey: ["setup"], queryFn: setup.status, staleTime: 0 });
  const step = status.data?.step;
  const me = useMe();
  const navigate = useNavigate();
  // Arriving from a finished setup shows the "done" panel only right after the last step.
  const [justFinished, setJustFinished] = useState(false);
  const advance = () => {
    void qc.invalidateQueries({ queryKey: ["setup"] });
    void qc.invalidateQueries({ queryKey: ["admin"] });
  };
  useEffect(() => {
    document.title = `${t("setup.title")} · TelegramDrive`;
  }, [t]);

  if (status.isPending || (step !== "admin" && me.isPending)) return <FullPageLoader />;
  if (status.isError)
    return (
      <AuthLayout>
        <Notice tone="danger" action={<Button size="sm" onClick={() => void status.refetch()}>{t("common.retry")}</Button>}>
          {errorMessage(status.error, t)}
        </Notice>
      </AuthLayout>
    );
  if (step !== "admin" && !me.data) return <Navigate to="/login?next=%2Fsetup" replace />;
  if (step !== "admin" && me.data?.user.role !== "admin") return <Navigate to="/files" replace />;
  if (step === "done" && !justFinished) return <Navigate to="/files" replace />;

  const shown: SetupStep = step ?? "admin";
  return (
    <AuthLayout wide>
      <Progress step={shown} />
      {shown === "admin" && <AdminStep onDone={advance} />}
      {shown === "encryption" && <EncryptionStep onDone={advance} />}
      {shown === "accounts" && <AccountsStep onDone={advance} />}
      {shown === "channel" && (
        <ChannelStep
          onDone={() => {
            setJustFinished(true);
            advance();
          }}
        />
      )}
      {shown === "done" && <DoneStep />}
      {(shown === "accounts" || shown === "channel") && (
        <p className="mt-4 text-center text-xs text-ink-3">
          {t("setup.later")}{" "}
          <button type="button" className="text-accent hover:underline" onClick={() => navigate("/files")}>
            {t("setup.skip")}
          </button>
        </p>
      )}
    </AuthLayout>
  );
}
