import { createBLAKE3, type IHasher } from "hash-wasm";

/** Bytes covered by one segment digest; must equal internal/contenthash.SegmentSize. */
export const SEGMENT_SIZE = 8 * 1024 * 1024;

/** Reads bytes [start, end) of the input. */
export type ReadRange = (start: number, end: number) => Promise<Uint8Array>;

let hasherPromise: Promise<IHasher> | null = null;
function hasher(): Promise<IHasher> {
  hasherPromise ??= createBLAKE3(256);
  return hasherPromise;
}

function toHex(b: Uint8Array): string {
  let s = "";
  for (const x of b) s += x.toString(16).padStart(2, "0");
  return s;
}

function fromHex(h: string): Uint8Array {
  const out = new Uint8Array(h.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = parseInt(h.slice(i * 2, i * 2 + 2), 16);
  return out;
}

/**
 * BLAKE3-256 digest of each consecutive SEGMENT_SIZE segment, as hex. Empty
 * input has zero segments. Reads one segment at a time, so memory stays at
 * one segment regardless of input size.
 */
export async function segmentDigests(
  size: number,
  read: ReadRange,
  onProgress?: (hashedBytes: number) => void,
  signal?: AbortSignal,
): Promise<string[]> {
  const h = await hasher();
  const out: string[] = [];
  for (let start = 0; start < size; start += SEGMENT_SIZE) {
    signal?.throwIfAborted();
    const end = Math.min(size, start + SEGMENT_SIZE);
    const bytes = await read(start, end);
    h.init();
    h.update(bytes);
    out.push(h.digest("hex"));
    onProgress?.(end);
  }
  return out;
}

/** Content hash: BLAKE3-256 over the concatenated raw segment digests. */
export async function contentHashFromSegments(segments: string[]): Promise<string> {
  const h = await hasher();
  h.init();
  for (const s of segments) h.update(fromHex(s));
  return toHex(h.digest("binary"));
}
