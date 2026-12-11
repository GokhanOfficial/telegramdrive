import { readPref, writePref } from "@/lib/storage";

/** Resume positions, one entry per file uid, newest kept. */
const KEY = "tgd.resume";
const LIMIT = 200;
/** Shorter clips always start from the beginning. */
const MIN_DURATION = 120;
const MIN_POSITION = 5;
const WATCHED = 0.95;

type Store = Record<string, [position: number, savedAt: number]>;
const isStore = (v: unknown): v is Store => typeof v === "object" && v !== null && !Array.isArray(v);

export function savePosition(uid: string, position: number, duration: number): void {
  if (!Number.isFinite(position) || !Number.isFinite(duration) || duration <= MIN_DURATION) return;
  const store = readPref<Store>(KEY, {}, isStore);
  if (position >= duration * WATCHED) delete store[uid];
  else if (position >= MIN_POSITION) store[uid] = [Math.floor(position), Date.now()];
  else return;
  const entries = Object.entries(store);
  if (entries.length > LIMIT) {
    entries.sort((a, b) => b[1][1] - a[1][1]);
    for (const [old] of entries.slice(LIMIT)) delete store[old];
  }
  writePref(KEY, store);
}

/** Where to continue this video, or null to start over. */
export function resumePosition(uid: string, duration: number): number | null {
  if (!Number.isFinite(duration) || duration <= MIN_DURATION) return null;
  const position = readPref<Store>(KEY, {}, isStore)[uid]?.[0];
  if (typeof position !== "number" || position < MIN_POSITION || position >= duration * WATCHED) return null;
  return position;
}

export function clearPosition(uid: string): void {
  const store = readPref<Store>(KEY, {}, isStore);
  delete store[uid];
  writePref(KEY, store);
}

/** Cue markup (`<i>`, `<font>`, `{\an8}`) as plain text; ArtPlayer escapes what it draws. */
export function sanitizeVtt(vtt: string): string {
  return vtt.replace(/\{\\[^}]*\}/g, "").replace(/<\/?[a-zA-Z][^>\n]*>/g, "");
}

/** Subtitle files are often saved in a legacy code page rather than UTF-8. */
export function subtitleEncoding(bytes: ArrayBuffer, language: string): string {
  const head = new Uint8Array(bytes, 0, Math.min(2, bytes.byteLength));
  if (head[0] === 0xff && head[1] === 0xfe) return "utf-16le";
  if (head[0] === 0xfe && head[1] === 0xff) return "utf-16be";
  try {
    new TextDecoder("utf-8", { fatal: true }).decode(bytes);
    return "utf-8";
  } catch {
    return language.startsWith("tr") ? "windows-1254" : "windows-1252";
  }
}
