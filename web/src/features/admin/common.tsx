import { useEffect, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Button, Notice, Select, Spinner } from "@/components/ui/controls";
import { errorMessage } from "@/api/errors";
import { cn } from "@/lib/cn";

export function SectionHeader({ title, lead, action }: { title: ReactNode; lead?: ReactNode; action?: ReactNode }) {
  return (
    <div className="mb-5 flex flex-wrap items-start gap-x-4 gap-y-3">
      <div className="min-w-0 flex-1">
        <h2 className="text-lg font-semibold tracking-[-0.01em]">{title}</h2>
        {lead && <p className="mt-1 max-w-[68ch] text-sm text-ink-2">{lead}</p>}
      </div>
      {action && <div className="flex shrink-0 flex-wrap gap-2">{action}</div>}
    </div>
  );
}

/** Pending / error / content switch for admin lists. */
export function QueryState({ q, children }: { q: { isPending: boolean; isError: boolean; error: unknown; refetch: () => unknown }; children: ReactNode }) {
  const { t } = useTranslation();
  if (q.isPending)
    return (
      <div className="flex h-24 items-center justify-center">
        <Spinner />
      </div>
    );
  if (q.isError)
    return (
      <Notice tone="danger" action={<Button size="sm" onClick={() => void q.refetch()}>{t("common.retry")}</Button>}>
        {errorMessage(q.error, t)}
      </Notice>
    );
  return <>{children}</>;
}

/** Bordered list container with responsive rows. */
export function Rows({ children, className }: { children: ReactNode; className?: string }) {
  return <ul className={cn("divide-y divide-line overflow-hidden rounded-xl border border-line bg-raised", className)}>{children}</ul>;
}

const UNITS = [
  { v: "GiB", n: 1024 ** 3 },
  { v: "MiB", n: 1024 ** 2 },
  { v: "KiB", n: 1024 },
  { v: "B", n: 1 },
] as const;
export type ByteUnit = (typeof UNITS)[number]["v"];

/** Largest binary unit that represents `bytes` exactly. */
export function bestUnit(bytes: number): ByteUnit {
  return (UNITS.find((u) => bytes >= u.n && bytes % u.n === 0) ?? UNITS[3]).v;
}
export const unitBytes = (u: ByteUnit) => UNITS.find((x) => x.v === u)!.n;

/** Number + unit editor for byte quantities; the unit sticks while typing. */
export function BytesInput({ value, onChange, id, disabled, label }: { value: number; onChange: (n: number) => void; id?: string; disabled?: boolean; label: string }) {
  const [unit, setUnit] = useState<ByteUnit>(() => bestUnit(value));
  const [text, setText] = useState(() => String(value / unitBytes(unit)));
  // Follow external resets (e.g. "restore default").
  useEffect(() => {
    if (Math.round(Number(text) * unitBytes(unit)) !== value) {
      const u = bestUnit(value);
      setUnit(u);
      setText(String(value / unitBytes(u)));
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value]);
  return (
    <div className="flex gap-2">
      <input
        id={id}
        type="number"
        min={0}
        step="any"
        inputMode="decimal"
        disabled={disabled}
        className="h-9 w-full min-w-0 rounded-lg border border-line-strong bg-raised px-3 text-sm tabular outline-none focus-visible:border-accent focus-visible:ring-2 focus-visible:ring-accent/25 disabled:opacity-60"
        value={text}
        aria-label={label}
        onChange={(e) => {
          setText(e.target.value);
          if (e.target.value !== "") onChange(Math.round(Number(e.target.value) * unitBytes(unit)));
        }}
      />
      <Select<ByteUnit>
        label={label}
        value={unit}
        disabled={disabled}
        className="w-24 shrink-0"
        onValueChange={(u) => {
          setUnit(u);
          onChange(Math.round(Number(text || 0) * unitBytes(u)));
        }}
        options={UNITS.map((u) => ({ value: u.v, label: u.v }))}
      />
    </div>
  );
}
