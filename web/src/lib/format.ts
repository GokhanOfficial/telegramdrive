// Locale-aware formatting helpers. Sizes use binary units (KiB, MiB…) to
// match the server's limits (2,000 MiB parts, 8 MiB segments).

const UNITS = ["B", "KB", "MB", "GB", "TB", "PB"] as const;

export function formatBytes(n: number, locale = "en", digits?: number): string {
  if (!Number.isFinite(n)) return "—";
  if (n < 1024) return `${new Intl.NumberFormat(locale).format(n)} B`;
  let v = n;
  let i = 0;
  while (v >= 1024 && i < UNITS.length - 1) {
    v /= 1024;
    i++;
  }
  const d = digits ?? (v < 10 ? 1 : 0);
  return `${new Intl.NumberFormat(locale, { maximumFractionDigits: d, minimumFractionDigits: 0 }).format(v)} ${UNITS[i]}`;
}

export function formatSpeed(bytesPerSecond: number, locale = "en"): string {
  return `${formatBytes(bytesPerSecond, locale)}/s`;
}

/** "1:05", "12:40", "1:02:03" for an ETA or countdown in seconds. */
export function formatDuration(totalSeconds: number): string {
  const s = Math.max(0, Math.ceil(totalSeconds));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  const mm = h > 0 ? String(m).padStart(2, "0") : String(m);
  return `${h > 0 ? `${h}:` : ""}${mm}:${String(sec).padStart(2, "0")}`;
}

const sameDay = (a: Date, b: Date) =>
  a.getFullYear() === b.getFullYear() && a.getMonth() === b.getMonth() && a.getDate() === b.getDate();

/** Explorer date: time today, "12 Mar" this year, "12 Mar 2023" before. */
export function formatDate(iso: string | null | undefined, locale = "en", now = new Date()): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime()) || d.getFullYear() < 1971) return "—";
  if (sameDay(d, now)) return new Intl.DateTimeFormat(locale, { hour: "2-digit", minute: "2-digit" }).format(d);
  if (d.getFullYear() === now.getFullYear()) {
    return new Intl.DateTimeFormat(locale, { day: "numeric", month: "short" }).format(d);
  }
  return new Intl.DateTimeFormat(locale, { day: "numeric", month: "short", year: "numeric" }).format(d);
}

export function formatDateTime(iso: string | null | undefined, locale = "en"): string {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  return new Intl.DateTimeFormat(locale, { dateStyle: "medium", timeStyle: "short" }).format(d);
}

/** "in 3 days", "5 minutes ago". */
export function formatRelative(iso: string | null | undefined, locale = "en", now = Date.now()): string {
  if (!iso) return "—";
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return "—";
  const diff = (t - now) / 1000;
  const abs = Math.abs(diff);
  const rtf = new Intl.RelativeTimeFormat(locale, { numeric: "auto" });
  if (abs < 60) return rtf.format(Math.round(diff), "second");
  if (abs < 3600) return rtf.format(Math.round(diff / 60), "minute");
  if (abs < 86400) return rtf.format(Math.round(diff / 3600), "hour");
  if (abs < 86400 * 45) return rtf.format(Math.round(diff / 86400), "day");
  if (abs < 86400 * 365) return rtf.format(Math.round(diff / (86400 * 30)), "month");
  return rtf.format(Math.round(diff / (86400 * 365)), "year");
}

export function formatNumber(n: number, locale = "en"): string {
  return new Intl.NumberFormat(locale).format(n);
}

/** Splits "archive.tar.gz" into ["archive.tar", ".gz"] for selecting the stem on rename. */
export function splitExt(name: string): [string, string] {
  const i = name.lastIndexOf(".");
  if (i <= 0 || i === name.length - 1) return [name, ""];
  return [name.slice(0, i), name.slice(i)];
}

/** "report.pdf" → "report (2).pdf", skipping names in `taken`. */
export function nextFreeName(name: string, taken: (n: string) => boolean): string {
  const [rawStem, ext] = splitExt(name);
  // "report (2).pdf" continues at 3 instead of becoming "report (2) (2).pdf".
  const m = /^(.*) \((\d+)\)$/.exec(rawStem);
  const stem = m ? m[1]! : rawStem;
  for (let i = m ? Number(m[2]) + 1 : 2; i < 10000; i++) {
    const candidate = `${stem} (${i})${ext}`;
    if (!taken(candidate)) return candidate;
  }
  return `${stem} (${Date.now()})${ext}`;
}
