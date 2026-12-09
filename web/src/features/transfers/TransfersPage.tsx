import { ArrowUpDown, FilePlus2 } from "lucide-react";
import { useEffect, useRef } from "react";
import { useTranslation } from "react-i18next";
import { Button, EmptyState } from "@/components/ui/controls";
import { toast } from "@/components/ui/toast";
import { formatBytes, formatDuration, formatSpeed } from "@/lib/format";
import { useUploadManager, useUploads } from "@/upload/UploadProvider";
import { AccountQuotas, summarize, TransferRow, useNow } from "./parts";

export function TransfersPage() {
  const { t, i18n } = useTranslation();
  const list = useUploads();
  const m = useUploadManager();
  const picker = useRef<HTMLInputElement>(null);
  const { active, size, sent, speed, eta } = summarize(list);
  const now = useNow(list.some((u) => u.waitUntil) || active.length > 0);
  const waiting = list.filter((u) => u.state === "needs_file").length;
  const finished = list.filter((u) => u.state === "done" || u.state === "canceled").length;

  useEffect(() => {
    document.title = `${t("nav.transfers")} · TelegramDrive`;
  }, [t]);

  return (
    <div className="scroll-thin min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto max-w-3xl px-4 pt-4 pb-24 md:px-6">
        <div className="flex flex-wrap items-center gap-2">
          <h1 className="mr-auto text-lg font-semibold">{t("nav.transfers")}</h1>
          {waiting > 0 && (
            <>
              <Button size="sm" icon={<FilePlus2 className="size-4" />} onClick={() => picker.current?.click()}>
                {t("transfers.resumeAll", { count: waiting })}
              </Button>
              <input
                ref={picker}
                type="file"
                multiple
                hidden
                onChange={(e) => {
                  const files = e.currentTarget.files;
                  if (files?.length) {
                    const n = m.resumeWith(Array.from(files));
                    toast.info(t("transfers.resumed", { count: n }));
                  }
                  e.currentTarget.value = "";
                }}
              />
            </>
          )}
          {active.length > 0 && (
            <Button size="sm" variant="ghost" onClick={() => m.cancelAll()}>
              {t("transfers.cancelAll")}
            </Button>
          )}
          {finished > 0 && (
            <Button size="sm" variant="ghost" onClick={() => m.clearFinished()}>
              {t("transfers.clearFinished")}
            </Button>
          )}
        </div>
        {active.length > 0 && (
          <p className="mt-1 text-sm text-ink-2 tabular">
            {t("transfers.progress", { sent: formatBytes(sent, i18n.language), size: formatBytes(size, i18n.language) })}
            {speed > 0 && ` · ${formatSpeed(speed, i18n.language)}`}
            {eta !== null && ` · ${t("transfers.left", { time: formatDuration(eta) })}`}
          </p>
        )}

        <section className="mt-5 rounded-xl border border-line bg-raised px-4 py-4">
          <AccountQuotas
            enabled
            columns={2}
            title={<h2 className="mb-3 text-sm font-semibold">{t("transfers.accountsTitle")}</h2>}
          />
          <p className="mt-3 text-xs text-ink-2">{t("transfers.quotaHelp")}</p>
        </section>

        {list.length === 0 ? (
          <EmptyState icon={<ArrowUpDown className="size-10" strokeWidth={1.4} />} title={t("transfers.emptyTitle")} body={t("transfers.emptyBody")} />
        ) : (
          <ul className="mt-5 divide-y divide-line overflow-hidden rounded-xl border border-line bg-raised">
            {list.map((u) => (
              <TransferRow key={u.key} u={u} now={now} />
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}
