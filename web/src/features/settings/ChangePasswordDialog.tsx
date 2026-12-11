import { useQueryClient } from "@tanstack/react-query";
import { useRef, useState, type RefObject } from "react";
import { useTranslation } from "react-i18next";
import { isApiError } from "@/api/client";
import { auth } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import { meKey, useUser } from "@/app/session";
import { Button, Field, Input, Notice, PasswordInput } from "@/components/ui/controls";
import { Dialog } from "@/components/ui/overlays";
import { NewPasswordFields, passwordOk } from "@/features/auth/passwords";

/** Which input a server error belongs to; everything else is shown for the form. */
type Failure = { field: "current" | "code" | "form"; message: string };

/** Self-service password change. Mount only while open so secrets are dropped on close. */
export function ChangePasswordDialog({ onClose, onChanged }: { onClose: () => void; onChanged: () => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const user = useUser();
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<Failure | null>(null);
  const currentRef = useRef<HTMLInputElement>(null);
  const codeRef = useRef<HTMLInputElement>(null);
  const ready = !!current && passwordOk(next, confirm) && (!user.totp_enabled || code.length === 6);

  const fail = (field: Failure["field"], message: string, focus?: RefObject<HTMLInputElement | null>) => {
    setFailure({ field, message });
    focus?.current?.select();
    focus?.current?.focus();
  };

  const submit = async () => {
    if (!ready || busy) return;
    setBusy(true);
    setFailure(null);
    try {
      await auth.changePassword({ current_password: current, new_password: next, totp_code: user.totp_enabled ? code : undefined });
      void qc.invalidateQueries({ queryKey: meKey });
      void qc.invalidateQueries({ queryKey: ["credentials"] });
      onChanged();
    } catch (e) {
      if (isApiError(e, "invalid_credentials")) fail("current", t("password.wrongCurrent"), currentRef);
      else if (isApiError(e, "invalid_totp")) fail("code", errorMessage(e, t), codeRef);
      else {
        // Our copy of the account is out of date: refetch so the form matches it.
        if (isApiError(e, "totp_required") || isApiError(e, "password_not_set")) void qc.invalidateQueries({ queryKey: meKey });
        fail("form", errorMessage(e, t));
      }
    } finally {
      setBusy(false);
    }
  };

  const fieldError = (field: Failure["field"]) => (failure?.field === field ? failure.message : undefined);

  return (
    <Dialog
      open
      onOpenChange={(o) => !o && !busy && onClose()}
      title={t("password.title")}
      description={t("password.dialogLead")}
      onSubmit={() => void submit()}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={busy}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={!ready}>
            {t("password.change")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        {/* Lets password managers file the new password under the right account. */}
        <input type="text" autoComplete="username" value={user.username} readOnly hidden />
        <Field label={t("password.current")} error={fieldError("current")}>
          {(id, desc) => (
            <PasswordInput
              ref={currentRef}
              id={id}
              aria-describedby={desc}
              aria-invalid={failure?.field === "current"}
              autoComplete="current-password"
              autoFocus
              value={current}
              onChange={(e) => {
                setCurrent(e.target.value);
                setFailure(null);
              }}
              required
            />
          )}
        </Field>
        <NewPasswordFields password={next} confirm={confirm} onPassword={setNext} onConfirm={setConfirm} label={t("password.new")} confirmLabel={t("password.confirm")} />
        {user.totp_enabled && (
          <Field label={t("auth.totpCode")} hint={t("auth.totpHint")} error={fieldError("code")}>
            {(id, desc) => (
              <Input
                ref={codeRef}
                id={id}
                aria-describedby={desc}
                aria-invalid={failure?.field === "code"}
                inputMode="numeric"
                autoComplete="one-time-code"
                maxLength={6}
                className="font-mono tracking-[0.3em]"
                value={code}
                onChange={(e) => {
                  setCode(e.target.value.replace(/\D/g, ""));
                  setFailure(null);
                }}
                required
              />
            )}
          </Field>
        )}
        <Notice tone="warn">{t("password.revokes")}</Notice>
        {/* Always mounted so field errors and form errors are both announced. */}
        <div role="alert" className={failure?.field === "form" ? undefined : "sr-only"}>
          {failure && (failure.field === "form" ? <Notice tone="danger">{failure.message}</Notice> : failure.message)}
        </div>
      </div>
    </Dialog>
  );
}
