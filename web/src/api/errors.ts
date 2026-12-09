import type { TFunction } from "i18next";
import i18n from "@/i18n";
import { ApiError } from "./client";

/** A human, localized message for any thrown value. */
export function errorMessage(e: unknown, t: TFunction = i18n.t): string {
  if (e instanceof ApiError) {
    const key = `errors.${e.code}`;
    if (i18n.exists(key)) return t(key as "errors.internal");
    if (e.status === 0 || e.status >= 500) return t("errors.internal");
    return e.message || t("errors.unknown");
  }
  if (e instanceof DOMException && e.name === "AbortError") return t("errors.aborted");
  if (e instanceof TypeError) return t("errors.network");
  return t("errors.unknown");
}

/** Message for an upload error code stored on a transfer. */
export function errorCodeMessage(code: string, t: TFunction = i18n.t): string {
  const key = `errors.${code}`;
  return i18n.exists(key) ? t(key as "errors.internal") : t("errors.unknown");
}
