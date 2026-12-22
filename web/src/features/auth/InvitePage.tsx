import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Link, useNavigate, useParams } from "react-router";
import { invites } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import { startFlow, submitFlow } from "@/api/kratos";
import { refreshMe, useAuthConfig, useMe } from "@/app/session";
import { Button, Field, Input, Notice, Spinner } from "@/components/ui/controls";
import { formatDateTime } from "@/lib/format";
import { AuthCard, AuthLayout } from "./AuthLayout";
import { NewPasswordFields, passwordOk } from "./passwords";

const MIN_PASSWORD = 8;

export function InvitePage() {
  const { t, i18n } = useTranslation();
  const { token = "" } = useParams();
  const invite = useQuery({ queryKey: ["invite", token], queryFn: () => invites.get(token), retry: false });
  const config = useAuthConfig();
  const me = useMe();

  useEffect(() => {
    document.title = `${t("invite.title")} · TelegramDrive`;
  }, [t]);

  const signIn = `/login?next=${encodeURIComponent(`/invite/${token}`)}`;
  let lead: string | undefined;
  let body: ReactNode;
  if (invite.isPending || config.isPending || me.isPending) {
    body = (
      <div className="flex justify-center py-8">
        <Spinner />
      </div>
    );
  } else if (invite.isError || config.isError) {
    body = (
      <>
        <Notice tone="warn">{config.isError ? errorMessage(config.error, t) : t("invite.invalid")}</Notice>
        <Link to="/login" className="mt-4 inline-block text-sm text-accent hover:underline">
          {t("auth.signIn")}
        </Link>
      </>
    );
  } else {
    const expires = <p className="-mt-2 text-xs text-ink-2">{t("invite.details", { expires: formatDateTime(invite.data.expires_at, i18n.language) })}</p>;
    if (me.data) {
      lead = t("invite.acceptAs", { name: me.data.user.username });
      body = <AcceptAsMe token={token} expires={expires} />;
    } else if (config.data.invite_signup) {
      lead = t("invite.lead");
      body = <CreateAccount token={token} base={config.data.kratos_public_url} expires={expires} signIn={signIn} />;
    } else {
      lead = t("invite.signInLead");
      body = (
        <div className="flex flex-col gap-4">
          {expires}
          <Link to={signIn}>
            <Button variant="primary" className="w-full">
              {t("auth.signIn")}
            </Button>
          </Link>
        </div>
      );
    }
  }
  return (
    <AuthLayout>
      <AuthCard title={t("invite.title")} lead={lead}>
        {body}
      </AuthCard>
    </AuthLayout>
  );
}

function AcceptAsMe({ token, expires }: { token: string; expires: ReactNode }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  return (
    <div className="flex flex-col gap-4">
      {expires}
      {error && <Notice tone="danger">{error}</Notice>}
      <Button
        variant="primary"
        className="w-full"
        loading={busy}
        onClick={async () => {
          setBusy(true);
          setError(null);
          try {
            await invites.accept(token);
            navigate("/files", { replace: true });
          } catch (e) {
            setError(errorMessage(e, t));
            setBusy(false);
          }
        }}
      >
        {t("invite.acceptAction")}
      </Button>
    </div>
  );
}

function CreateAccount({ token, base, expires, signIn }: { token: string; base: string; expires: ReactNode; signIn: string }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const qc = useQueryClient();
  const [email, setEmail] = useState("");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const submit = async () => {
    setBusy(true);
    setError(null);
    try {
      await invites.accept(token, { email: email.trim(), username, password });
    } catch (e) {
      setError(errorMessage(e, t));
      setBusy(false);
      return;
    }
    // The account exists from here on; at worst the person signs in by hand.
    try {
      const result = await submitFlow(base, await startFlow(base, "login"), { method: "password", identifier: username, password });
      if (result.kind !== "done") throw new Error("sign-in refused");
      await refreshMe(qc);
      navigate("/files", { replace: true });
    } catch {
      navigate("/login", { replace: true });
    }
  };

  return (
    <form
      className="flex flex-col gap-4"
      onSubmit={(e) => {
        e.preventDefault();
        if (passwordOk(password, confirm, MIN_PASSWORD)) void submit();
      }}
    >
      {expires}
      <Field label={t("auth.email")}>
        {(id) => <Input id={id} type="email" autoFocus autoComplete="email" value={email} onChange={(e) => setEmail(e.target.value)} required />}
      </Field>
      <Field label={t("auth.username")} hint={t("auth.usernameHint")}>
        {(id, desc) => (
          <Input id={id} aria-describedby={desc} autoComplete="username" autoCapitalize="off" spellCheck={false} pattern="[A-Za-z0-9_.\-]{1,32}" value={username} onChange={(e) => setUsername(e.target.value)} required />
        )}
      </Field>
      <NewPasswordFields password={password} confirm={confirm} onPassword={setPassword} onConfirm={setConfirm} min={MIN_PASSWORD} />
      {error && <Notice tone="danger">{error}</Notice>}
      <Button type="submit" variant="primary" loading={busy} className="w-full" disabled={!passwordOk(password, confirm, MIN_PASSWORD) || !username || !email}>
        {t("invite.accept")}
      </Button>
      <p className="text-center text-xs text-ink-2">
        {t("invite.haveAccount")}{" "}
        <Link to={signIn} className="text-accent hover:underline">
          {t("auth.signIn")}
        </Link>
      </p>
    </form>
  );
}
