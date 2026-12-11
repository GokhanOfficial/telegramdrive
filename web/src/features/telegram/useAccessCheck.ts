import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { errorMessage } from "@/api/errors";
import type { ChannelCheckSummary, Id } from "@/api/types";
import { toast } from "@/components/ui/toast";
import { invalidateTelegram } from "./invalidate";

export interface CheckTarget {
  account_id?: Id;
  channel_id?: Id;
}

/** "all", `account:<id>` or `channel:<id>`, to spin only the button that was pressed. */
export const checkKey = (t?: CheckTarget) => (t?.account_id ? `account:${t.account_id}` : t?.channel_id ? `channel:${t.channel_id}` : "all");

/** Runs a channel access check, reports the outcome and refreshes the lists. */
export function useAccessCheck(check: (body?: CheckTarget) => Promise<ChannelCheckSummary>) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [checking, setChecking] = useState<string | null>(null);
  const run = async (target?: CheckTarget) => {
    setChecking(checkKey(target));
    try {
      const res = await check(target);
      if (res.checked === 0) toast.info(t("accounts.checkNothing"));
      else if (res.missing > 0) toast.info(t("accounts.checkDoneMissing", { count: res.missing }));
      else if (res.errors > 0) toast.error(t("accounts.checkDoneErrors", { count: res.errors }));
      else toast.success(t("accounts.checkDoneAllOk"));
    } catch (e) {
      toast.error(errorMessage(e, t));
    } finally {
      invalidateTelegram(qc);
      setChecking(null);
    }
  };
  return { checking, run };
}
