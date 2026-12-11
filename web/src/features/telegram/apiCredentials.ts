import type { ApiCredentials } from "@/api/types";

export interface ApiCredentialsDraft {
  appId: string;
  appHash: string;
}

export const emptyApiCredentials: ApiCredentialsDraft = { appId: "", appHash: "" };

export interface ApiCredentialsCheck {
  /** False while the pair can't be submitted. */
  ok: boolean;
  /** What to send; empty when the user left both fields blank. */
  value: ApiCredentials;
  idError?: "apiCredentials.idRequired" | "apiCredentials.idInvalid";
  hashError?: "apiCredentials.hashRequired" | "apiCredentials.hashInvalid";
}

/**
 * Validates a Telegram API ID / hash pair as issued by my.telegram.org. Both
 * must be given together; `required` also rejects an entirely blank pair.
 * Errors are only reported once the user has typed something, so an untouched
 * form stays quiet.
 */
export function checkApiCredentials(draft: ApiCredentialsDraft, required: boolean): ApiCredentialsCheck {
  const id = draft.appId.trim();
  const hash = draft.appHash.trim();
  if (!id && !hash) return { ok: !required, value: {} };
  const n = Number(id);
  const idError = !id
    ? ("apiCredentials.idRequired" as const)
    : !/^\d+$/.test(id) || n < 1 || n > 2_147_483_647
      ? ("apiCredentials.idInvalid" as const)
      : undefined;
  const hashError = !hash
    ? ("apiCredentials.hashRequired" as const)
    : !/^[0-9a-f]{32}$/i.test(hash)
      ? ("apiCredentials.hashInvalid" as const)
      : undefined;
  if (idError || hashError) return { ok: false, value: {}, idError, hashError };
  return { ok: true, value: { app_id: n, app_hash: hash } };
}
