/** Accepts a bare ID or the Bot API form -100xxxxxxxxxx. */
export function parseChannelId(raw: string): number | null {
  const s = raw.trim().replace(/^-100(?=\d{5,})/, "").replace(/^-/, "");
  if (!/^\d{1,19}$/.test(s)) return null;
  const n = Number(s);
  return Number.isSafeInteger(n) && n > 0 ? n : null;
}
