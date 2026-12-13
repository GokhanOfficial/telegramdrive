import { probeFailure, type LoadProblem } from "./media";
import { subtitleEncoding } from "./playback";

/** Only this much of a text file is ever fetched or rendered. */
export const TEXT_LIMIT = 2 * 1024 * 1024;

export type TextLoad =
  | { status: "ok"; text: string; truncated: boolean; total: number }
  | { status: "binary" }
  | { status: "problem"; problem: LoadProblem };

/** Reads at most `limit` bytes, whether or not the server honoured the Range. */
async function readCapped(res: Response, limit: number): Promise<{ bytes: Uint8Array; overflow: boolean }> {
  if (!res.body) {
    const all = new Uint8Array(await res.arrayBuffer());
    return { bytes: all.subarray(0, limit), overflow: all.length > limit };
  }
  const reader = res.body.getReader();
  const chunks: Uint8Array[] = [];
  let length = 0;
  let overflow = false;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    chunks.push(value.subarray(0, limit - length));
    length += chunks[chunks.length - 1]!.length;
    if (value.length > chunks[chunks.length - 1]!.length) {
      overflow = true;
      void reader.cancel().catch(() => undefined);
      break;
    }
  }
  const bytes = new Uint8Array(length);
  let at = 0;
  for (const c of chunks) {
    bytes.set(c, at);
    at += c.length;
  }
  return { bytes, overflow };
}

/** A cut in the middle of a UTF-8 character must not look like a legacy encoding. */
function trimPartialCharacter(bytes: Uint8Array): Uint8Array {
  for (let back = 1; back <= Math.min(3, bytes.length); back++) {
    const b = bytes[bytes.length - back]!;
    if ((b & 0xc0) === 0x80) continue;
    const need = b >= 0xf0 ? 4 : b >= 0xe0 ? 3 : b >= 0xc0 ? 2 : 1;
    return need > back ? bytes.subarray(0, bytes.length - back) : bytes;
  }
  return bytes;
}

/** UTF-8 (or UTF-16 with a BOM), else the Turkish legacy code page. */
export function decodeText(bytes: Uint8Array, truncated = false): string {
  const whole = (truncated ? trimPartialCharacter(bytes) : bytes).slice();
  return new TextDecoder(subtitleEncoding(whole.buffer, "tr")).decode(whole);
}

export function looksBinary(bytes: Uint8Array): boolean {
  const utf16 = (bytes[0] === 0xff && bytes[1] === 0xfe) || (bytes[0] === 0xfe && bytes[1] === 0xff);
  return !utf16 && bytes.subarray(0, 8192).includes(0);
}

export async function loadText(url: string, size: number, signal: AbortSignal): Promise<TextLoad> {
  try {
    const res = await fetch(url, {
      credentials: "same-origin",
      headers: { Range: `bytes=0-${TEXT_LIMIT - 1}` },
      signal,
    });
    // No byte satisfies a range on an empty file.
    if (res.status === 416) return { status: "ok", text: "", truncated: false, total: 0 };
    if (res.status === 423) return { status: "problem", problem: "locked" };
    if (res.status === 422) return { status: "problem", problem: "format" };
    if (res.status === 401 || res.status === 403) return { status: "problem", problem: "session" };
    if (!res.ok) return { status: "problem", problem: "network" };
    const { bytes, overflow } = await readCapped(res, TEXT_LIMIT);
    if (looksBinary(bytes)) return { status: "binary" };
    const ranged = Number(/\/(\d+)\s*$/.exec(res.headers.get("Content-Range") ?? "")?.[1] ?? 0);
    const total = Math.max(ranged, size, bytes.length);
    const truncated = overflow || total > bytes.length;
    return { status: "ok", text: decodeText(bytes, truncated), truncated, total };
  } catch {
    if (signal.aborted) throw new DOMException("Aborted", "AbortError");
    return { status: "problem", problem: await probeFailure(url).then((p) => (p === "format" ? "network" : p)) };
  }
}

const MAX_DEPTH = 100;

/**
 * Re-indents JSON without round-tripping the values, so long integers, number
 * formats and duplicate keys read exactly as stored. Null when it isn't JSON.
 */
export function prettyJson(source: string): string | null {
  try {
    JSON.parse(source);
  } catch {
    return null;
  }
  const tokens = source.match(/"[^"\\]*(?:\\.[^"\\]*)*"|[{}[\],:]|[^\s{}[\],:"]+/g) ?? [];
  const out: string[] = [];
  let depth = 0;
  const newline = () => out.push("\n", "  ".repeat(depth));
  for (let i = 0; i < tokens.length; i++) {
    const token = tokens[i]!;
    if (token === "{" || token === "[") {
      const close = token === "{" ? "}" : "]";
      if (tokens[i + 1] === close) {
        out.push(token, close);
        i++;
        continue;
      }
      // Indentation grows with the square of the depth; leave absurd files raw.
      if (++depth > MAX_DEPTH) return null;
      out.push(token);
      newline();
    } else if (token === "}" || token === "]") {
      depth--;
      newline();
      out.push(token);
    } else if (token === ",") {
      out.push(token);
      newline();
    } else out.push(token === ":" ? ": " : token);
  }
  return out.join("");
}

/** Spreadsheets in many locales (Turkish included) export with semicolons. */
export function sniffDelimiter(source: string): "," | ";" | "\t" {
  const counts = { ",": 0, ";": 0, "\t": 0 };
  let quoted = false;
  for (let i = 0; i < source.length && i < 20_000; i++) {
    const c = source[i]!;
    if (c === '"') quoted = !quoted;
    else if (!quoted && c === "\n") break;
    else if (!quoted && (c === "," || c === ";" || c === "\t")) counts[c]++;
  }
  if (counts["\t"] > counts[","] && counts["\t"] >= counts[";"]) return "\t";
  return counts[";"] > counts[","] ? ";" : ",";
}

export interface Table {
  rows: string[][];
  /** Rows or columns were left out. */
  clipped: boolean;
}

/** RFC 4180: quoted fields may hold delimiters, line breaks and doubled quotes. */
export function parseDelimited(source: string, delimiter: string, maxRows = 1001, maxCols = 100): Table {
  const rows: string[][] = [];
  let row: string[] = [];
  let field = "";
  let quoted = false;
  let clipped = false;
  const endField = () => {
    if (row.length < maxCols) row.push(field);
    else clipped = true;
    field = "";
  };
  const endRow = () => {
    endField();
    rows.push(row);
    row = [];
  };
  let i = 0;
  for (; i < source.length && rows.length < maxRows; i++) {
    const c = source[i]!;
    if (quoted) {
      if (c !== '"') field += c;
      else if (source[i + 1] === '"') {
        field += '"';
        i++;
      } else quoted = false;
    } else if (c === '"' && field === "") quoted = true;
    else if (c === delimiter) endField();
    else if (c === "\n" || c === "\r") {
      if (c === "\r" && source[i + 1] === "\n") i++;
      endRow();
    } else field += c;
  }
  if (i < source.length) clipped = true;
  else if (field !== "" || row.length > 0) endRow();
  return { rows, clipped };
}
