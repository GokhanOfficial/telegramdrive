import type { MeResponse } from "@/api/types";

export type StepState = "done" | "todo" | "attention";

export interface StorageSteps {
  account: StepState;
  channel: StepState;
}

/** Progress of the two things a user needs before uploading. */
export function storageSteps(me: Pick<MeResponse, "storage_ready" | "own_accounts_count" | "own_channels_count">): StorageSteps {
  if (me.storage_ready) return { account: "done", channel: "done" };
  const hasAccount = (me.own_accounts_count ?? 0) > 0;
  const hasChannel = (me.own_channels_count ?? 0) > 0;
  return {
    account: hasAccount ? "done" : "todo",
    // Both exist but storage isn't ready: the channel's admin access is the gap.
    channel: hasAccount && hasChannel ? "attention" : "todo",
  };
}
