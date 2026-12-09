import { useTranslation } from "react-i18next";
import { Field, PasswordInput } from "@/components/ui/controls";

/** The server counts bytes, not characters (12–1024 bytes). */
export const byteLength = (s: string) => new TextEncoder().encode(s).length;
export const passwordOk = (p: string, confirm: string, min = 12) => byteLength(p) >= min && byteLength(p) <= 1024 && p === confirm;

export function NewPasswordFields({
  password,
  confirm,
  onPassword,
  onConfirm,
  label,
  confirmLabel,
  min = 12,
  autoComplete = "new-password",
}: {
  password: string;
  confirm: string;
  onPassword: (v: string) => void;
  onConfirm: (v: string) => void;
  label?: string;
  confirmLabel?: string;
  min?: number;
  autoComplete?: string;
}) {
  const { t } = useTranslation();
  const short = password.length > 0 && byteLength(password) < min;
  const mismatch = confirm.length > 0 && confirm !== password;
  return (
    <>
      <Field label={label ?? t("auth.password")} hint={t("auth.passwordHint", { min })} error={short ? t("auth.passwordShort", { min }) : undefined}>
        {(id, desc) => (
          <PasswordInput id={id} aria-describedby={desc} aria-invalid={short} autoComplete={autoComplete} value={password} onChange={(e) => onPassword(e.target.value)} required />
        )}
      </Field>
      <Field label={confirmLabel ?? t("auth.confirmPassword")} error={mismatch ? t("auth.passwordMismatch") : undefined}>
        {(id, desc) => (
          <PasswordInput id={id} aria-describedby={desc} aria-invalid={mismatch} autoComplete={autoComplete} value={confirm} onChange={(e) => onConfirm(e.target.value)} required />
        )}
      </Field>
    </>
  );
}
