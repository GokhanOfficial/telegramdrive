import { ArrowDownWideNarrow, ArrowUpNarrowWide, ChevronDown, FilterX } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import type { SearchKind, SearchParams, SearchSortKey } from "@/api/types";
import { Button, IconButton, Input, Select } from "@/components/ui/controls";
import { cn } from "@/lib/cn";
import { SEARCH_KINDS, SEARCH_SORTS, bytesToMib, defaultDir, hasActiveFilters, mibToBytes } from "./searchFilters";

type Patch = Partial<Record<keyof SearchParams, string | number | boolean | undefined>>;

export function SearchFilterBar({
  value,
  onChange,
  onClear,
}: {
  value: SearchParams;
  onChange: (patch: Patch) => void;
  onClear: () => void;
}) {
  const { t } = useTranslation();
  const hasMore = value.ext !== undefined || value.min_size !== undefined || value.max_size !== undefined || value.after !== undefined || value.before !== undefined || value.starred === true || value.archived === true || value.include_hidden === true;
  const [moreOpen, setMoreOpen] = useState(hasMore);
  const [lastHasMore, setLastHasMore] = useState(hasMore);
  if (hasMore !== lastHasMore) {
    setLastHasMore(hasMore);
    if (hasMore) setMoreOpen(true);
  }
  const sort = value.sort ?? "modified_at";
  const dir = value.dir ?? defaultDir(value.sort);
  const kinds: (SearchKind | "all")[] = ["all", ...SEARCH_KINDS];

  return (
    <div role="group" aria-label={t("search.filters.label")} className="flex flex-col gap-2 px-4 pb-2 md:px-5">
      <div className="flex flex-wrap items-center gap-2">
        <div role="radiogroup" aria-label={t("search.filters.kind")} className="flex min-w-0 flex-wrap gap-1.5">
          {kinds.map((k) => {
            const active = (value.kind ?? "all") === k;
            return (
              <button
                key={k}
                type="button"
                role="radio"
                aria-checked={active}
                onClick={() => onChange({ kind: k === "all" ? undefined : k })}
                className={cn(
                  "h-7 rounded-full border px-3 text-xs font-medium transition-colors duration-100",
                  active ? "border-accent bg-accent-soft text-accent" : "border-line-strong text-ink-2 hover:bg-hover hover:text-ink",
                )}
              >
                {t(`search.filters.kinds.${k}`)}
              </button>
            );
          })}
        </div>
        <div className="ml-auto flex items-center gap-1.5">
          <Select<SearchSortKey>
            label={t("search.filters.sortBy")}
            value={sort}
            onValueChange={(s) => onChange({ sort: s, dir: undefined })}
            options={SEARCH_SORTS.map((s) => ({ value: s, label: t(`search.filters.sortKeys.${s}`) }))}
            className="h-8 w-36 text-xs"
          />
          <IconButton
            label={dir === "asc" ? t("search.filters.dirAsc") : t("search.filters.dirDesc")}
            onClick={() => onChange({ dir: dir === "asc" ? "desc" : "asc" })}
          >
            {dir === "asc" ? <ArrowUpNarrowWide className="size-[18px]" /> : <ArrowDownWideNarrow className="size-[18px]" />}
          </IconButton>
        </div>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Button
          size="sm"
          variant="quiet"
          aria-expanded={moreOpen}
          icon={<ChevronDown className={cn("size-3.5 transition-transform", moreOpen && "rotate-180")} />}
          onClick={() => setMoreOpen((o) => !o)}
        >
          {moreOpen ? t("search.filters.less") : t("search.filters.more")}
        </Button>
        {hasActiveFilters(value) && (
          <Button size="sm" variant="quiet" icon={<FilterX className="size-3.5" />} onClick={onClear}>
            {t("search.filters.clear")}
          </Button>
        )}
      </div>
      {moreOpen && (
        <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-5">
          <LabeledInput label={t("search.filters.ext")}>
            <Input
              value={value.ext ?? ""}
              placeholder={t("search.filters.extPlaceholder")}
              maxLength={16}
              autoCapitalize="none"
              spellCheck={false}
              onChange={(e) => onChange({ ext: e.target.value.replace(/[\s/\\]+/g, "").replace(/^\.+/, "").toLowerCase() || undefined })}
            />
          </LabeledInput>
          <LabeledInput label={t("search.filters.minSize")}>
            <MibInput bytes={value.min_size} onBytes={(b) => onChange({ min_size: b })} />
          </LabeledInput>
          <LabeledInput label={t("search.filters.maxSize")}>
            <MibInput bytes={value.max_size} onBytes={(b) => onChange({ max_size: b })} />
          </LabeledInput>
          <LabeledInput label={t("search.filters.after")}>
            <Input type="date" value={value.after ?? ""} max={value.before} onChange={(e) => onChange({ after: e.target.value || undefined })} />
          </LabeledInput>
          <LabeledInput label={t("search.filters.before")}>
            <Input type="date" value={value.before ?? ""} min={value.after} onChange={(e) => onChange({ before: e.target.value || undefined })} />
          </LabeledInput>
          <div role="group" aria-label={t("search.filters.flags")} className="col-span-full flex flex-wrap gap-1.5">
            <FlagChip label={t("search.filters.starred")} on={value.starred === true} onToggle={(v) => onChange({ starred: v || undefined })} />
            <FlagChip label={t("search.filters.archived")} on={value.archived === true} onToggle={(v) => onChange({ archived: v || undefined })} />
            <FlagChip
              label={t("search.filters.includeHidden")}
              on={value.include_hidden === true}
              onToggle={(v) => onChange({ include_hidden: v || undefined })}
            />
          </div>
        </div>
      )}
    </div>
  );
}

function FlagChip({ label, on, onToggle }: { label: string; on: boolean; onToggle: (v: boolean) => void }) {
  return (
    <button
      type="button"
      aria-pressed={on}
      onClick={() => onToggle(!on)}
      className={cn(
        "h-7 rounded-full border px-3 text-xs font-medium transition-colors duration-100",
        on ? "border-accent bg-accent-soft text-accent" : "border-line-strong text-ink-2 hover:bg-hover hover:text-ink",
      )}
    >
      {label}
    </button>
  );
}

function LabeledInput({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <label className="flex min-w-0 flex-col gap-1 text-xs text-ink-2">
      {label}
      {children}
    </label>
  );
}

/** MiB text field backed by a byte count; keeps the raw text while typing. */
function MibInput({ bytes, onBytes }: { bytes: number | undefined; onBytes: (b: number | undefined) => void }) {
  const [text, setText] = useState(bytesToMib(bytes));
  const [lastBytes, setLastBytes] = useState(bytes);
  // Resync when the URL changes from outside (clear filters, back/forward).
  if (bytes !== lastBytes) {
    setLastBytes(bytes);
    if (mibToBytes(text) !== bytes) setText(bytesToMib(bytes));
  }
  return (
    <Input
      type="number"
      inputMode="decimal"
      min={0}
      step="any"
      value={text}
      onChange={(e) => {
        setText(e.target.value);
        const b = mibToBytes(e.target.value);
        setLastBytes(b);
        onBytes(b);
      }}
    />
  );
}
