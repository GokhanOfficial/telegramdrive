import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate, useSearchParams } from "react-router";
import { ApiError, isApiError } from "@/api/client";
import { setup } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import { refreshMe, setSessionState, useAuthConfig } from "@/app/session";
import { Button, Notice, Spinner } from "@/components/ui/controls";
import { CopyField } from "@/components/ui/CopyField";
import { applyLocale, isLocale } from "@/i18n";
import { AuthCard, AuthLayout } from "./AuthLayout";
import { KratosLogin } from "./KratosLogin";

function safeNext(raw: string | null): string {
  // Only same-app paths; never an absolute or protocol-relative URL.
  return raw && /^\/(?![/\\])/.test(raw) ? raw : "/files";
}

export function LoginPage() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const qc = useQueryClient();
  const [params] = useSearchParams();
  const status = useQuery({ queryKey: ["setup"], queryFn: setup.status });
  const config = useAuthConfig();

  useEffect(() => {
    document.title = `${t("auth.signIn")} · TelegramDrive`;
    setSessionState("ok");
  }, [t]);

  const onDone = async () => {
    const me = await refreshMe(qc).catch((e: unknown) => {
      // Kratos accepted the sign-in, yet its cookie never arrived here.
      throw isApiError(e, "unauthenticated") ? new ApiError(401, "session_not_received", "") : e;
    });
    if (isLocale(me.user.locale)) applyLocale(me.user.locale);
    void qc.invalidateQueries({ queryKey: ["setup"] });
    navigate(safeNext(params.get("next")), { replace: true });
  };

  if (!config.data) {
    return (
      <AuthLayout>
        <AuthCard title={t("auth.signIn")} lead={t("auth.signInLead")}>
          {config.isError ? (
            <Notice tone="danger" action={<Button size="sm" onClick={() => void config.refetch()}>{t("common.retry")}</Button>}>
              {errorMessage(config.error, t)}
            </Notice>
          ) : (
            <div className="flex justify-center py-8">
              <Spinner />
            </div>
          )}
        </AuthCard>
      </AuthLayout>
    );
  }
  const { kratos_public_url: base, invite_signup: bundled } = config.data;
  return (
    <AuthLayout>
      {status.data?.step === "admin" && (
        <Notice tone="accent" className="mb-4">
          {bundled ? (
            <>
              <p className="mb-2">{t("auth.firstAdmin")}</p>
              <CopyField value="docker compose exec kratos sh /etc/kratos/user.sh admin you@example.com owner" label={t("auth.firstAdminCommand")} />
            </>
          ) : (
            t("auth.firstAdminCentral")
          )}
        </Notice>
      )}
      <KratosLogin base={base} onDone={onDone}>
        {(step, form) => (
          <AuthCard title={step === "second" ? t("auth.secondTitle") : t("auth.signIn")} lead={step === "second" ? t("auth.secondLead") : t("auth.signInLead")}>
            {form}
          </AuthCard>
        )}
      </KratosLogin>
      <p className="mt-5 text-center text-xs text-ink-2">{t("auth.noAccount")}</p>
    </AuthLayout>
  );
}
