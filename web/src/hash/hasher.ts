import type { HashRequest, HashResponse } from "./hash.worker";

type Pending = { resolve: (s: string[]) => void; reject: (e: Error) => void; onProgress?: (n: number) => void };

/** Hashes files in a dedicated worker, off the main thread. */
export class WorkerHasher {
  private worker: Worker | null = null;
  private nextId = 1;
  private pending = new Map<number, Pending>();

  private ensure(): Worker {
    if (this.worker) return this.worker;
    const w = new Worker(new URL("./hash.worker.ts", import.meta.url), { type: "module" });
    w.onmessage = (ev: MessageEvent<HashResponse>) => {
      const msg = ev.data;
      const p = this.pending.get(msg.id);
      if (!p) return;
      if (msg.type === "progress") p.onProgress?.(msg.hashed);
      else {
        this.pending.delete(msg.id);
        if (msg.type === "done") p.resolve(msg.segments);
        else p.reject(new Error(msg.message));
      }
    };
    w.onerror = (ev) => {
      // A crashed worker fails every pending hash; the next call starts a new one.
      for (const p of this.pending.values()) p.reject(new Error(ev.message || "hash worker failed"));
      this.pending.clear();
      w.terminate();
      this.worker = null;
    };
    this.worker = w;
    return w;
  }

  segments(file: Blob, onProgress?: (hashed: number) => void, signal?: AbortSignal): Promise<string[]> {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      if (signal?.aborted) return reject(new DOMException("Aborted", "AbortError"));
      const worker = this.ensure();
      this.pending.set(id, { resolve, reject, onProgress });
      signal?.addEventListener(
        "abort",
        () => {
          if (!this.pending.delete(id)) return;
          worker.postMessage({ type: "cancel", id } satisfies HashRequest);
          reject(new DOMException("Aborted", "AbortError"));
        },
        { once: true },
      );
      worker.postMessage({ type: "hash", id, file } satisfies HashRequest);
    });
  }
}
