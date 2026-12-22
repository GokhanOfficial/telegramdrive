import { Fingerprint, ShieldCheck } from "lucide-react";
import { useState, type FormEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { findNode, nodeValue, type KratosFlow } from "@/api/kratos";
import { Button, Field, Input, Notice, PasswordInput, Spinner } from "@/components/ui/controls";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/overlays";
import { passkeysSupported } from "@/lib/webauthn";
import { authErrorText } from "./authErrors";
import { useKratosLogin, type LoginInput, type LoginStep } from "./useKratosLogin";

interface Props {
  base: string;
  /** Asks a signed-in person to confirm who they are. */
  refresh?: boolean;
  onDone: () => Promise<void> | void;
  /** Lets the surrounding card follow the step. */
  children?: (step: LoginStep, form: ReactNode) => ReactNode;
}

interface FormProps {
  flow: KratosFlow;
  pending: boolean;
  error: string | null;
  onSubmit: (input: LoginInput) => void;
  /** Forgets the last error. */
  onEdit: () => void;
}

/** The sign-in form: passkey or password, then the second factor when the account has one. */
export function KratosLogin({ base, refresh, onDone, children }: Props) {
  const { t } = useTranslation();
  const { step, flow, submit, startOver } = useKratosLogin({ base, refresh, onDone });
  const failure = submit.error ?? startOver.error;

  let body: ReactNode;
  if (flow.data) {
    const form: FormProps = {
      flow: flow.data,
      pending: submit.isPending,
      error: failure ? authErrorText(t, failure) : null,
      onSubmit: (input) => submit.mutate(input),
      onEdit: () => {
        if (submit.error) submit.reset();
      },
    };
    body =
      step === "second" ? (
        <SecondFactor {...form} onStartOver={() => startOver.mutate()} startingOver={startOver.isPending} />
      ) : (
        <FirstFactor {...form} refresh={refresh} />
      );
  } else if (flow.isError) {
    body = (
      <div role="alert">
        <Notice tone="danger" action={<Button size="sm" onClick={() => void flow.refetch()}>{t("common.retry")}</Button>}>
          {authErrorText(t, flow.error)}
        </Notice>
      </div>
    );
  } else {
    body = (
      <div className="flex justify-center py-8" role="status" aria-label={t("common.loading")}>
        <Spinner />
      </div>
    );
  }
  return <>{children ? children(step, body) : body}</>;
}

function ErrorText({ text }: { text: string | null }) {
  return text ? (
    <div role="alert">
      <Notice tone="danger">{text}</Notice>
    </div>
  ) : null;
}

function FirstFactor({ refresh, ...form }: FormProps & { refresh?: boolean }) {
  const { t } = useTranslation();
  const { flow, onEdit } = form;
  const offersPasskey = nodeValue(flow, "passkey_challenge") !== "" && passkeysSupported();
  const offersPassword = findNode(flow, "password") !== undefined;
  const [tab, setTab] = useState("passkey");

  if (!offersPasskey) return <PasswordForm {...form} refresh={refresh} />;
  if (!offersPassword) return <PasskeyForm {...form} />;
  return (
    <Tabs
      value={tab}
      onValueChange={(next) => {
        onEdit();
        setTab(next);
      }}
    >
      <TabsList className="mb-5">
        <TabsTrigger value="passkey">{t("auth.passkey")}</TabsTrigger>
        <TabsTrigger value="password">{t("auth.password")}</TabsTrigger>
      </TabsList>
      <TabsContent value="passkey" tabIndex={-1}>
        <PasskeyForm {...form} />
      </TabsContent>
      <TabsContent value="password" tabIndex={-1}>
        <PasswordForm {...form} refresh={refresh} />
      </TabsContent>
    </Tabs>
  );
}

function PasskeyForm({ pending, error, onSubmit }: FormProps) {
  const { t } = useTranslation();
  return (
    <div className="flex flex-col gap-4">
      <p className="text-sm text-ink-2">{t("auth.passkeyHint")}</p>
      <ErrorText text={error} />
      <Button variant="primary" className="w-full" loading={pending} icon={<Fingerprint className="size-4" />} onClick={() => onSubmit({ kind: "passkey" })}>
        {t("auth.passkeySignIn")}
      </Button>
    </div>
  );
}

function PasswordForm({ flow, pending, error, onSubmit, refresh }: FormProps & { refresh?: boolean }) {
  const { t } = useTranslation();
  // A refresh flow already knows who is signing in.
  const known = refresh ? nodeValue(flow, "identifier") : "";
  const [identifier, setIdentifier] = useState("");
  const [password, setPassword] = useState("");
  const submit = (e: FormEvent) => {
    e.preventDefault();
    // This form can sit in a dialog opened from another form.
    e.stopPropagation();
    onSubmit({ kind: "password", identifier: known || identifier.trim(), password });
  };
  return (
    <form className="flex flex-col gap-4" onSubmit={submit}>
      {known ? (
        <input type="hidden" name="username" autoComplete="username" value={known} readOnly />
      ) : (
        <Field label={t("auth.identifier")}>
          {(id) => (
            <Input id={id} name="identifier" autoFocus autoComplete="username" autoCapitalize="off" spellCheck={false} value={identifier} onChange={(e) => setIdentifier(e.target.value)} required />
          )}
        </Field>
      )}
      <Field label={t("auth.password")}>
        {(id) => (
          <PasswordInput id={id} name="password" autoFocus={known !== ""} autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} required />
        )}
      </Field>
      <ErrorText text={error} />
      <Button type="submit" variant="primary" loading={pending} className="mt-1 w-full">
        {refresh ? t("auth.confirm") : t("auth.signIn")}
      </Button>
    </form>
  );
}

function SecondFactor({ flow, pending, error, onSubmit, onEdit, onStartOver, startingOver }: FormProps & { onStartOver: () => void; startingOver: boolean }) {
  const { t } = useTranslation();
  const hasTotp = findNode(flow, "totp_code") !== undefined;
  const hasRecovery = findNode(flow, "lookup_secret") !== undefined;
  const [mode, setMode] = useState<"totp" | "recovery">(hasTotp ? "totp" : "recovery");
  const [code, setCode] = useState("");
  const totp = mode === "totp";
  const submit = (e: FormEvent) => {
    e.preventDefault();
    e.stopPropagation();
    onSubmit({ kind: mode, code: code.replace(/\s+/g, "") });
  };
  return (
    <div className="anim-fade flex flex-col gap-4">
      {hasTotp || hasRecovery ? (
        <form className="flex flex-col gap-4" onSubmit={submit}>
          <Field key={mode} label={totp ? t("auth.totpCode") : t("auth.recoveryCode")} hint={totp ? t("auth.totpHint") : t("auth.recoveryHint")}>
            {(id, desc) => (
              <Input
                id={id}
                aria-describedby={desc}
                autoFocus
                inputMode={totp ? "numeric" : "text"}
                autoComplete={totp ? "one-time-code" : "off"}
                autoCapitalize="off"
                spellCheck={false}
                value={code}
                onChange={(e) => setCode(e.target.value)}
                className={totp ? "font-mono tracking-[0.3em]" : "font-mono"}
                required
              />
            )}
          </Field>
          <ErrorText text={error} />
          <Button type="submit" variant="primary" loading={pending} className="mt-1 w-full" icon={<ShieldCheck className="size-4" />}>
            {t("auth.verify")}
          </Button>
        </form>
      ) : (
        <ErrorText text={t("auth.secondFactorUnsupported")} />
      )}
      <div className="flex flex-wrap justify-between gap-x-4 gap-y-2 text-xs">
        {hasTotp && hasRecovery && (
          <button
            type="button"
            className="text-accent hover:underline"
            onClick={() => {
              onEdit();
              setCode("");
              setMode(totp ? "recovery" : "totp");
            }}
          >
            {totp ? t("auth.useRecovery") : t("auth.useTotp")}
          </button>
        )}
        <button type="button" className="text-ink-2 hover:text-ink hover:underline" disabled={startingOver} onClick={onStartOver}>
          {t("auth.otherAccount")}
        </button>
      </div>
    </div>
  );
}
