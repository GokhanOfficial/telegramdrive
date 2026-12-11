import { useQuery } from "@tanstack/react-query";
import { ArrowDown, ArrowUp } from "lucide-react";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { storage } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { StorageBandwidth } from "@/api/types";
import { Button, Notice, Spinner } from "@/components/ui/controls";
import { cn } from "@/lib/cn";
import { formatBytes, formatNumber } from "@/lib/format";
import { Card } from "./parts";
import { barFraction, dayDate } from "./stats";

const RANGES = [7, 30, 90] as const;
const UP = "var(--accent)";
const DOWN = "#3f8f76";

function Figure({ dir, label, bytes, count, today, allTime }: { dir: "up" | "down"; label: string; bytes: number; count: number; today: number; allTime: number }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const Icon = dir === "up" ? ArrowUp : ArrowDown;
  return (
    <div className="min-w-0 rounded-xl border border-line p-3.5">
      <div className="flex items-center gap-2 text-xs text-ink-2">
        <span
          className="inline-flex size-5 items-center justify-center rounded-md"
          style={{ background: `color-mix(in srgb, ${dir === "up" ? UP : DOWN} 16%, transparent)`, color: dir === "up" ? UP : DOWN }}
          aria-hidden
        >
          <Icon className="size-3" strokeWidth={2.4} />
        </span>
        {label}
      </div>
      <p className="mt-2 text-xl font-semibold tabular">{formatBytes(bytes, lang)}</p>
      <p className="text-xs text-ink-2 tabular">{t("usage.transfersCount", { count, formatted: formatNumber(count, lang) })}</p>
      <dl className="mt-3 grid grid-cols-2 gap-2 border-t border-line pt-2.5 text-xs">
        <div>
          <dt className="text-ink-3">{t("usage.today")}</dt>
          <dd className="font-medium tabular">{formatBytes(today, lang)}</dd>
        </div>
        <div>
          <dt className="text-ink-3">{t("usage.allTime")}</dt>
          <dd className="font-medium tabular">{formatBytes(allTime, lang)}</dd>
        </div>
      </dl>
    </div>
  );
}

function DailyChart({ data }: { data: StorageBandwidth }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const day = useMemo(() => new Intl.DateTimeFormat(lang, { day: "numeric", month: "short", timeZone: "UTC" }), [lang]);
  const days = data.daily;
  const peak = days.reduce((m, d) => Math.max(m, d.uploaded_bytes, d.downloaded_bytes), 0);
  if (peak === 0) return <p className="py-8 text-center text-sm text-ink-2">{t("usage.bandwidthNone")}</p>;
  const mid = days[Math.floor(days.length / 2)];
  return (
    <div>
      <div className="relative">
        <span className="absolute -top-0.5 left-0 z-10 rounded bg-raised/80 pr-1 text-2xs text-ink-3 tabular">{formatBytes(peak, lang)}</span>
        <ul className="flex h-36 items-end gap-px border-b border-line" role="list">
          {days.map((d) => {
            const tip = t("usage.dayTip", {
              date: day.format(dayDate(d)),
              up: formatBytes(d.uploaded_bytes, lang),
              down: formatBytes(d.downloaded_bytes, lang),
            });
            return (
              <li key={d.date} className="flex h-full min-w-0 flex-1 items-end justify-center gap-px" title={tip} aria-label={tip}>
                <span className="w-full max-w-2 rounded-t-sm" style={{ height: `${barFraction(d.uploaded_bytes, peak) * 100}%`, background: UP }} />
                <span className="w-full max-w-2 rounded-t-sm" style={{ height: `${barFraction(d.downloaded_bytes, peak) * 100}%`, background: DOWN }} />
              </li>
            );
          })}
        </ul>
      </div>
      <div className="mt-1.5 flex justify-between text-2xs text-ink-3" aria-hidden>
        <span>{day.format(dayDate(days[0]!))}</span>
        {days.length > 14 && mid && <span className="max-sm:hidden">{day.format(dayDate(mid))}</span>}
        <span>{day.format(dayDate(days[days.length - 1]!))}</span>
      </div>
      <div className="mt-3 flex gap-4 text-xs text-ink-2">
        <span className="inline-flex items-center gap-1.5">
          <span className="size-2.5 rounded-sm" style={{ background: UP }} aria-hidden />
          {t("usage.uploaded")}
        </span>
        <span className="inline-flex items-center gap-1.5">
          <span className="size-2.5 rounded-sm" style={{ background: DOWN }} aria-hidden />
          {t("usage.downloaded")}
        </span>
      </div>
    </div>
  );
}

/** The signed-in user's own upload/download volume. Loads independently of the storage summary. */
export function BandwidthCard() {
  const { t } = useTranslation();
  const [days, setDays] = useState<number>(30);
  const query = useQuery({
    queryKey: ["storage", "bandwidth", days],
    queryFn: ({ signal }) => storage.bandwidth(days, signal),
    staleTime: 15_000,
    placeholderData: (prev) => prev,
  });
  const data = query.data;

  return (
    <Card
      title={t("usage.bandwidth")}
      lead={t("usage.bandwidthLead")}
      action={
        <div role="group" aria-label={t("usage.range")} className="flex rounded-lg border border-line p-0.5">
          {RANGES.map((r) => (
            <button
              key={r}
              type="button"
              aria-pressed={days === r}
              onClick={() => setDays(r)}
              className={cn(
                "h-6 rounded-md px-2.5 text-xs font-medium transition-colors",
                days === r ? "bg-accent-soft text-accent" : "text-ink-2 hover:text-ink",
              )}
            >
              {t("usage.rangeDays", { count: r })}
            </button>
          ))}
        </div>
      }
    >
      {query.isPending ? (
        <div className="flex justify-center py-10">
          <Spinner />
        </div>
      ) : query.isError || !data ? (
        <Notice tone="danger" action={<Button size="sm" onClick={() => void query.refetch()}>{t("common.retry")}</Button>}>
          {t("usage.bandwidthError")} {errorMessage(query.error, t)}
        </Notice>
      ) : (
        <div className={cn("flex flex-col gap-4 transition-opacity", query.isFetching && "opacity-70")}>
          <div className="grid gap-3 sm:grid-cols-2">
            <Figure
              dir="up"
              label={`${t("usage.uploaded")} · ${t("usage.lastDays", { count: data.days })}`}
              bytes={data.window.uploaded_bytes}
              count={data.window.upload_count}
              today={data.today.uploaded_bytes}
              allTime={data.all_time.uploaded_bytes}
            />
            <Figure
              dir="down"
              label={`${t("usage.downloaded")} · ${t("usage.lastDays", { count: data.days })}`}
              bytes={data.window.downloaded_bytes}
              count={data.window.download_count}
              today={data.today.downloaded_bytes}
              allTime={data.all_time.downloaded_bytes}
            />
          </div>
          <DailyChart data={data} />
        </div>
      )}
    </Card>
  );
}
