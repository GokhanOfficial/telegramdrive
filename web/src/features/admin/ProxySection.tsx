import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Lock } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { admin } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { TelegramProxyConfig, TelegramProxyType, TelegramProxyUpdate } from "@/api/types";
import { Badge, Button, Field, Input, Notice, PasswordInput, Select } from "@/components/ui/controls";
import { toast } from "@/components/ui/toast";
import { QueryState } from "./common";

const QUERY_KEY = ["admin", "telegram-proxy"] as const;

function ProxyForm({ cfg }: { cfg: TelegramProxyConfig }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [type, setType] = useState<TelegramProxyType>(cfg.type);
  const [host, setHost] = useState(cfg.host);
  const [port, setPort] = useState(cfg.port > 0 ? String(cfg.port) : "");
  const [username, setUsername] = useState(cfg.username);
  const [password, setPassword] = useState("");
  const [clearPassword, setClearPassword] = useState(false);
  const [secret, setSecret] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [touched, setTouched] = useState(false);

  const disabled = cfg.locked || busy;
  const portNum = Number(port);
  const portOk = Number.isInteger(portNum) && portNum >= 1 && portNum <= 65535;
  const hostOk = host.trim() !== "";
  const secretOk = secret !== "" || cfg.has_secret;
  const valid = type === "none" || (hostOk && portOk && (type !== "mtproxy" || secretOk));

  const save = async () => {
    setTouched(true);
    if (!valid || cfg.locked) return;
    const body: TelegramProxyUpdate = { type };
    if (type !== "none") {
      body.host = host.trim();
      body.port = portNum;
    }
    if (type === "socks5") {
      body.username = username.trim();
      if (clearPassword) body.clear_password = true;
      else if (password !== "") body.password = password;
    }
    if (type === "mtproxy" && secret !== "") body.secret = secret;
    setBusy(true);
    setError(null);
    try {
      const res = await admin.updateTelegramProxy(body);
      qc.setQueryData(QUERY_KEY, res);
      setPassword("");
      setSecret("");
      setClearPassword(false);
      setTouched(false);
      toast.success(t("admin.proxy.saved"));
    } catch (e) {
      setError(errorMessage(e, t));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex flex-col gap-4 rounded-xl border border-line bg-raised p-5">
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-sm font-semibold">{t("admin.proxy.title")}</h3>
        {cfg.locked && (
          <Badge>
            <Lock className="size-3" /> {t("admin.proxy.locked")}
          </Badge>
        )}
      </div>
      <p className="-mt-2 max-w-[68ch] text-xs text-ink-2">{t("admin.proxy.lead")}</p>
      {cfg.locked && (
        <Notice>{t("admin.proxy.lockedBody", { source: cfg.source ?? t("admin.proxy.lockedUnknown") })}</Notice>
      )}
      <div className="grid gap-4 md:grid-cols-2">
        <Field label={t("admin.proxy.type")} className="md:col-span-2 md:max-w-xs">
          {(id) => (
            <Select<TelegramProxyType>
              id={id}
              label={t("admin.proxy.type")}
              value={type}
              disabled={disabled}
              onValueChange={setType}
              options={[
                { value: "none", label: t("admin.proxy.none") },
                { value: "socks5", label: t("admin.proxy.socks5") },
                { value: "mtproxy", label: t("admin.proxy.mtproxy") },
              ]}
            />
          )}
        </Field>
        {type !== "none" && (
          <>
            <Field label={t("admin.proxy.host")} error={touched && !hostOk ? t("admin.proxy.hostRequired") : undefined}>
              {(id, d) => (
                <Input id={id} aria-describedby={d} value={host} disabled={disabled} autoComplete="off" spellCheck={false} onChange={(e) => setHost(e.target.value)} />
              )}
            </Field>
            <Field label={t("admin.proxy.port")} error={touched && !portOk ? t("admin.proxy.portInvalid") : undefined}>
              {(id, d) => (
                <Input id={id} aria-describedby={d} type="number" min={1} max={65535} value={port} disabled={disabled} className="tabular" onChange={(e) => setPort(e.target.value)} />
              )}
            </Field>
          </>
        )}
        {type === "socks5" && (
          <>
            <Field label={t("admin.proxy.username")}>
              {(id) => <Input id={id} value={username} disabled={disabled} autoComplete="off" onChange={(e) => setUsername(e.target.value)} />}
            </Field>
            <Field
              label={t("admin.proxy.password")}
              hint={clearPassword ? t("admin.proxy.passwordWillClear") : undefined}
            >
              {(id, d) => (
                <div className="flex items-start gap-2">
                  <div className="min-w-0 flex-1">
                    <PasswordInput
                      id={id}
                      aria-describedby={d}
                      value={password}
                      disabled={disabled || clearPassword}
                      autoComplete="new-password"
                      placeholder={cfg.has_password && !clearPassword ? t("admin.proxy.passwordSaved") : undefined}
                      onChange={(e) => setPassword(e.target.value)}
                    />
                  </div>
                  {cfg.has_password && (
                    <Button
                      size="sm"
                      variant="ghost"
                      className="h-9 shrink-0"
                      disabled={disabled}
                      onClick={() => {
                        setClearPassword((c) => !c);
                        setPassword("");
                      }}
                    >
                      {clearPassword ? t("admin.proxy.keepPassword") : t("admin.proxy.clearPassword")}
                    </Button>
                  )}
                </div>
              )}
            </Field>
          </>
        )}
        {type === "mtproxy" && (
          <Field
            label={t("admin.proxy.secret")}
            hint={t("admin.proxy.secretHint")}
            error={touched && !secretOk ? t("admin.proxy.secretRequired") : undefined}
            className="md:col-span-2"
          >
            {(id, d) => (
              <PasswordInput
                id={id}
                aria-describedby={d}
                value={secret}
                disabled={disabled}
                autoComplete="off"
                spellCheck={false}
                className="font-mono"
                placeholder={cfg.has_secret ? t("admin.proxy.secretSaved") : undefined}
                onChange={(e) => setSecret(e.target.value)}
              />
            )}
          </Field>
        )}
      </div>
      {error && <Notice tone="danger">{error}</Notice>}
      <div>
        <Button variant="primary" loading={busy} disabled={cfg.locked} onClick={() => void save()}>
          {t("common.save")}
        </Button>
      </div>
    </div>
  );
}

export function ProxySection() {
  const q = useQuery({ queryKey: QUERY_KEY, queryFn: ({ signal }) => admin.telegramProxy(signal) });
  return <QueryState q={q}>{q.data && <ProxyForm key={JSON.stringify(q.data)} cfg={q.data} />}</QueryState>;
}
