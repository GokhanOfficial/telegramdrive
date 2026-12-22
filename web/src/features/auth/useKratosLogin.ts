import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { isApiError } from "@/api/client";
import { endKratosSession, FlowError, flowErrors, isExpired, nodeValue, startFlow, submitFlow, type KratosFlow, type SubmitResult } from "@/api/kratos";
import { getPasskey } from "@/lib/webauthn";

export type LoginInput =
  | { kind: "passkey" }
  | { kind: "password"; identifier: string; password: string }
  | { kind: "totp"; code: string }
  | { kind: "recovery"; code: string };

export type LoginStep = "first" | "second";

interface Options {
  base: string;
  /** Confirm the identity of the signed-in user again, before a sensitive change. */
  refresh?: boolean;
  /** Runs once Kratos accepted the sign-in. May throw `second_factor_required`. */
  onDone: () => Promise<void> | void;
}

function payloadOf(input: Exclude<LoginInput, { kind: "passkey" }>): Record<string, unknown> {
  switch (input.kind) {
    case "password":
      return { method: "password", identifier: input.identifier, password: input.password };
    case "totp":
      return { method: "totp", totp_code: input.code };
    case "recovery":
      return { method: "lookup_secret", lookup_secret: input.code };
  }
}

/**
 * One Kratos login: starts the flow, submits to it, renews it when it expired
 * and moves on to the second factor when the account has one.
 */
export function useKratosLogin({ base, refresh = false, onDone }: Options) {
  const qc = useQueryClient();
  const [step, setStep] = useState<LoginStep>("first");
  const query = step === "second" ? "?aal=aal2" : refresh ? "?refresh=true" : "";
  const flowKey = ["kratos", "login", query] as const;

  const finish = async () => {
    try {
      await onDone();
    } catch (err) {
      if (!isApiError(err, "second_factor_required")) throw err;
      setStep("second");
    }
  };

  const start = async (): Promise<KratosFlow | null> => {
    try {
      return await startFlow(base, "login", query);
    } catch (err) {
      // Signed in meanwhile, for example in another tab: carry on without a form.
      if (isApiError(err, "session_already_available")) {
        await finish();
        return null;
      }
      // The first factor is gone, so there is nothing to add a second one to.
      if (step === "second" && isApiError(err, "session_aal1_required")) {
        setStep("first");
        return null;
      }
      throw err;
    }
  };

  const flow = useQuery({
    queryKey: flowKey,
    queryFn: start,
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
    refetchOnReconnect: false,
  });

  const renew = async () => {
    const next = await startFlow(base, "login", query);
    qc.setQueryData(flowKey, next);
    return next;
  };

  const send = async (current: KratosFlow, input: LoginInput): Promise<SubmitResult> =>
    submitFlow(
      base,
      current,
      input.kind === "passkey"
        ? { method: "passkey", passkey_login: await getPasskey(nodeValue(current, "passkey_challenge")) }
        : payloadOf(input),
    );

  const submit = useMutation({
    mutationFn: async (input: LoginInput) => {
      const cached = qc.getQueryData<KratosFlow | null>(flowKey);
      let result: SubmitResult;
      try {
        const current = cached && !isExpired(cached) ? cached : await renew();
        result = await send(current, input).catch(async (err: unknown) => {
          if (!isApiError(err, "flow_expired")) throw err;
          const fresh = await renew();
          // A passkey signed the old challenge, so the person has to confirm once more.
          if (input.kind === "passkey") throw err;
          return send(fresh, input);
        });
      } catch (err) {
        if (isApiError(err, "session_already_available")) return finish();
        throw err;
      }
      if (result.kind === "second_factor") return setStep("second");
      if (result.kind === "invalid") {
        const messages = flowErrors(result.flow);
        // A passkey challenge works once.
        if (input.kind === "passkey") await renew();
        else qc.setQueryData(flowKey, result.flow);
        throw new FlowError(messages);
      }
      await finish();
    },
  });

  /** Back to the first step with another account. */
  const startOver = useMutation({
    mutationFn: () => endKratosSession(base),
    onSuccess: () => {
      submit.reset();
      setStep("first");
    },
  });

  return { step, flow, submit, startOver };
}
