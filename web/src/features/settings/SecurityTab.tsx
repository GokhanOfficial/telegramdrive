import { ExternalLink, Fingerprint, Monitor, Smartphone } from "lucide-react";
import { useState, type FormEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { errorMessage } from "@/api/errors";
import { findNode, type KratosFlow, type KratosNode, type KratosSession } from "@/api/kratos";
import { useAuthConfig } from "@/app/session";
import { Badge, Button, Field, Input, Notice, Spinner } from "@/components/ui/controls";
import { CopyField } from "@/components/ui/CopyField";
import { Dialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { authErrorText } from "@/features/auth/authErrors";
import { KratosLogin } from "@/features/auth/KratosLogin";
import { NewPasswordFields, passwordOk } from "@/features/auth/passwords";
import { formatDate, formatDateTime } from "@/lib/format";
import { describeUserAgent } from "@/lib/userAgent";
import { passkeysSupported } from "@/lib/webauthn";
import { useRevokeSession, useSessions, useSettingsFlow, useSettingsSubmit, type SettingsAction } from "./kratosSettings";
import { Section } from "./Section";

/** Sign-in security: a link to the central account portal, or the Kratos settings flow right here. */
export function SecurityTab() {
  const { t } = useTranslation();
  const config = useAuthConfig();
  if (!config.data) return config.isError ? <Notice tone="danger">{errorMessage(config.error, t)}</Notice> : <Spinner />;
  const { kratos_public_url: base, portal_settings_url: portal } = config.data;
  if (portal) {
    return (
      <Section title={t("security.title")} lead={t("security.portalLead")}>
        <a
          href={portal}
          target="_blank"
          rel="noreferrer"
          className="inline-flex h-9 items-center gap-2 rounded-lg border border-line-strong bg-raised px-3.5 text-sm font-medium text-ink hover:bg-hover"
        >
          {t("nav.accountPortal")}
          <ExternalLink className="size-4 text-ink-2" aria-hidden />
        </a>
      </Section>
    );
  }
  return (
    <>
      <FlowSections base={base} />
      <SessionsSection base={base} />
    </>
  );
}

function FlowSections({ base }: { base: string }) {
  const { t } = useTranslation();
  const { data: flow, error, isError, refetch } = useSettingsFlow(base);
  if (!flow) {
    return (
      <Section title={t("security.title")}>
        {isError ? (
          <Notice tone="danger" action={<Button size="sm" onClick={() => void refetch()}>{t("common.retry")}</Button>}>
            {authErrorText(t, error)}
          </Notice>
        ) : (
          <Spinner />
        )}
      </Section>
    );
  }
  const props = { base, flow };
  return (
    <>
      {findNode(flow, "passkey_create_data") && <PasskeySection {...props} />}
      {findNode(flow, "password") && <PasswordSection base={base} />}
      {(findNode(flow, "totp_code") || findNode(flow, "totp_unlink")) && <TotpSection {...props} />}
      {flow.ui.nodes.some((n) => n.group === "lookup_secret") && <RecoverySection {...props} />}
    </>
  );
}

interface SectionProps {
  base: string;
  flow: KratosFlow;
}

/** Error of the last change plus the "confirm it's you" dialog, shared by every section. */
function ActionStatus({ base, action }: { base: string; action: SettingsAction }) {
  const { t } = useTranslation();
  return (
    <>
      {action.error && (
        <div role="alert">
          <Notice tone="danger">{authErrorText(t, action.error)}</Notice>
        </div>
      )}
      <Dialog open={action.confirming} onOpenChange={(open) => !open && action.cancelConfirm()} width="sm" title={t("security.confirmTitle")} description={t("security.confirmLead")}>
        <KratosLogin base={base} refresh onDone={action.confirmed} />
      </Dialog>
    </>
  );
}

function PasskeySection({ base, flow }: SectionProps) {
  const { t, i18n } = useTranslation();
  const action = useSettingsSubmit(base);
  const supported = passkeysSupported();
  const passkeys = flow.ui.nodes.filter((n) => n.attributes.name === "passkey_remove").map((n: KratosNode) => {
    const context = n.meta?.label?.context ?? {};
    const known = typeof context.display_name === "string" ? context.display_name : "";
    return {
      id: String(n.attributes.value ?? ""),
      // Kratos calls a passkey of an unknown authenticator "unnamed".
      name: known && known !== "unnamed" ? known : t("auth.passkey"),
      added: typeof context.added_at === "string" ? formatDate(context.added_at, i18n.language) : null,
    };
  });
  return (
    <Section title={t("passkeys.title")} lead={t("passkeys.lead")}>
      <div className="flex flex-col gap-4">
        {passkeys.length > 0 && (
          <ul className="divide-y divide-line rounded-xl border border-line">
            {passkeys.map((p) => (
              <li key={p.id} className="flex items-center gap-3 px-4 py-3">
                <Fingerprint className="size-4 shrink-0 text-ink-3" aria-hidden />
                <div className="min-w-0 flex-1">
                  <div className="truncate text-sm">{p.name}</div>
                  {p.added && <div className="text-xs text-ink-2">{t("passkeys.added", { date: p.added })}</div>}
                </div>
                <Button
                  size="sm"
                  variant="ghost"
                  className="text-danger"
                  aria-label={t("passkeys.removeNamed", { name: p.name })}
                  disabled={action.pending}
                  onClick={() => action.submit({ kind: "passkey_remove", id: p.id }, () => toast.success(t("passkeys.removed")))}
                >
                  {t("passkeys.remove")}
                </Button>
              </li>
            ))}
          </ul>
        )}
        <ActionStatus base={base} action={action} />
        <Button
          variant="primary"
          className="self-start"
          icon={<Fingerprint className="size-4" />}
          loading={action.pending}
          disabled={!supported}
          onClick={() => action.submit({ kind: "passkey_add" }, () => toast.success(t("passkeys.created")))}
        >
          {t("passkeys.add")}
        </Button>
        {!supported && <p className="text-xs text-ink-2">{t("passkeys.unsupported")}</p>}
      </div>
    </Section>
  );
}

const MIN_PASSWORD = 8;

function PasswordSection({ base }: { base: string }) {
  const { t } = useTranslation();
  const action = useSettingsSubmit(base);
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  return (
    <Section title={t("password.title")} lead={t("password.lead")}>
      <form
        className="flex max-w-sm flex-col gap-4"
        onSubmit={(e) => {
          e.preventDefault();
          action.submit({ kind: "password", password }, () => {
            setPassword("");
            setConfirm("");
            toast.success(t("password.changed"));
          });
        }}
      >
        <NewPasswordFields password={password} confirm={confirm} onPassword={setPassword} onConfirm={setConfirm} label={t("password.new")} confirmLabel={t("password.confirm")} min={MIN_PASSWORD} />
        <ActionStatus base={base} action={action} />
        <Button type="submit" className="self-start" loading={action.pending} disabled={!passwordOk(password, confirm, MIN_PASSWORD)}>
          {t("password.change")}
        </Button>
      </form>
    </Section>
  );
}

function TotpSection({ base, flow }: SectionProps) {
  const { t } = useTranslation();
  const action = useSettingsSubmit(base);
  const [code, setCode] = useState("");
  const active = findNode(flow, "totp_unlink") !== undefined;
  const qr = findNode(flow, "totp_qr")?.attributes.src;
  const secret = findNode(flow, "totp_secret_key")?.attributes.text?.text;
  const submit = (e: FormEvent) => {
    e.preventDefault();
    action.submit({ kind: "totp_add", code: code.replace(/\s+/g, "") }, () => {
      setCode("");
      toast.success(t("totp.enabled"));
    });
  };
  return (
    <Section title={t("totp.title")} lead={t("totp.lead")} action={active ? <Badge tone="ok">{t("totp.on")}</Badge> : <Badge>{t("totp.off")}</Badge>}>
      {active ? (
        <div className="flex flex-col gap-4">
          <ActionStatus base={base} action={action} />
          <Button variant="ghost" className="self-start text-danger" loading={action.pending} onClick={() => action.submit({ kind: "totp_remove" }, () => toast.success(t("totp.removed")))}>
            {t("totp.remove")}
          </Button>
        </div>
      ) : (
        <form className="flex flex-col gap-5 sm:flex-row sm:items-start" onSubmit={submit}>
          {/* Authenticator apps read dark-on-light codes only. */}
          {qr && <img src={qr} alt={t("totp.qrAlt")} width={168} height={168} className="shrink-0 rounded-lg bg-white p-2" />}
          <div className="flex min-w-0 flex-1 flex-col gap-4">
            <ol className="list-decimal space-y-1.5 pl-4 text-sm text-ink-2">
              <li>{t("totp.step1")}</li>
              <li>{t("totp.step2")}</li>
            </ol>
            {secret && (
              <div>
                <p className="mb-1.5 text-xs text-ink-2">{t("totp.manual")}</p>
                <CopyField value={secret} label={t("totp.secret")} />
              </div>
            )}
            <Field label={t("auth.totpCode")}>
              {(id) => (
                <Input id={id} inputMode="numeric" autoComplete="one-time-code" className="max-w-48 font-mono tracking-[0.3em]" value={code} onChange={(e) => setCode(e.target.value)} required />
              )}
            </Field>
            <ActionStatus base={base} action={action} />
            <Button type="submit" variant="primary" className="self-start" loading={action.pending} disabled={!code}>
              {t("totp.verifyEnable")}
            </Button>
          </div>
        </form>
      )}
    </Section>
  );
}

/** The unused codes of a settings flow, or null while Kratos does not show them. */
function recoveryCodes(flow: KratosFlow): string[] | null {
  const list = findNode(flow, "lookup_secret_codes")?.attributes.text?.context?.secrets;
  if (!Array.isArray(list)) return null;
  return (list as { context?: { secret?: unknown; used_at?: unknown } }[])
    .filter((s) => typeof s.context?.secret === "string" && !s.context.used_at)
    .map((s) => String(s.context?.secret));
}

function RecoverySection({ base, flow }: SectionProps) {
  const { t } = useTranslation();
  const action = useSettingsSubmit(base);
  const codes = recoveryCodes(flow);
  const unconfirmed = findNode(flow, "lookup_secret_confirm") !== undefined;
  const canDisable = findNode(flow, "lookup_secret_disable") !== undefined;
  const active = canDisable || findNode(flow, "lookup_secret_reveal") !== undefined;

  let buttons: ReactNode;
  if (unconfirmed) {
    buttons = (
      <Button variant="primary" loading={action.pending} onClick={() => action.submit({ kind: "recovery", action: "confirm" }, () => toast.success(t("recovery.saved")))}>
        {t("recovery.confirm")}
      </Button>
    );
  } else {
    buttons = (
      <>
        {active && !codes && (
          <Button disabled={action.pending} onClick={() => action.submit({ kind: "recovery", action: "reveal" })}>
            {t("recovery.reveal")}
          </Button>
        )}
        <Button disabled={action.pending} onClick={() => action.submit({ kind: "recovery", action: "regenerate" })}>
          {active ? t("recovery.regenerate") : t("recovery.create")}
        </Button>
        {canDisable && (
          <Button variant="ghost" className="text-danger" disabled={action.pending} onClick={() => action.submit({ kind: "recovery", action: "disable" }, () => toast.success(t("recovery.disabled")))}>
            {t("totp.remove")}
          </Button>
        )}
      </>
    );
  }
  return (
    <Section title={t("recovery.title")} lead={t("recovery.lead")} action={active ? <Badge tone="ok">{t("totp.on")}</Badge> : undefined}>
      <div className="flex flex-col gap-4">
        {codes && (
          <>
            <ul className="grid max-w-md grid-cols-2 gap-x-6 gap-y-1 rounded-lg border border-line bg-shelf p-3 font-mono text-sm" aria-label={t("recovery.title")}>
              {codes.map((c) => (
                <li key={c}>{c}</li>
              ))}
            </ul>
            <CopyField value={codes.join(" ")} label={t("recovery.copy")} />
          </>
        )}
        <ActionStatus base={base} action={action} />
        <div className="flex flex-wrap gap-2">{buttons}</div>
      </div>
    </Section>
  );
}

function SessionsSection({ base }: { base: string }) {
  const { t, i18n } = useTranslation();
  const sessions = useSessions(base);
  const revoke = useRevokeSession(base);
  const agentOf = (s: KratosSession) => s.devices?.[0]?.user_agent ?? "";
  const label = (s: KratosSession) => {
    const d = describeUserAgent(agentOf(s));
    if (!d) return t("sessions.unknownDevice");
    return d.browser && d.os ? t("sessions.browserOn", { browser: d.browser, os: d.os }) : d.browser || d.os;
  };
  const end = (id: string | undefined, done: string) =>
    revoke.mutate(id, {
      onSuccess: () => toast.success(done),
      onError: (e) => toast.error(authErrorText(t, e)),
    });
  const others = sessions.data?.others ?? [];
  return (
    <Section
      title={t("sessions.title")}
      lead={t("sessions.lead")}
      action={
        others.length > 1 ? (
          <Button size="sm" disabled={revoke.isPending} onClick={() => end(undefined, t("sessions.allRevoked"))}>
            {t("sessions.revokeAll")}
          </Button>
        ) : undefined
      }
    >
      {sessions.isPending ? (
        <Spinner />
      ) : sessions.isError ? (
        <Notice tone="danger" action={<Button size="sm" onClick={() => void sessions.refetch()}>{t("common.retry")}</Button>}>
          {authErrorText(t, sessions.error)}
        </Notice>
      ) : (
        <ul className="divide-y divide-line rounded-xl border border-line">
          {[sessions.data.current, ...others].map((s) => {
            const current = s === sessions.data.current;
            const Icon = /Android|iPhone|iPad/.test(agentOf(s)) ? Smartphone : Monitor;
            const since = s.authenticated_at ?? s.issued_at;
            return (
              <li key={s.id} className="flex items-center gap-3 px-4 py-3">
                <Icon className="size-4 shrink-0 text-ink-3" aria-hidden />
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-2 text-sm">
                    <span className="truncate">{label(s)}</span>
                    {current && <Badge tone="ok">{t("sessions.current")}</Badge>}
                  </div>
                  {since && <div className="text-xs text-ink-2">{t("sessions.signedIn", { date: formatDateTime(since, i18n.language) })}</div>}
                </div>
                {!current && (
                  <Button size="sm" variant="ghost" className="text-danger" disabled={revoke.isPending} aria-label={t("sessions.revokeNamed", { name: label(s) })} onClick={() => end(s.id, t("sessions.revoked"))}>
                    {t("sessions.revoke")}
                  </Button>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </Section>
  );
}
