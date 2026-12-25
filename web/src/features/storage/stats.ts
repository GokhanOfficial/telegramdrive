import type { BandwidthDay, StorageCategory, StorageCategoryKind, StorageMonth, StorageSummary } from "@/api/types";
import { STORAGE_CATEGORY_KINDS } from "@/api/types";

/** Same muted hues as `FileIcon`, so a category looks the same everywhere. */
export const CATEGORY_HUE: Record<StorageCategoryKind, string> = {
  photos: "#3f8f76",
  videos: "#7b62c4",
  audio: "#b8568a",
  documents: "#2d5bd7",
  archives: "#a87a2e",
  code: "#4b6b8a",
  other: "#7c848d",
};

const KNOWN = new Set<string>(STORAGE_CATEGORY_KINDS);

/**
 * One row per known kind, largest first (ties keep the canonical order).
 * Tolerates a server that omits empty kinds, repeats one, or sends a kind this
 * build doesn't know yet (folded into "other").
 */
export function normalizeCategories(rows: readonly StorageCategory[] | undefined): StorageCategory[] {
  const by = new Map<StorageCategoryKind, StorageCategory>(STORAGE_CATEGORY_KINDS.map((kind) => [kind, { kind, bytes: 0, count: 0 }]));
  for (const r of rows ?? []) {
    const kind = (KNOWN.has(r.kind) ? r.kind : "other") as StorageCategoryKind;
    const row = by.get(kind)!;
    row.bytes += Math.max(0, r.bytes || 0);
    row.count += Math.max(0, r.count || 0);
  }
  return STORAGE_CATEGORY_KINDS.map((k) => by.get(k)!).sort(
    (a, b) => b.bytes - a.bytes || STORAGE_CATEGORY_KINDS.indexOf(a.kind) - STORAGE_CATEGORY_KINDS.indexOf(b.kind),
  );
}

export interface Segment {
  key: StorageCategoryKind | "trash";
  bytes: number;
  /** Share of the bar's full width, 0–100. */
  width: number;
}

export interface Breakdown {
  segments: Segment[];
  /** Bytes the bar's full width stands for: the quota, or the used total when unlimited. */
  scale: number;
  /** Bytes accounted for by the segments. */
  accounted: number;
  /** used / quota in 0–1, or null when unlimited. */
  ratio: number | null;
  /** Bytes left under the quota, or null when unlimited. */
  free: number | null;
}

/**
 * Lays the stacked usage bar out. The category totals and the trash are drawn
 * as segments; `used_bytes` stays the headline figure even if a hair of
 * rounding makes the parts disagree with it.
 */
export function breakdown(s: Pick<StorageSummary, "used_bytes" | "quota_bytes" | "categories" | "trash">): Breakdown {
  const cats = normalizeCategories(s.categories).filter((c) => c.bytes > 0);
  const parts: { key: Segment["key"]; bytes: number }[] = cats.map((c) => ({ key: c.kind, bytes: c.bytes }));
  if (s.trash.bytes > 0) parts.push({ key: "trash", bytes: s.trash.bytes });
  const accounted = parts.reduce((n, p) => n + p.bytes, 0);
  const quota = s.quota_bytes !== null && s.quota_bytes >= 0 ? s.quota_bytes : null;
  const scale = Math.max(quota ?? 0, s.used_bytes, accounted);
  return {
    segments: scale > 0 ? parts.map((p) => ({ ...p, width: (p.bytes / scale) * 100 })) : [],
    scale,
    accounted,
    ratio: quota === null ? null : quota === 0 ? 1 : Math.min(1, s.used_bytes / quota),
    free: quota === null ? null : Math.max(0, quota - s.used_bytes),
  };
}

/** Whole-number percentage that never shows 0% for something non-zero or 100% for something short of all. */
export function percent(part: number, whole: number): number {
  if (whole <= 0 || part <= 0) return 0;
  const p = (part / whole) * 100;
  if (p < 1) return 1;
  if (p > 99 && part < whole) return 99;
  return Math.round(Math.min(100, p));
}

/**
 * Each part's whole-number share of the total, or null for "less than 1%".
 * Largest-remainder rounding keeps the shown numbers from adding up to more
 * than 100.
 */
export function shares(parts: readonly number[]): (number | null)[] {
  const total = parts.reduce((n, p) => n + p, 0);
  if (total <= 0) return parts.map(() => 0);
  const exact = parts.map((p) => (p / total) * 100);
  const out = exact.map((e) => (e > 0 && e < 1 ? null : Math.floor(e)));
  const shown = exact.map((_, i) => i).filter((i) => exact[i]! >= 1);
  // Tiny parts keep what they take from 100; the epsilon absorbs float error.
  let left = Math.floor(shown.reduce((n, i) => n + exact[i]!, 0) + 1e-6) - shown.reduce((n, i) => n + out[i]!, 0);
  for (const i of shown.sort((a, b) => (exact[b]! % 1) - (exact[a]! % 1))) {
    if (left-- <= 0) break;
    out[i]!++;
  }
  return out;
}

/** Bar height as a 0–1 fraction of the tallest value; non-zero values stay visible. */
export function barFraction(value: number, max: number): number {
  if (value <= 0 || max <= 0) return 0;
  return Math.max(0.03, Math.min(1, value / max));
}

export function monthDate(m: Pick<StorageMonth, "month">): Date {
  const [y, mo] = m.month.split("-").map(Number);
  return new Date(Date.UTC(y || 1970, (mo || 1) - 1, 1));
}

export function dayDate(d: Pick<BandwidthDay, "date">): Date {
  const [y, mo, da] = d.date.split("-").map(Number);
  return new Date(Date.UTC(y || 1970, (mo || 1) - 1, da || 1));
}
