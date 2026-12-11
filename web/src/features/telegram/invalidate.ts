import type { QueryClient } from "@tanstack/react-query";
import { meKey } from "@/app/session";

/**
 * Refreshes everything derived from Telegram accounts and channels. "me" is
 * included so `storage_ready` follows each change immediately.
 */
export function invalidateTelegram(qc: QueryClient): void {
  for (const queryKey of [meKey, ["telegram"], ["admin", "accounts"], ["admin", "channels"], ["accounts-status"], ["setup"]]) {
    void qc.invalidateQueries({ queryKey });
  }
}

export const myAccountsKey = (userId: string) => ["telegram", userId, "accounts"] as const;
export const myChannelsKey = (userId: string) => ["telegram", userId, "channels"] as const;
