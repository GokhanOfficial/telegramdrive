/** Accepts a bare ID, the Bot API form -100xxxxxxxxxx or a private t.me/c/… message link. */
export function parseChannelId(raw: string): number | null {
  const trimmed = raw.trim();
  const link = /^(?:https?:\/\/)?t\.me\/c\/(\d+)(?:[/?#]|$)/i.exec(trimmed);
  const s = link ? link[1]! : trimmed.replace(/^-100(?=\d{5,})/, "").replace(/^-/, "");
  if (!/^\d{1,19}$/.test(s)) return null;
  const n = Number(s);
  return Number.isSafeInteger(n) && n > 0 ? n : null;
}
