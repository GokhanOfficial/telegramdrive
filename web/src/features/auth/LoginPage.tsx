import { useQuery, useQueryClient } from "@tanstack/react-query";
import { LogIn, ShieldCheck } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { Navigate, useNavigate, useSearchParams } from "react-router";
import { isApiError } from "@/api/client";
import { auth, setup } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import { meKey } from "@/app/session";
import { Button, Field, Input, Notice, PasswordInput } from "@/components/ui/controls";
import { applyLocale, isLocale } from "@/i18n";
import { AuthCard, AuthLayout } from "./AuthLayout";

function safeNext(raw: string | null): string {
  // Only same-app paths; never an absolute or protocol-relative URL.
  return raw && raw.startsWith("/") && !raw.startsWith("//") ? raw : "/files";
}

export function LoginPage() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const qc = useQueryClient();
  const [params] = useSearchParams();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [needCode, setNeedCode] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const codeRef = useRef<HTMLInputElement>(null);
  const status = useQuery({ queryKey: ["setup"], queryFn: setup.status });
  const providers = useQuery({ queryKey: ["auth-providers"], queryFn: auth.providers });

  const oidcErrorCode = params.get("oidc_error");
  const oidcErrorMessage = oidcErrorCode
    ? t(`auth.oidcErrors.${oidcErrorCode}`, { defaultValue: t("errors.unknown") })
    : null;
  const oidcEnabled = providers.data?.oidc.enabled === true;
  const passwordEnabled = providers.data?.password !== false;
  const nextPath = safeNext(params.get("next"));
  const oidcLoginHref = `${providers.data?.oidc.login_url ?? "/api/auth/oidc/login"}?next=${encodeURIComponent(nextPath)}`;

  useEffect(() => {
    document.title = `${t("auth.signIn")} · TelegramDrive`;
  }, [t]);
  useEffect(() => {
    if (needCode) codeRef.current?.focus();
  }, [needCode]);

  if (status.data?.step === "admin") return <Navigate to="/setup" replace />;

  const submit = async () => {
    setBusy(true);
    setError(null);
    try {
      const me = await auth.login({ username, password, totp_code: needCode ? code : undefined });
      qc.setQueryData(meKey, me);
      if (isLocale(me.user.locale)) applyLocale(me.user.locale);
      navigate(safeNext(params.get("next")), { replace: true });
    } catch (e) {
      if (isApiError(e, "totp_required")) {
        if (needCode) setError(t("errors.totp_required"));
        setNeedCode(true);
        setCode("");
      } else setError(errorMessage(e, t));
    } finally {
      setBusy(false);
    }
  };

  return (
    <AuthLayout>
      <AuthCard title={t("auth.signIn")} lead={t("auth.signInLead")}>
        {oidcErrorMessage && !error && (
          <div className="mb-4">
            <Notice tone="danger">{oidcErrorMessage}</Notice>
          </div>
        )}
        {oidcEnabled && (
          <div className="flex flex-col gap-4">
            <Button
              type="button"
              variant={passwordEnabled ? "secondary" : "primary"}
              className="w-full"
              icon={<LogIn className="size-4" />}
              onClick={() => {
                window.location.assign(oidcLoginHref);
              }}
            >
              {t("auth.oidcSignIn", { provider: providers.data?.oidc.display_name || "SSO" })}
            </Button>
            {passwordEnabled && (
              <div className="flex items-center gap-3 text-xs text-ink-3">
                <span className="h-px flex-1 bg-line" />
                <span>{t("auth.orPassword")}</span>
                <span className="h-px flex-1 bg-line" />
              </div>
            )}
          </div>
        )}
        {passwordEnabled && (
          <form
            className={oidcEnabled ? "mt-4 flex flex-col gap-4" : "flex flex-col gap-4"}
            onSubmit={(e) => {
              e.preventDefault();
              void submit();
            }}
          >
            <Field label={t("auth.username")}>
              {(id) => (
                <Input id={id} autoFocus={!oidcEnabled} autoComplete="username" autoCapitalize="off" spellCheck={false} value={username} onChange={(e) => setUsername(e.target.value)} required />
              )}
            </Field>
            <Field label={t("auth.password")}>
              {(id) => <PasswordInput id={id} autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} required />}
            </Field>
            {needCode && (
              <Field label={t("auth.totpCode")} hint={t("auth.totpHint")} className="anim-fade">
                {(id, desc) => (
                  <Input
                    ref={codeRef}
                    id={id}
                    aria-describedby={desc}
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    pattern="[0-9]{6}"
                    maxLength={6}
                    value={code}
                    onChange={(e) => setCode(e.target.value.replace(/\D/g, ""))}
                    className="font-mono tracking-[0.3em]"
                    required
                  />
                )}
              </Field>
            )}
            {error && <Notice tone="danger">{error}</Notice>}
            <Button type="submit" variant="primary" loading={busy} className="mt-1 w-full" icon={needCode ? <ShieldCheck className="size-4" /> : undefined}>
              {needCode ? t("auth.verify") : t("auth.signIn")}
            </Button>
          </form>
        )}
      </AuthCard>
      <p className="mt-5 text-center text-xs text-ink-2">{t("auth.noAccount")}</p>
    </AuthLayout>
  );
}
