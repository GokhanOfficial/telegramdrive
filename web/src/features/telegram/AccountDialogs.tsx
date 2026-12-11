import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { isApiError } from "@/api/client";
import type { AccountsApi } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { AdminAccount } from "@/api/types";
import { Button, Field, Input, Notice } from "@/components/ui/controls";
import { ConfirmDialog, Dialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { AddAccountPanel } from "@/features/admin/AddAccount";
import { BytesInput } from "@/features/admin/common";
import { ApiCredentialsInputs } from "./ApiCredentialsFields";
import { checkApiCredentials, emptyApiCredentials } from "./apiCredentials";
import { invalidateTelegram } from "./invalidate";

export function AddAccountDialog({
  api,
  serverApiConfigured,
  open,
  onOpenChange,
}: {
  api: AccountsApi;
  serverApiConfigured?: boolean;
  open: boolean;
  onOpenChange: (o: boolean) => void;
}) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  return (
    <Dialog open={open} onOpenChange={onOpenChange} title={t("accounts.add")} width="lg">
      <AddAccountPanel
        api={api}
        serverApiConfigured={serverApiConfigured}
        onAdded={(a) => {
          toast.success(t("accounts.addedToast", { name: a.label || a.username || a.id }));
          invalidateTelegram(qc);
          onOpenChange(false);
        }}
      />
    </Dialog>
  );
}

type CredentialsMode = "keep" | "replace" | "clear";

export function EditAccountDialog({
  api,
  account,
  serverApiConfigured,
  onClose,
}: {
  api: AccountsApi;
  account: AdminAccount;
  serverApiConfigured?: boolean;
  onClose: () => void;
}) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [label, setLabel] = useState(account.label);
  const [quota, setQuota] = useState(account.daily_quota);
  const [rps, setRps] = useState(String(account.rps));
  const [parts, setParts] = useState(String(account.max_concurrent_parts));
  const [mode, setMode] = useState<CredentialsMode>("keep");
  const [draft, setDraft] = useState(emptyApiCredentials);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const custom = !!account.has_custom_api_credentials;
  const noServerDefault = serverApiConfigured === false;
  const check = checkApiCredentials(draft, mode === "replace");

  const keep = () => {
    setMode("keep");
    setDraft(emptyApiCredentials);
  };

  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={t("accounts.editTitle", { name: account.label || account.id })}
      onSubmit={async () => {
        if (mode === "replace" && !check.ok) return;
        setBusy(true);
        setError(null);
        try {
          await api.update(account.id, {
            label: label.trim(),
            daily_quota: quota,
            rps: Number(rps),
            max_concurrent_parts: Number(parts),
            ...(mode === "replace" ? check.value : mode === "clear" ? { clear_api_credentials: true } : {}),
          });
          toast.success(t("common.saved"));
          invalidateTelegram(qc);
          onClose();
        } catch (e) {
          setError(errorMessage(e, t));
        } finally {
          setBusy(false);
        }
      }}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={mode === "replace" && !check.ok}>
            {t("common.save")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <Field label={t("accounts.label")}>{(id) => <Input id={id} value={label} maxLength={128} onChange={(e) => setLabel(e.target.value)} />}</Field>
        <Field label={t("accounts.dailyQuota")} hint={t("accounts.dailyQuotaHint")}>
          {(id) => <BytesInput id={id} value={quota} onChange={setQuota} label={t("accounts.dailyQuota")} />}
        </Field>
        <div className="grid grid-cols-2 gap-3">
          <Field label={t("accounts.rps")} hint={t("accounts.rpsHint")}>
            {(id, d) => <Input id={id} aria-describedby={d} type="number" min={1} max={100} value={rps} onChange={(e) => setRps(e.target.value)} required />}
          </Field>
          <Field label={t("accounts.parallel")} hint={t("accounts.parallelHint")}>
            {(id, d) => <Input id={id} aria-describedby={d} type="number" min={1} max={8} value={parts} onChange={(e) => setParts(e.target.value)} required />}
          </Field>
        </div>
        <fieldset className="min-w-0 rounded-lg border border-line px-3 pb-3">
          <legend className="px-1 text-xs font-medium">{t("apiCredentials.title")}</legend>
          <p className="mb-2 text-sm text-ink-2" role="status">
            {mode === "clear"
              ? t("apiCredentials.willClear")
              : custom
                ? t("apiCredentials.customActive", { id: account.custom_app_id ?? "—" })
                : noServerDefault
                  ? t("apiCredentials.noneConfigured")
                  : t("apiCredentials.usingDefault")}
          </p>
          {mode === "replace" && (
            <div className="mb-3">
              <ApiCredentialsInputs draft={draft} onChange={setDraft} check={check} required />
            </div>
          )}
          <div className="flex flex-wrap gap-2">
            {mode === "keep" ? (
              <>
                <Button size="sm" variant="secondary" onClick={() => setMode("replace")}>
                  {custom ? t("apiCredentials.replace") : t("apiCredentials.useCustom")}
                </Button>
                {custom && (
                  <Button size="sm" variant="quiet" disabled={noServerDefault} onClick={() => setMode("clear")}>
                    {t("apiCredentials.useDefault")}
                  </Button>
                )}
              </>
            ) : (
              <Button size="sm" variant="quiet" onClick={keep}>
                {t("apiCredentials.keepCurrent")}
              </Button>
            )}
          </div>
          {mode === "keep" && custom && noServerDefault && <p className="mt-2 text-xs text-ink-3">{t("apiCredentials.noDefaultToUse")}</p>}
        </fieldset>
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

export function RemoveAccountDialog({ api, account, onClose }: { api: AccountsApi; account: AdminAccount | null; onClose: () => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  return (
    <ConfirmDialog
      open={!!account}
      onOpenChange={(o) => !o && onClose()}
      title={t("accounts.removeTitle", { name: account?.label || account?.username || account?.id || "" })}
      body={t("accounts.removeBody")}
      confirmLabel={t("accounts.remove")}
      danger
      onConfirm={async () => {
        if (!account) return;
        try {
          await api.remove(account.id);
          toast.success(t("accounts.removed"));
        } catch (e) {
          toast.error(isApiError(e, "account_in_use") ? t("accounts.inUse") : errorMessage(e, t));
        } finally {
          invalidateTelegram(qc);
        }
      }}
    />
  );
}
