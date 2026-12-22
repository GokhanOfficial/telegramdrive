import type { TFunction } from "i18next";
import { FlowError, type KratosMessage } from "@/api/kratos";
import { errorMessage } from "@/api/errors";
import i18n from "@/i18n";
import { PasskeyError } from "@/lib/webauthn";

/** Local copy for a Kratos message id; unknown ids get a generic text, never Kratos's English one. */
function kratosText(t: TFunction, m: KratosMessage): string {
  const key = `kratos.m${m.id}`;
  if (!i18n.exists(key)) return t("kratos.unknown");
  const min = m.context?.min_length;
  return t(key as "kratos.m4000032", { min: typeof min === "number" ? min : 8 });
}

/** Text for anything a sign-in or security form can fail with. */
export function authErrorText(t: TFunction, err: unknown): string {
  if (err instanceof FlowError) return err.messages[0] ? kratosText(t, err.messages[0]) : t("kratos.unknown");
  if (err instanceof PasskeyError) return t(`errors.${err.code}`);
  return errorMessage(err, t);
}
