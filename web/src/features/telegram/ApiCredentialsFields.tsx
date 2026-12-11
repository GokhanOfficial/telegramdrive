import { ChevronRight, ExternalLink } from "lucide-react";
import { useId, useState } from "react";
import { useTranslation } from "react-i18next";
import { Field, Input, PasswordInput } from "@/components/ui/controls";
import { cn } from "@/lib/cn";
import type { ApiCredentialsCheck, ApiCredentialsDraft } from "./apiCredentials";

/** The two inputs plus where to get the values. */
export function ApiCredentialsInputs({
  draft,
  onChange,
  check,
  required,
}: {
  draft: ApiCredentialsDraft;
  onChange: (d: ApiCredentialsDraft) => void;
  check: ApiCredentialsCheck;
  required?: boolean;
}) {
  const { t } = useTranslation();
  return (
    <div className="flex flex-col gap-3">
      <div className="grid gap-3 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]">
        <Field label={t("apiCredentials.appId")} error={check.idError && t(check.idError)}>
          {(id, d) => (
            <Input
              id={id}
              aria-describedby={d}
              aria-invalid={!!check.idError}
              inputMode="numeric"
              autoComplete="off"
              spellCheck={false}
              className="font-mono"
              placeholder="1234567"
              value={draft.appId}
              required={required}
              onChange={(e) => onChange({ ...draft, appId: e.target.value })}
            />
          )}
        </Field>
        <Field label={t("apiCredentials.appHash")} error={check.hashError && t(check.hashError)}>
          {(id, d) => (
            <PasswordInput
              id={id}
              aria-describedby={d}
              aria-invalid={!!check.hashError}
              autoComplete="off"
              spellCheck={false}
              className="font-mono"
              value={draft.appHash}
              required={required}
              onChange={(e) => onChange({ ...draft, appHash: e.target.value })}
            />
          )}
        </Field>
      </div>
      <a
        href="https://my.telegram.org/apps"
        target="_blank"
        rel="noreferrer noopener"
        className="inline-flex items-center gap-1 self-start rounded-sm text-xs font-medium text-accent hover:underline"
      >
        {t("apiCredentials.getThem")}
        <ExternalLink className="size-3" aria-hidden />
      </a>
    </div>
  );
}

/**
 * "Custom Telegram API credentials" disclosure for the add-account forms.
 * When the server has no default pair the section is permanently open and both
 * fields are required.
 */
export function ApiCredentialsSection({
  draft,
  onChange,
  check,
  required,
}: {
  draft: ApiCredentialsDraft;
  onChange: (d: ApiCredentialsDraft) => void;
  check: ApiCredentialsCheck;
  required: boolean;
}) {
  const { t } = useTranslation();
  const panel = useId();
  const [expanded, setExpanded] = useState(false);
  // Never hide the fields while they are what blocks the form.
  const open = expanded || required || !check.ok;
  return (
    <div className={cn("rounded-lg border", required ? "border-accent-line" : "border-line")}>
      {required ? (
        <div className="px-3 pt-3">
          <p className="text-sm font-medium">{t("apiCredentials.titleRequired")}</p>
          <p className="mt-0.5 text-xs text-ink-2">{t("apiCredentials.requiredHelp")}</p>
        </div>
      ) : (
        <button
          type="button"
          aria-expanded={open}
          aria-controls={panel}
          onClick={() => setExpanded(!open)}
          className="flex w-full items-center gap-2 rounded-lg px-3 py-2.5 text-left text-sm text-ink-2 hover:text-ink"
        >
          <ChevronRight className={cn("size-4 shrink-0 text-ink-3 transition-transform", open && "rotate-90")} aria-hidden />
          <span className="min-w-0 flex-1">{t("apiCredentials.titleOptional")}</span>
        </button>
      )}
      {open && (
        <div id={panel} className="flex flex-col gap-3 px-3 pt-2 pb-3">
          {!required && <p className="text-xs text-ink-2">{t("apiCredentials.optionalHelp")}</p>}
          <ApiCredentialsInputs draft={draft} onChange={onChange} check={check} required={required} />
        </div>
      )}
    </div>
  );
}
