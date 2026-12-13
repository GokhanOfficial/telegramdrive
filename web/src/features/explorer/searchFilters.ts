import type { SearchKind, SearchParams, SearchSortKey, SortOrder } from "@/api/types";

export const SEARCH_KINDS: readonly SearchKind[] = ["photo", "video", "audio", "document", "archive"];
export const SEARCH_SORTS: readonly SearchSortKey[] = ["modified_at", "name", "size"];
export const MIB = 1024 * 1024;

/** Keys owned by the filter bar (everything in the URL except `q`). */
const FILTER_KEYS = ["kind", "ext", "min_size", "max_size", "after", "before"] as const;
/** Boolean URL flags; `include_hidden` only widens results, so it is not an "active filter". */
const FLAG_KEYS = ["starred", "archived", "include_hidden"] as const;

function flag(v: string | null): true | undefined {
  return v === "true" || v === "1" ? true : undefined;
}
const DATE_ONLY_RE = /^(\d{4})-(\d{2})-(\d{2})$/;
const RFC3339_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;

function byteCount(v: string | null): number | undefined {
  if (v === null || !/^\d+$/.test(v)) return undefined;
  const n = Number(v);
  return Number.isSafeInteger(n) ? n : undefined;
}

function isRealCalendarDate(y: number, m: number, d: number): boolean {
  if (m < 1 || m > 12 || d < 1 || d > 31) return false;
  const dt = new Date(Date.UTC(y, m - 1, d));
  return dt.getUTCFullYear() === y && dt.getUTCMonth() === m - 1 && dt.getUTCDate() === d;
}

function date(v: string | null): string | undefined {
  if (!v) return undefined;
  const m = DATE_ONLY_RE.exec(v);
  if (m) return isRealCalendarDate(Number(m[1]), Number(m[2]), Number(m[3])) ? v : undefined;
  if (!RFC3339_RE.test(v)) return undefined;
  const [ymd] = v.split("T");
  const dm = DATE_ONLY_RE.exec(ymd!);
  if (!dm || !isRealCalendarDate(Number(dm[1]), Number(dm[2]), Number(dm[3]))) return undefined;
  return Number.isNaN(Date.parse(v)) ? undefined : v;
}

/** Converts date-only filters (`YYYY-MM-DD`) to local-timezone RFC 3339 bounds for the API. */
export function toApiSearchParams(s: SearchParams): SearchParams {
  const out: SearchParams = { ...s };
  if (out.after && DATE_ONLY_RE.test(out.after)) {
    const [, y, m, d] = DATE_ONLY_RE.exec(out.after)!;
    out.after = new Date(Number(y), Number(m) - 1, Number(d), 0, 0, 0, 0).toISOString();
  }
  if (out.before && DATE_ONLY_RE.test(out.before)) {
    const [, y, m, d] = DATE_ONLY_RE.exec(out.before)!;
    out.before = new Date(Number(y), Number(m) - 1, Number(d), 23, 59, 59, 999).toISOString();
  }
  return out;
}

/** Reads and validates search parameters from a URL; invalid values are dropped. */
export function parseSearchParams(p: URLSearchParams): SearchParams {
  const out: SearchParams = {};
  const q = (p.get("q") ?? "").trim();
  if (q) out.q = q;
  const kind = p.get("kind");
  if (kind && (SEARCH_KINDS as readonly string[]).includes(kind)) out.kind = kind as SearchKind;
  const ext = (p.get("ext") ?? "").trim().replace(/^\.+/, "").toLowerCase();
  if (ext) out.ext = ext;
  const min = byteCount(p.get("min_size"));
  if (min !== undefined) out.min_size = min;
  const max = byteCount(p.get("max_size"));
  if (max !== undefined) out.max_size = max;
  const after = date(p.get("after"));
  if (after) out.after = after;
  const before = date(p.get("before"));
  if (before) out.before = before;
  if (flag(p.get("starred"))) out.starred = true;
  if (flag(p.get("archived"))) out.archived = true;
  if (flag(p.get("include_hidden"))) out.include_hidden = true;
  const sort = p.get("sort");
  if (sort && (SEARCH_SORTS as readonly string[]).includes(sort)) out.sort = sort as SearchSortKey;
  const dir = p.get("dir");
  if (dir === "asc" || dir === "desc") out.dir = dir;
  return out;
}

/** True when any filter (not q, sort or dir) narrows the results. */
export function hasActiveFilters(s: SearchParams): boolean {
  return FILTER_KEYS.some((k) => s[k] !== undefined) || s.starred === true || s.archived === true;
}

/** Direction the server applies when `dir` is omitted. */
export function defaultDir(sort: SearchSortKey | undefined): SortOrder {
  return sort === "name" ? "asc" : "desc";
}

/**
 * Applies a patch to URL params. `undefined` removes a key, other values set it.
 * Unrelated params are preserved; `sort`/`dir` equal to the server defaults are omitted.
 */
export function patchSearchParams(
  current: URLSearchParams,
  patch: Partial<Record<keyof SearchParams, string | number | boolean | undefined>>,
): URLSearchParams {
  const next = new URLSearchParams(current);
  for (const [k, v] of Object.entries(patch)) {
    if (v === undefined || v === "" || v === false) next.delete(k);
    else if (v === true) next.set(k, "true");
    else next.set(k, String(v));
  }
  const parsed = parseSearchParams(next);
  if (parsed.dir && parsed.dir === defaultDir(parsed.sort)) next.delete("dir");
  if (parsed.sort === "modified_at" && !next.has("dir")) next.delete("sort");
  return next;
}

/** Removes every filter but keeps q, sort and dir. */
export function clearFilterParams(current: URLSearchParams): URLSearchParams {
  const next = new URLSearchParams(current);
  for (const k of FILTER_KEYS) next.delete(k);
  for (const k of FLAG_KEYS) next.delete(k);
  return next;
}

/** Converts a MiB form value to bytes; blank or invalid input yields undefined. */
export function mibToBytes(v: string): number | undefined {
  const n = Number(v);
  if (!v.trim() || !Number.isFinite(n) || n < 0) return undefined;
  return Math.round(n * MIB);
}

/** Converts bytes to a MiB form value ("" when unset). */
export function bytesToMib(b: number | undefined): string {
  return b === undefined ? "" : String(Math.round((b / MIB) * 1000) / 1000);
}
