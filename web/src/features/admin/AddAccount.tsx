import { useQuery } from "@tanstack/react-query";
import { Bot, KeyRound, QrCode, Smartphone } from "lucide-react";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { encode } from "uqr";
import { isApiError } from "@/api/client";
import type { AccountsApi } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { AdminAccount, ApiCredentials, PhoneStep, QRView } from "@/api/types";
import { Button, Field, Input, Notice, PasswordInput, Spinner, Textarea } from "@/components/ui/controls";
import { ApiCredentialsSection } from "@/features/telegram/ApiCredentialsFields";
import { checkApiCredentials, emptyApiCredentials } from "@/features/telegram/apiCredentials";
import { cn } from "@/lib/cn";
import { formatDuration } from "@/lib/format";

type Method = "bot" | "session" | "phone" | "qr";

interface FormProps {
  api: AccountsApi;
  onAdded: (a: AdminAccount) => void;
  /** The shared "custom API credentials" section, rendered inside each form. */
  credentialsFields: ReactNode;
  credentials: ApiCredentials;
  credentialsOk: boolean;
}

/** Renders a QR code as crisp SVG modules (always dark on light for scanners). */
export function QRImage({ value, size = 208 }: { value: string; size?: number }) {
  const path = useMemo(() => {
    const qr = encode(value, { ecc: "M", border: 2 });
    let d = "";
    qr.data.forEach((row, y) => row.forEach((on, x) => on && (d += `M${x} ${y}h1v1h-1z`)));
    return { d, n: qr.size };
  }, [value]);
  return (
    <svg viewBox={`0 0 ${path.n} ${path.n}`} width={size} height={size} role="img" aria-label="QR" className="rounded-lg bg-white p-1" shapeRendering="crispEdges">
      <path d={path.d} fill="#111418" />
    </svg>
  );
}

function BotForm({ api, onAdded, credentialsFields, credentials, credentialsOk }: FormProps) {
  const { t } = useTranslation();
  const [token, setToken] = useState("");
  const [label, setLabel] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  return (
    <form
      className="flex flex-col gap-4"
      onSubmit={async (e) => {
        e.preventDefault();
        setBusy(true);
        setError(null);
        try {
          onAdded(await api.add({ kind: "bot", token: token.trim(), label: label.trim() || undefined, ...credentials }));
          setToken("");
          setLabel("");
        } catch (err) {
          setError(errorMessage(err, t));
        } finally {
          setBusy(false);
        }
      }}
    >
      <p className="text-sm text-ink-2">{t("accounts.botHelp")}</p>
      <Field label={t("accounts.botToken")}>
        {(id) => <PasswordInput id={id} value={token} onChange={(e) => setToken(e.target.value)} autoComplete="off" spellCheck={false} placeholder="123456:ABC…" required />}
      </Field>
      <Field label={t("accounts.label")} hint={t("accounts.labelHint")}>
        {(id, d) => <Input id={id} aria-describedby={d} value={label} onChange={(e) => setLabel(e.target.value)} maxLength={128} />}
      </Field>
      {credentialsFields}
      {error && <Notice tone="danger">{error}</Notice>}
      <div>
        <Button type="submit" variant="primary" loading={busy} disabled={!token.trim() || !credentialsOk}>
          {t("accounts.addBot")}
        </Button>
      </div>
    </form>
  );
}

function SessionForm({ api, onAdded, credentialsFields, credentials, credentialsOk }: FormProps) {
  const { t } = useTranslation();
  const [session, setSession] = useState("");
  const [label, setLabel] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  return (
    <form
      className="flex flex-col gap-4"
      onSubmit={async (e) => {
        e.preventDefault();
        setBusy(true);
        setError(null);
        try {
          onAdded(await api.add({ kind: "user", session_string: session.trim(), label: label.trim() || undefined, ...credentials }));
          setSession("");
          setLabel("");
        } catch (err) {
          setError(errorMessage(err, t));
        } finally {
          setBusy(false);
        }
      }}
    >
      <p className="text-sm text-ink-2">{t("accounts.sessionHelp")}</p>
      <Field label={t("accounts.sessionString")}>
        {(id) => (
          <Textarea id={id} value={session} onChange={(e) => setSession(e.target.value)} spellCheck={false} autoComplete="off" className="font-mono text-xs [-webkit-text-security:disc]" required />
        )}
      </Field>
      <Field label={t("accounts.label")} hint={t("accounts.labelHint")}>
        {(id, d) => <Input id={id} aria-describedby={d} value={label} onChange={(e) => setLabel(e.target.value)} maxLength={128} />}
      </Field>
      {credentialsFields}
      {error && <Notice tone="danger">{error}</Notice>}
      <div>
        <Button type="submit" variant="primary" loading={busy} disabled={!session.trim() || !credentialsOk}>
          {t("accounts.importSession")}
        </Button>
      </div>
    </form>
  );
}

function PhoneForm({ api, onAdded, credentialsFields, credentials, credentialsOk }: FormProps) {
  const { t } = useTranslation();
  const [phone, setPhone] = useState("");
  const [label, setLabel] = useState("");
  const [code, setCode] = useState("");
  const [password, setPassword] = useState("");
  const [step, setStep] = useState<PhoneStep | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (err) {
      if (isApiError(err, "login_expired")) setStep(null);
      setError(errorMessage(err, t));
    } finally {
      setBusy(false);
    }
  };

  return (
    <form
      className="flex flex-col gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        void run(async () => {
          if (!step) {
            setStep(await api.phoneStart({ phone: phone.replace(/[\s-]/g, ""), label: label.trim() || undefined, ...credentials }));
            return;
          }
          const res = await api.phoneContinue(step.id, step.step === "code" ? { code } : { code, password });
          if ("step" in res) setStep({ ...step, step: res.step });
          else {
            onAdded(res);
            setStep(null);
            setPhone("");
            setCode("");
            setPassword("");
          }
        });
      }}
    >
      <p className="text-sm text-ink-2">{t("accounts.phoneHelp")}</p>
      {!step && (
        <>
          <Field label={t("accounts.phone")} hint={t("accounts.phoneHint")}>
            {(id, d) => <Input id={id} aria-describedby={d} type="tel" inputMode="tel" autoComplete="tel" placeholder="+90 5xx xxx xx xx" value={phone} onChange={(e) => setPhone(e.target.value)} required />}
          </Field>
          <Field label={t("accounts.label")} hint={t("accounts.labelHint")}>
            {(id, d) => <Input id={id} aria-describedby={d} value={label} onChange={(e) => setLabel(e.target.value)} maxLength={128} />}
          </Field>
          {credentialsFields}
        </>
      )}
      {step?.step === "code" && (
        <Field label={t("accounts.code")} hint={t("accounts.codeHint")}>
          {(id, d) => (
            <Input id={id} aria-describedby={d} autoFocus inputMode="numeric" autoComplete="one-time-code" value={code} onChange={(e) => setCode(e.target.value.trim())} className="font-mono tracking-[0.2em]" required />
          )}
        </Field>
      )}
      {step?.step === "password" && (
        <Field label={t("accounts.twoFactor")} hint={t("accounts.twoFactorHint")}>
          {(id, d) => <PasswordInput id={id} aria-describedby={d} autoFocus autoComplete="off" value={password} onChange={(e) => setPassword(e.target.value)} required />}
        </Field>
      )}
      {error && <Notice tone="danger">{error}</Notice>}
      <div className="flex gap-2">
        <Button type="submit" variant="primary" loading={busy} disabled={!step && !credentialsOk}>
          {!step ? t("accounts.sendCode") : step.step === "code" ? t("accounts.verifyCode") : t("accounts.signIn")}
        </Button>
        {step && (
          <Button variant="ghost" onClick={() => setStep(null)}>
            {t("common.startOver")}
          </Button>
        )}
      </div>
    </form>
  );
}

function QRFlow({ api, onAdded, credentialsFields, credentials, credentialsOk }: FormProps) {
  const { t } = useTranslation();
  const [label, setLabel] = useState("");
  const [attempt, setAttempt] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [password, setPassword] = useState("");
  const [now, setNow] = useState(() => Date.now());
  const registering = useRef(false);

  const poll = useQuery({
    queryKey: ["qr", attempt],
    queryFn: ({ signal }) => api.qrStatus(attempt!, signal),
    enabled: !!attempt,
    refetchInterval: 1000,
    retry: false,
    gcTime: 0,
  });
  const view: QRView | undefined = poll.data;

  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(id);
  }, []);

  // Terminal failures arrive as API errors on the poll.
  useEffect(() => {
    if (poll.error) {
      setError(errorMessage(poll.error, t));
      setAttempt(null);
    }
  }, [poll.error, t]);

  // Step "ready": register the account.
  useEffect(() => {
    if (view?.step !== "ready" || !attempt || registering.current) return;
    registering.current = true;
    api
      .qrSubmit(attempt, {})
      .then((res) => {
        if (!("step" in res)) onAdded(res);
        setAttempt(null);
      })
      .catch((e) => {
        setError(errorMessage(e, t));
        setAttempt(null);
      })
      .finally(() => {
        registering.current = false;
      });
  }, [view?.step, attempt, api, onAdded, t]);

  // Leaving the flow cancels the attempt and closes its Telegram connection.
  const attemptRef = useRef(attempt);
  attemptRef.current = attempt;
  useEffect(
    () => () => {
      if (attemptRef.current) void api.qrCancel(attemptRef.current).catch(() => undefined);
    },
    [api],
  );

  if (!attempt) {
    return (
      <form
        className="flex flex-col gap-4"
        onSubmit={async (e) => {
          e.preventDefault();
          setBusy(true);
          setError(null);
          try {
            const v = await api.qrStart({ label: label.trim() || undefined, ...credentials });
            setAttempt(v.id);
          } catch (err) {
            setError(errorMessage(err, t));
          } finally {
            setBusy(false);
          }
        }}
      >
        <p className="text-sm text-ink-2">{t("accounts.qrHelp")}</p>
        <Field label={t("accounts.label")} hint={t("accounts.labelHint")}>
          {(id, d) => <Input id={id} aria-describedby={d} value={label} onChange={(e) => setLabel(e.target.value)} maxLength={128} />}
        </Field>
        {credentialsFields}
        {error && <Notice tone="danger">{error}</Notice>}
        <div>
          <Button type="submit" variant="primary" loading={busy} disabled={!credentialsOk}>
            {t("accounts.showQr")}
          </Button>
        </div>
      </form>
    );
  }

  const tokenLeft = view?.token_expires_at ? Math.max(0, (new Date(view.token_expires_at).getTime() - now) / 1000) : null;
  const attemptLeft = view ? Math.max(0, (new Date(view.expires_at).getTime() - now) / 1000) : null;
  const showQrBox = !view || view.step === "starting" || view.step === "scan";
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col items-center gap-4 rounded-xl border border-line bg-shelf p-5 sm:flex-row sm:items-start">
        {showQrBox && (
          <div className="flex size-[216px] shrink-0 items-center justify-center rounded-xl bg-white">
            {view?.step === "scan" && view.url ? <QRImage value={view.url} /> : <Spinner className="size-6" />}
          </div>
        )}
        <div className="min-w-0 flex-1 text-sm">
          {(!view || view.step === "starting") && <p className="text-ink-2">{t("accounts.qrStarting")}</p>}
          {view?.step === "scan" && (
            <>
              <ol className="list-decimal space-y-1.5 pl-4 text-ink">
                <li>{t("accounts.qrStep1")}</li>
                <li>{t("accounts.qrStep2")}</li>
                <li>{t("accounts.qrStep3")}</li>
              </ol>
              {tokenLeft !== null && <p className="mt-3 text-xs text-ink-2 tabular">{t("accounts.qrRefresh", { time: formatDuration(tokenLeft) })}</p>}
            </>
          )}
          {view?.step === "verifying" && <p className="flex items-center gap-2 text-ink-2"><Spinner /> {t("accounts.qrVerifying")}</p>}
          {view?.step === "ready" && <p className="flex items-center gap-2 text-ink-2"><Spinner /> {t("accounts.qrRegistering")}</p>}
          {view?.step === "password" && (
            <form
              className="flex flex-col gap-3"
              onSubmit={async (e) => {
                e.preventDefault();
                setBusy(true);
                try {
                  await api.qrSubmit(attempt, { password });
                  setPassword("");
                  void poll.refetch();
                } catch (err) {
                  setError(errorMessage(err, t));
                } finally {
                  setBusy(false);
                }
              }}
            >
              <p className="text-ink">{t("accounts.qrPassword")}</p>
              {view.invalid_password && <Notice tone="danger">{t("accounts.qrPasswordWrong")}</Notice>}
              <PasswordInput autoFocus value={password} onChange={(e) => setPassword(e.target.value)} aria-label={t("accounts.twoFactor")} autoComplete="off" />
              <div>
                <Button type="submit" variant="primary" loading={busy} disabled={!password}>
                  {t("accounts.signIn")}
                </Button>
              </div>
            </form>
          )}
          {attemptLeft !== null && <p className="mt-3 text-2xs text-ink-3 tabular">{t("accounts.qrExpires", { time: formatDuration(attemptLeft) })}</p>}
        </div>
      </div>
      {error && <Notice tone="danger">{error}</Notice>}
      <div>
        <Button
          variant="ghost"
          onClick={() => {
            void api.qrCancel(attempt).catch(() => undefined);
            setAttempt(null);
          }}
        >
          {t("common.cancel")}
        </Button>
      </div>
    </div>
  );
}

export function AddAccountPanel({
  api,
  serverApiConfigured,
  onAdded,
}: {
  api: AccountsApi;
  /** `false` makes the custom API credentials mandatory; unknown leaves them optional. */
  serverApiConfigured?: boolean;
  onAdded: (a: AdminAccount) => void;
}) {
  const { t } = useTranslation();
  const [method, setMethod] = useState<Method>("bot");
  // Held here so switching sign-in methods keeps what was typed.
  const [draft, setDraft] = useState(emptyApiCredentials);
  const required = serverApiConfigured === false;
  const check = checkApiCredentials(draft, required);
  const form: FormProps = {
    api,
    onAdded,
    credentials: check.value,
    credentialsOk: check.ok,
    credentialsFields: <ApiCredentialsSection draft={draft} onChange={setDraft} check={check} required={required} />,
  };
  const methods: { v: Method; label: string; icon: ReactNode }[] = [
    { v: "bot", label: t("accounts.methodBot"), icon: <Bot className="size-4" /> },
    { v: "qr", label: t("accounts.methodQr"), icon: <QrCode className="size-4" /> },
    { v: "phone", label: t("accounts.methodPhone"), icon: <Smartphone className="size-4" /> },
    { v: "session", label: t("accounts.methodSession"), icon: <KeyRound className="size-4" /> },
  ];
  return (
    <div>
      <div role="tablist" className="mb-5 grid grid-cols-2 gap-1 rounded-xl bg-hover p-1 sm:grid-cols-4">
        {methods.map((m) => (
          <button
            key={m.v}
            role="tab"
            type="button"
            aria-selected={method === m.v}
            onClick={() => setMethod(m.v)}
            className={cn(
              "inline-flex h-8 items-center justify-center gap-2 rounded-lg px-2 text-xs font-medium transition-colors",
              method === m.v ? "bg-raised text-ink shadow-[0_1px_2px_rgb(0_0_0/0.08)]" : "text-ink-2 hover:text-ink",
            )}
          >
            {m.icon}
            {m.label}
          </button>
        ))}
      </div>
      {method === "bot" && <BotForm {...form} />}
      {method === "session" && <SessionForm {...form} />}
      {method === "phone" && <PhoneForm {...form} />}
      {method === "qr" && <QRFlow {...form} />}
      {method !== "bot" && <p className="mt-4 text-xs text-ink-3">{t("accounts.premiumNote")}</p>}
    </div>
  );
}
