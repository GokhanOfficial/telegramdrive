import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Button, Notice } from "@/components/ui/controls";
import { Dialog } from "@/components/ui/overlays";
import { KratosLogin } from "@/features/auth/KratosLogin";
import { refreshMe, useAuthConfig, useSessionState } from "./session";

const RECHECK_MS = 10_000;

/**
 * Says that the session ended or the server is unreachable without touching
 * the page underneath. Signing in happens in a dialog on top of it, or in
 * another tab.
 */
export function SessionBanner() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const state = useSessionState();
  const config = useAuthConfig();
  const [signingIn, setSigningIn] = useState(false);
  const recheck = useCallback(() => void refreshMe(qc).catch(() => undefined), [qc]);

  useEffect(() => {
    if (state === "ok") return;
    const whenVisible = () => {
      if (document.visibilityState === "visible") recheck();
    };
    document.addEventListener("visibilitychange", whenVisible);
    const timer = state === "unreachable" ? setInterval(whenVisible, RECHECK_MS) : undefined;
    return () => {
      document.removeEventListener("visibilitychange", whenVisible);
      clearInterval(timer);
    };
  }, [state, recheck]);

  if (state === "ok") return null;
  return (
    <div role="alert">
      <Notice
        tone="warn"
        className="mx-3 mt-3 md:mx-4"
        action={
          state === "ended" && config.data ? (
            <Button size="sm" variant="primary" onClick={() => setSigningIn(true)}>
              {t("auth.signIn")}
            </Button>
          ) : (
            <Button size="sm" onClick={recheck}>
              {t("common.retry")}
            </Button>
          )
        }
      >
        {state === "ended" ? t("session.ended") : t("session.unreachable")}
      </Notice>
      {config.data && (
        <Dialog open={signingIn} onOpenChange={setSigningIn} width="sm" title={t("auth.signIn")} description={t("session.signInLead")}>
          <KratosLogin base={config.data.kratos_public_url} onDone={() => refreshMe(qc).then(() => setSigningIn(false))} />
        </Dialog>
      )}
    </div>
  );
}
