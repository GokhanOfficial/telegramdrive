import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { meChannels } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { AdminAccount } from "@/api/types";
import { Button, Field, Input, Notice } from "@/components/ui/controls";
import { CopyField } from "@/components/ui/CopyField";
import { Dialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { parseChannelId } from "@/lib/channel";
import { cn } from "@/lib/cn";
import { invalidateTelegram } from "./invalidate";

type Mode = "create" | "existing";

/** Connects a channel to the signed-in user's own storage. */
export function ConnectChannelDialog({ accounts, onClose }: { accounts: AdminAccount[]; onClose: () => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const usable = accounts.filter((a) => a.enabled && (a.kind === "bot" || a.premium));
  const bots = usable.filter((a) => a.kind === "bot" && a.username);
  const canCreate = usable.some((a) => a.kind === "user");
  const [picked, setPicked] = useState<Mode | null>(null);
  const mode: Mode = canCreate ? (picked ?? "create") : "existing";
  const [raw, setRaw] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const id = parseChannelId(raw);

  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={t("channels.add")}
      width="lg"
      onSubmit={async () => {
        if (mode === "existing" && id === null) return;
        setBusy(true);
        setError(null);
        try {
          await meChannels.add(mode === "existing" ? { telegram_id: id! } : {});
          toast.success(t("channels.added"));
          invalidateTelegram(qc);
          onClose();
        } catch (e) {
          setError(errorMessage(e, t));
          // A failed create can leave a pending channel behind; show the truth.
          invalidateTelegram(qc);
        } finally {
          setBusy(false);
        }
      }}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={mode === "existing" && id === null}>
            {mode === "create" ? t("setup.chCreateAction") : t("setup.chConnect")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        {usable.length === 0 && <Notice tone="warn">{t("myTelegram.needAccountFirst")}</Notice>}
        {canCreate && (
          <div className="grid grid-cols-2 gap-1 rounded-xl bg-hover p-1" role="radiogroup" aria-label={t("channels.add")}>
            {(["create", "existing"] as const).map((m) => (
              <button
                key={m}
                type="button"
                role="radio"
                aria-checked={mode === m}
                onClick={() => setPicked(m)}
                className={cn("min-h-8 rounded-lg px-2 text-xs font-medium", mode === m ? "bg-raised text-ink shadow-[0_1px_2px_rgb(0_0_0/0.08)]" : "text-ink-2 hover:text-ink")}
              >
                {m === "create" ? t("setup.chCreate") : t("setup.chExisting")}
              </button>
            ))}
          </div>
        )}
        {mode === "create" ? (
          <p className="text-sm text-ink-2">{t("setup.chCreateBody")}</p>
        ) : (
          <>
            <ol className="list-decimal space-y-2 pl-5 text-sm text-ink-2">
              <li>{t("setup.chHow1")}</li>
              <li>
                {t("setup.chHow2")}
                {bots.length > 0 && (
                  <ul className="mt-2 flex flex-col gap-1.5" aria-label={t("myTelegram.yourBots")}>
                    {bots.map((b) => (
                      <li key={b.id}>
                        <CopyField value={`@${b.username}`} label={t("myTelegram.yourBots")} />
                      </li>
                    ))}
                  </ul>
                )}
              </li>
              <li>{t("setup.chHow3")}</li>
            </ol>
            <Field label={t("setup.chId")} hint={t("myTelegram.channelIdHint")} error={raw && id === null ? t("setup.chIdInvalid") : undefined}>
              {(fid, d) => (
                <Input
                  id={fid}
                  aria-describedby={d}
                  aria-invalid={!!raw && id === null}
                  autoComplete="off"
                  spellCheck={false}
                  className="font-mono"
                  placeholder="-1001234567890"
                  value={raw}
                  onChange={(e) => setRaw(e.target.value)}
                  required
                />
              )}
            </Field>
            {!canCreate && <p className="text-xs text-ink-3">{t("myTelegram.createNeedsPremium")}</p>}
          </>
        )}
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}
