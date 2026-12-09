import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Link, useNavigate, useParams } from "react-router";
import { invites } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import { meKey } from "@/app/session";
import { Button, Field, Input, Notice, Spinner } from "@/components/ui/controls";
import { formatDateTime } from "@/lib/format";
import { AuthCard, AuthLayout } from "./AuthLayout";
import { NewPasswordFields, passwordOk } from "./passwords";

export function InvitePage() {
  const { t, i18n } = useTranslation();
  const { token = "" } = useParams();
  const navigate = useNavigate();
  const qc = useQueryClient();
  const invite = useQuery({ queryKey: ["invite", token], queryFn: () => invites.get(token), retry: false });
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    document.title = `${t("invite.title")} · TelegramDrive`;
  }, [t]);

  let body;
  if (invite.isPending) body = <div className="flex justify-center py-8"><Spinner /></div>;
  else if (invite.isError) {
    body = (
      <>
        <Notice tone="warn">{t("invite.invalid")}</Notice>
        <Link to="/login" className="mt-4 inline-block text-sm text-accent hover:underline">
          {t("auth.signIn")}
        </Link>
      </>
    );
  } else {
    body = (
      <form
        className="flex flex-col gap-4"
        onSubmit={async (e) => {
          e.preventDefault();
          if (!passwordOk(password, confirm)) return;
          setBusy(true);
          setError(null);
          try {
            const me = await invites.accept(token, { username, password });
            qc.setQueryData(meKey, me);
            navigate("/files", { replace: true });
          } catch (err) {
            setError(errorMessage(err, t));
          } finally {
            setBusy(false);
          }
        }}
      >
        <p className="-mt-2 text-xs text-ink-2">
          {t("invite.details", { role: t(`roles.${invite.data.role}`), expires: formatDateTime(invite.data.expires_at, i18n.language) })}
        </p>
        <Field label={t("auth.username")} hint={t("auth.usernameHint")}>
          {(id, desc) => (
            <Input id={id} aria-describedby={desc} autoFocus autoComplete="username" autoCapitalize="off" spellCheck={false} pattern="[A-Za-z0-9_.\-]{1,32}" value={username} onChange={(e) => setUsername(e.target.value)} required />
          )}
        </Field>
        <NewPasswordFields password={password} confirm={confirm} onPassword={setPassword} onConfirm={setConfirm} />
        {error && <Notice tone="danger">{error}</Notice>}
        <Button type="submit" variant="primary" loading={busy} className="w-full" disabled={!passwordOk(password, confirm) || !username}>
          {t("invite.accept")}
        </Button>
      </form>
    );
  }
  return (
    <AuthLayout>
      <AuthCard title={t("invite.title")} lead={t("invite.lead")}>
        {body}
      </AuthCard>
    </AuthLayout>
  );
}

