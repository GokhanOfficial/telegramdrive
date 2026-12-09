/// <reference lib="webworker" />
import { contentHashFromSegments, segmentDigests } from "./contentHash";

export type HashRequest = { type: "hash"; id: number; file: Blob } | { type: "cancel"; id: number };
export type HashResponse =
  | { id: number; type: "progress"; hashed: number }
  | { id: number; type: "done"; segments: string[]; contentHash: string }
  | { id: number; type: "error"; message: string };

const scope = self as unknown as DedicatedWorkerGlobalScope;
const cancelled = new Set<number>();

scope.onmessage = async (ev: MessageEvent<HashRequest>) => {
  const msg = ev.data;
  if (msg.type === "cancel") {
    cancelled.add(msg.id);
    return;
  }
  const { id, file } = msg;
  const controller = new AbortController();
  try {
    const segments = await segmentDigests(
      file.size,
      async (start, end) => {
        if (cancelled.has(id)) controller.abort();
        return new Uint8Array(await file.slice(start, end).arrayBuffer());
      },
      (hashed) => scope.postMessage({ id, type: "progress", hashed } satisfies HashResponse),
      controller.signal,
    );
    const contentHash = await contentHashFromSegments(segments);
    scope.postMessage({ id, type: "done", segments, contentHash } satisfies HashResponse);
  } catch (e) {
    scope.postMessage({ id, type: "error", message: e instanceof Error ? e.message : String(e) } satisfies HashResponse);
  } finally {
    cancelled.delete(id);
  }
};
