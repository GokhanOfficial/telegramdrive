import { ApiError } from "@/api/client";
import type {
  AccountRef,
  ChunkResponse,
  CreateUploadRequest,
  CreateUploadResponse,
  DriveNode,
  Id,
  UploadConflictPolicy,
  UploadStatus,
} from "@/api/types";

// The upload manager owns every browser-side upload: hashing for dedup,
// session creation, chunked PUTs with retry, resume after a reload, and a
// global limit on concurrently running work. It is plain TypeScript (no
// React) so its protocol behaviour is unit-tested against a fake transport.
//
// Protocol notes (internal/api/upload*.go is authoritative):
// - The server's `confirmed` offset is the only truth; it can be lower than
//   what we sent (it rewinds to a durable segment boundary).
// - 409 offset_mismatch carries details.confirmed: continue from there.
// - 429 / 503 carry Retry-After (FLOOD_WAIT, busy account, reconciliation):
//   wait exactly that long; these waits are not failures.
// - 409 upload_replan_required: cancel the session and plan a new one.
// - 202 copy_pending (dedup copy queued): poll the session for its node.

export interface UploadTransport {
  create(req: CreateUploadRequest): Promise<CreateUploadResponse>;
  status(uploadId: Id): Promise<UploadStatus>;
  /** `offset` is relative to the start of the part. */
  putChunk(
    uploadId: Id,
    partNo: number,
    offset: number,
    body: Blob,
    onProgress: (sentBytes: number) => void,
    signal: AbortSignal,
  ): Promise<ChunkResponse>;
  cancel(uploadId: Id): Promise<void>;
  /** mkdir with exist_ok; returns the folder id. */
  ensureDir(parentId: Id, name: string): Promise<Id>;
}

export interface SegmentHasher {
  segments(file: Blob, onProgress?: (hashedBytes: number) => void, signal?: AbortSignal): Promise<string[]>;
}

/** What survives a page reload: enough to find the session and re-match the file. */
export interface PersistedUpload {
  key: string;
  uploadId: Id;
  name: string;
  size: number;
  mtime: number;
  parentId: Id;
  relDir?: string;
}

export interface UploadStorage {
  load(): PersistedUpload[];
  save(items: PersistedUpload[]): void;
}

export type UploadState =
  | "queued"
  | "hashing"
  | "creating"
  | "uploading"
  | "copying"
  | "finishing"
  | "needs_file"
  | "done"
  | "error"
  | "canceled";

export interface PartView {
  no: number;
  offset: number;
  size: number;
  confirmed: number;
  /** Bytes of the in-flight chunk already sent but not yet confirmed. */
  inflight: number;
  account: AccountRef | null;
}

export interface UploadView {
  key: string;
  name: string;
  /** Folder path below the drop target, for folder uploads ("Photos/2024"). */
  relDir: string;
  parentId: Id;
  size: number;
  state: UploadState;
  hashed: number;
  parts: readonly PartView[];
  /** confirmed + inflight across parts. */
  sent: number;
  /** Bytes per second over the last few seconds; 0 when idle. */
  speed: number;
  deduplicated: boolean;
  node: DriveNode | null;
  /** API error code (or "network", "stalled", "file_changed"). */
  error: string | null;
  /** Account of the most recently active part. */
  account: AccountRef | null;
  /** Set while waiting before a retry; epoch milliseconds. */
  waitUntil: number | null;
  /** Error code that caused the wait (flood_wait, account_unavailable, ...). */
  waitReason: string | null;
}

export interface FileLike extends Blob {
  readonly name: string;
  readonly lastModified: number;
}

export interface AddEntry {
  file: FileLike;
  parentId: Id;
  /** Folder names below parentId to create first (folder upload), outermost first. */
  dirs?: string[];
  /** Policy for an existing file of the same name; unset lets the server decide. */
  conflict?: UploadConflictPolicy;
}

export interface ManagerOptions {
  transport: UploadTransport;
  hasher: SegmentHasher;
  storage: UploadStorage;
  concurrency: number;
  dedupMinBytes: number;
  /** Backoff retries for transient failures without Retry-After. */
  maxRetries?: number;
  /** Cap on server-directed (Retry-After) waits for one unit of work. */
  maxWaits?: number;
  /** Interval for polling a deduplicated copy. */
  copyPollMs?: number;
  sleep?: (ms: number, signal?: AbortSignal) => Promise<void>;
  now?: () => number;
  /** Coalesces change notifications (the UI passes requestAnimationFrame). */
  schedule?: (flush: () => void) => void;
  onCompleted?: (node: DriveNode, parentId: Id) => void;
  /** A folder upload made sure a folder exists in `parentId`. */
  onFolder?: (parentId: Id) => void;
}

/**
 * Chunk boundaries sit on a fixed grid of `chunkSize` from the part start, so a
 * retry or resume always re-sends exactly the [start, end) the server expects,
 * even when resuming from a mid-chunk confirmed offset.
 */
export function chunkRange(partSize: number, confirmed: number, chunkSize: number): [number, number] {
  const end = Math.min(partSize, (Math.floor(confirmed / chunkSize) + 1) * chunkSize);
  return [confirmed, end];
}

export function isAbort(e: unknown): boolean {
  return e instanceof DOMException && e.name === "AbortError";
}

/** Transient failures worth retrying with backoff (network errors, 5xx, 408, 429). */
export function isRetryable(e: unknown): boolean {
  if (e instanceof ApiError) return e.status >= 500 || e.status === 408 || e.status === 429;
  return !isAbort(e);
}

export function backoffMs(attempt: number): number {
  return Math.min(30_000, 1000 * 2 ** (attempt - 1));
}

export function defaultSleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    const t = setTimeout(done, ms);
    function done() {
      clearTimeout(t);
      signal?.removeEventListener("abort", done);
      resolve();
    }
    signal?.addEventListener("abort", done, { once: true });
  });
}

interface Item {
  key: string;
  file: FileLike | null;
  name: string;
  size: number;
  mtime: number;
  parentId: Id;
  dirs: string[];
  dirCache: Map<string, Promise<Id>> | null;
  conflict: UploadConflictPolicy | undefined;
  relDir: string;
  state: UploadState;
  uploadId: Id | null;
  chunkSize: number;
  parts: PartView[];
  activeParts: Set<number>;
  hashed: number;
  segments: string[] | null;
  deduplicated: boolean;
  node: DriveNode | null;
  error: string | null;
  account: AccountRef | null;
  waitUntil: number | null;
  waitReason: string | null;
  replans: number;
  abort: AbortController;
  samples: [number, number][];
  view: UploadView | null;
}

type Work = { kind: "prepare"; item: Item } | { kind: "part"; item: Item; part: PartView } | { kind: "finish"; item: Item };

let keySeq = 0;
const newKey = () => `u${Date.now().toString(36)}${(keySeq++).toString(36)}`;

const LIVE: ReadonlySet<UploadState> = new Set(["queued", "hashing", "creating", "uploading", "copying", "finishing"]);

export function isActive(v: Pick<UploadView, "state">): boolean {
  return LIVE.has(v.state);
}

/** Errors the user can fix by retrying later (as opposed to e.g. a changed file). */
export function canRetry(v: Pick<UploadView, "state" | "error">): boolean {
  return v.state === "error" && v.error !== "file_changed";
}

export class UploadManager {
  private readonly o: Required<Omit<ManagerOptions, "onCompleted" | "onFolder">> & Pick<ManagerOptions, "onCompleted" | "onFolder">;
  private readonly items = new Map<string, Item>();
  private readonly listeners = new Set<() => void>();
  private snapshot: UploadView[] = [];
  private dirty = true;
  private notifyQueued = false;
  private slots = 0;
  private idleWaiters: (() => void)[] = [];

  constructor(opts: ManagerOptions) {
    this.o = {
      maxRetries: 6,
      maxWaits: 500,
      copyPollMs: 2000,
      sleep: defaultSleep,
      now: () => Date.now(),
      schedule: (f) => f(),
      ...opts,
    };
    for (const p of this.o.storage.load()) {
      const it = this.newItem(p.name, p.size, p.mtime, p.parentId, [], null, p.key);
      it.relDir = p.relDir ?? "";
      it.uploadId = p.uploadId;
      it.state = "needs_file";
    }
  }

  // ---- public API -----------------------------------------------------------

  subscribe = (fn: () => void): (() => void) => {
    this.listeners.add(fn);
    return () => this.listeners.delete(fn);
  };

  getSnapshot = (): UploadView[] => {
    if (this.dirty) {
      this.snapshot = [...this.items.values()].map((it) => (it.view ??= this.toView(it)));
      this.dirty = false;
    }
    return this.snapshot;
  };

  setConcurrency(n: number): void {
    this.o.concurrency = Math.max(1, n);
    this.pump();
  }

  setDedupMinBytes(n: number): void {
    this.o.dedupMinBytes = n;
  }

  add(entries: AddEntry[]): void {
    // Scope folder creation promises to this upload batch so a folder moved
    // between batches is resolved fresh on the server.
    const batchDirs = new Map<string, Promise<Id>>();
    for (const e of entries) {
      const mtime = Math.floor(e.file.lastModified / 1000);
      const dirs = e.dirs ?? [];
      // Dropping the file of an interrupted upload again resumes that upload.
      const waiting = this.findWaiting(e.file, mtime, e.parentId, dirs.join("/"));
      if (waiting) this.attach(waiting, e.file);
      else this.newItem(e.file.name, e.file.size, mtime, e.parentId, dirs, e.file, undefined, e.conflict, dirs.length > 0 ? batchDirs : null);
    }
    this.changed();
    this.pump();
  }

  hasActive(): boolean {
    for (const it of this.items.values()) if (LIVE.has(it.state)) return true;
    return false;
  }

  /** Re-attaches files to uploads interrupted by a reload. Returns how many matched. */
  resumeWith(files: FileLike[]): number {
    let n = 0;
    for (const f of files) {
      const it = this.findWaiting(f, Math.floor(f.lastModified / 1000));
      if (it) {
        this.attach(it, f);
        n++;
      }
    }
    this.changed();
    this.pump();
    return n;
  }

  retry(key: string): void {
    const it = this.items.get(key);
    if (!it || it.state !== "error") return;
    it.state = it.file ? "queued" : "needs_file";
    it.error = null;
    if (it.dirs.length > 0) it.dirCache = new Map();
    it.abort = new AbortController();
    this.touch(it);
    this.pump();
  }

  /** Retries a failed upload under another name (after a name conflict). */
  retryAs(key: string, name: string): void {
    const it = this.items.get(key);
    if (!it || it.state !== "error" || !it.file) return;
    it.name = name;
    it.uploadId = null;
    it.parts = [];
    this.retry(key);
  }

  cancel(key: string): void {
    const it = this.items.get(key);
    if (!it || it.state === "done" || it.state === "canceled") return;
    it.abort.abort();
    it.state = "canceled";
    it.waitUntil = null;
    if (it.uploadId) void this.o.transport.cancel(it.uploadId).catch(() => undefined);
    it.uploadId = null;
    it.file = null;
    it.dirCache = null;
    this.touch(it);
    this.persist();
  }

  cancelAll(): void {
    for (const it of this.items.values()) if (LIVE.has(it.state) || it.state === "needs_file") this.cancel(it.key);
  }

  /** Forgets an interrupted upload without a file (keeps the server session to expire). */
  dismiss(key: string): void {
    const it = this.items.get(key);
    if (!it) return;
    if (LIVE.has(it.state)) return this.cancel(key);
    this.items.delete(key);
    this.changed();
    this.persist();
  }

  clearFinished(): void {
    for (const [k, it] of this.items) {
      if (it.state === "done" || it.state === "canceled") this.items.delete(k);
    }
    this.changed();
  }

  /** Resolves once no slot is running (tests). */
  whenIdle(): Promise<void> {
    if (this.slots === 0) return Promise.resolve();
    return new Promise((r) => this.idleWaiters.push(r));
  }

  // ---- scheduling -------------------------------------------------------------

  private pump(): void {
    while (this.slots < this.o.concurrency) {
      const work = this.nextWork();
      if (!work) break;
      this.slots++;
      void this.runSlot(work);
    }
  }

  private async runSlot(first: Work): Promise<void> {
    let work: Work | null = first;
    while (work) {
      try {
        if (work.kind === "prepare") await this.prepare(work.item);
        else if (work.kind === "part") await this.runPart(work.item, work.part);
        else await this.finishByStatus(work.item);
      } catch (e) {
        // Defensive: a bug in one unit must not wedge the slot.
        if (!isAbort(e)) this.fail(work.item, e);
      }
      // Respect a lowered concurrency between work units.
      work = this.slots <= this.o.concurrency ? this.nextWork() : null;
    }
    this.slots--;
    if (this.slots === 0) {
      const w = this.idleWaiters;
      this.idleWaiters = [];
      w.forEach((r) => r());
    }
  }

  /** Claims the next unit of work. Parts of started uploads go before new files. */
  private nextWork(): Work | null {
    for (const it of this.items.values()) {
      if (it.state !== "uploading") continue;
      let pending = false;
      for (const p of it.parts) {
        if (p.confirmed >= p.size) continue;
        pending = true;
        if (!it.activeParts.has(p.no)) {
          it.activeParts.add(p.no);
          return { kind: "part", item: it, part: p };
        }
      }
      if (!pending && it.activeParts.size === 0) {
        // Every part is confirmed but no PUT reported the node.
        it.state = "finishing";
        this.touch(it);
        return { kind: "finish", item: it };
      }
    }
    for (const it of this.items.values()) {
      if (it.state === "queued") {
        it.state = "creating";
        this.touch(it);
        return { kind: "prepare", item: it };
      }
    }
    return null;
  }

  // ---- per-item steps -------------------------------------------------------------

  private async prepare(it: Item): Promise<void> {
    const signal = it.abort.signal;
    let attempts = 0;
    let waits = 0;
    for (;;) {
      try {
        await this.prepareOnce(it, signal);
        return;
      } catch (e) {
        if (signal.aborted || it.state === "canceled") return;
        const wait = this.waitFor(e, ++attempts, waits);
        if (wait === null) return this.fail(it, e);
        if (e instanceof ApiError && e.retryAfter !== null) waits++;
        await this.pause(it, wait, e);
        if (signal.aborted) return;
        it.state = "creating";
        this.touch(it);
      }
    }
  }

  private async prepareOnce(it: Item, signal: AbortSignal): Promise<void> {
    if (it.uploadId) {
      // Resume: the server's confirmed offsets are the only truth.
      try {
        const st = await this.o.transport.status(it.uploadId);
        if (signal.aborted) return;
        if (st.state === "completed" && st.node) return this.finish(it, st.node, !!st.deduplicated);
        if (st.deduplicated) {
          it.deduplicated = true;
          return this.pollCopy(it, signal);
        }
        this.adoptStatus(it, st);
        if (it.state === "error" || it.state === "queued") return;
        it.state = "uploading";
        this.touch(it);
        return;
      } catch (e) {
        if (!(e instanceof ApiError && e.status === 404)) throw e;
        it.uploadId = null; // expired or cancelled on the server: start over
        it.parts = [];
        this.persist();
      }
    }

    if (it.dirs.length > 0) {
      it.parentId = await this.resolveDirs(it.parentId, it.dirs, it.dirCache ?? new Map());
      it.dirs = [];
      it.dirCache = null;
    }

    if (it.size > 0 && it.size >= this.o.dedupMinBytes && !it.segments && it.file) {
      it.state = "hashing";
      this.touch(it);
      it.segments = await this.o.hasher.segments(
        it.file,
        (n) => {
          it.hashed = n;
          this.touch(it);
        },
        signal,
      );
      if (signal.aborted) return;
      it.state = "creating";
      this.touch(it);
    }

    const res = await this.o.transport.create({
      parent_id: it.parentId,
      name: it.name,
      size: it.size,
      mtime: it.mtime,
      segment_hashes: it.segments ?? undefined,
      ...(it.conflict ? { conflict: it.conflict } : {}),
    });
    if (signal.aborted) {
      if (res.status !== "completed") void this.o.transport.cancel(res.upload_id).catch(() => undefined);
      return;
    }
    if (res.status === "completed") {
      if (res.node) return this.finish(it, res.node, res.deduplicated);
      throw new ApiError(502, "missing_node", "Upload completed without a node");
    }
    it.uploadId = res.upload_id;
    this.persist();
    if (res.status === "copy_pending") {
      it.deduplicated = true;
      return this.pollCopy(it, signal);
    }
    it.chunkSize = res.chunk_size;
    it.parts = res.parts.map((p) => ({ ...p, confirmed: 0, inflight: 0, account: null }));
    it.state = "uploading";
    this.touch(it);
  }

  /** Waits for a server-side dedup copy to finish. */
  private async pollCopy(it: Item, signal: AbortSignal): Promise<void> {
    it.state = "copying";
    this.touch(it);
    while (!signal.aborted && it.uploadId) {
      await this.o.sleep(this.o.copyPollMs, signal);
      if (signal.aborted) return;
      const st = await this.o.transport.status(it.uploadId);
      if (st.state === "completed" && st.node) return this.finish(it, st.node, true);
      if (st.error_code === "copy_failed") throw new ApiError(409, "copy_failed", "Telegram copy failed");
    }
  }

  private adoptStatus(it: Item, st: UploadStatus): void {
    it.chunkSize = st.chunk_size;
    it.parts = st.parts.map((p) => ({
      no: p.no,
      offset: p.offset,
      size: p.size,
      confirmed: p.confirmed,
      inflight: 0,
      account: p.account,
    }));
    if (st.parts.some((p) => p.error_code === "upload_replan_required")) {
      // The status already tells us the plan is dead; replan on the next pass.
      this.replan(it);
    }
  }

  /** Cancels the server session and plans a new one (409 upload_replan_required). */
  private replan(it: Item): void {
    if (it.replans >= 2) {
      this.fail(it, new ApiError(409, "upload_replan_required", "Upload replan required"));
      return;
    }
    it.replans++;
    if (it.uploadId) void this.o.transport.cancel(it.uploadId).catch(() => undefined);
    it.uploadId = null;
    it.parts = [];
    it.state = "queued";
    this.touch(it);
    this.persist();
  }

  private async runPart(it: Item, part: PartView): Promise<void> {
    const signal = it.abort.signal;
    let attempts = 0;
    let waits = 0;
    let mismatches = 0;
    let stalls = 0;
    try {
      while (part.confirmed < part.size && it.state === "uploading" && it.file && it.uploadId) {
        const [start, end] = chunkRange(part.size, part.confirmed, it.chunkSize);
        const body = it.file.slice(part.offset + start, part.offset + end);
        try {
          const res = await this.o.transport.putChunk(
            it.uploadId,
            part.no,
            start,
            body,
            (sent) => {
              part.inflight = Math.min(sent, end - start);
              this.touch(it);
            },
            signal,
          );
          attempts = 0;
          part.inflight = 0;
          if (res.confirmed > part.confirmed) stalls = 0;
          else if (++stalls > 3) throw new ApiError(0, "stalled", "The server is not confirming progress");
          part.confirmed = Math.max(0, Math.min(part.size, res.confirmed));
          if (res.account) part.account = it.account = res.account;
          this.touch(it);
          if (res.upload_state === "completed" && res.node) return this.finish(it, res.node, false);
        } catch (e) {
          part.inflight = 0;
          if (signal.aborted || it.state !== "uploading") return;
          if (e instanceof ApiError) {
            if (e.code === "offset_mismatch" && typeof e.details.confirmed === "number") {
              if (++mismatches > 20) return this.fail(it, e);
              part.confirmed = e.details.confirmed; // continue from where the server is
              this.touch(it);
              continue;
            }
            if (e.status === 404) {
              // Session expired mid-upload: create a fresh one.
              it.uploadId = null;
              it.parts = [];
              it.state = "queued";
              this.touch(it);
              this.persist();
              return;
            }
            if (e.code === "upload_replan_required") return this.replan(it);
            if (e.code === "segment_mismatch") return this.fail(it, new ApiError(409, "file_changed", e.message));
            if (e.code === "stalled") return this.fail(it, e);
          }
          const wait = this.waitFor(e, ++attempts, waits);
          if (wait === null) return this.fail(it, e);
          if (e instanceof ApiError && e.retryAfter !== null) {
            waits++;
            attempts--; // server-directed waits are not failures
          }
          await this.pause(it, wait, e);
        }
      }
    } finally {
      it.activeParts.delete(part.no);
    }
  }

  /** All parts confirmed but no node yet: the status call finishes the upload. */
  private async finishByStatus(it: Item): Promise<void> {
    const signal = it.abort.signal;
    for (let attempt = 1; it.uploadId && !signal.aborted; attempt++) {
      try {
        const st = await this.o.transport.status(it.uploadId);
        if (st.state === "completed" && st.node) return this.finish(it, st.node, false);
        if (st.parts.some((p) => p.confirmed < p.size)) {
          this.adoptStatus(it, st);
          if (it.state === "finishing") it.state = "uploading";
          this.touch(it);
          return;
        }
        if (attempt > this.o.maxRetries) throw new ApiError(0, "stalled", "Upload did not complete");
        await this.o.sleep(backoffMs(attempt), signal);
      } catch (e) {
        if (signal.aborted) return;
        const wait = this.waitFor(e, attempt, 0);
        if (wait === null) return this.fail(it, e);
        await this.pause(it, wait, e);
        it.state = "finishing";
        this.touch(it);
      }
    }
  }

  /** How long to wait before retrying after `e`, or null to give up. */
  private waitFor(e: unknown, attempt: number, waits: number): number | null {
    if (e instanceof ApiError && e.retryAfter !== null && (e.status === 429 || e.status === 503)) {
      if (waits >= this.o.maxWaits) return null;
      return Math.max(500, e.retryAfter * 1000);
    }
    if (!isRetryable(e) || attempt > this.o.maxRetries) return null;
    return backoffMs(attempt);
  }

  private async pause(it: Item, ms: number, cause: unknown): Promise<void> {
    it.waitUntil = this.o.now() + ms;
    it.waitReason = cause instanceof ApiError ? cause.code : "network";
    this.touch(it);
    await this.o.sleep(ms, it.abort.signal);
    it.waitUntil = null;
    it.waitReason = null;
    this.touch(it);
  }

  private async resolveDirs(parentId: Id, dirs: string[], dirCache: Map<string, Promise<Id>>): Promise<Id> {
    let id = parentId;
    let path = parentId;
    for (const name of dirs) {
      path += "/" + name;
      let p = dirCache.get(path);
      if (!p) {
        p = this.o.transport.ensureDir(id, name);
        dirCache.set(path, p);
        const parent = id;
        p.then(
          () => this.o.onFolder?.(parent),
          () => dirCache.delete(path),
        );
      }
      id = await p;
    }
    return id;
  }

  private finish(it: Item, node: DriveNode, deduplicated: boolean): void {
    if (it.state === "done" || it.state === "canceled") return;
    it.state = "done";
    it.node = node;
    it.deduplicated = it.deduplicated || deduplicated;
    it.file = null;
    it.waitUntil = null;
    it.waitReason = null;
    it.error = null;
    for (const p of it.parts) p.confirmed = p.size;
    this.touch(it);
    this.persist();
    this.o.onCompleted?.(node, it.parentId);
  }

  private fail(it: Item, e: unknown): void {
    if (it.state === "canceled" || it.state === "done") return;
    it.state = "error";
    it.waitUntil = null;
    it.waitReason = null;
    it.error = e instanceof ApiError ? e.code : "network";
    this.touch(it);
  }

  // ---- bookkeeping -----------------------------------------------------------------

  private newItem(
    name: string,
    size: number,
    mtime: number,
    parentId: Id,
    dirs: string[],
    file: FileLike | null,
    key = newKey(),
    conflict?: UploadConflictPolicy,
    dirCache: Map<string, Promise<Id>> | null = null,
  ): Item {
    const it: Item = {
      key,
      file,
      name,
      size,
      mtime,
      parentId,
      dirs,
      dirCache,
      conflict,
      relDir: dirs.join("/"),
      state: "queued",
      uploadId: null,
      chunkSize: 0,
      parts: [],
      activeParts: new Set(),
      hashed: 0,
      segments: null,
      deduplicated: false,
      node: null,
      error: null,
      account: null,
      waitUntil: null,
      waitReason: null,
      replans: 0,
      abort: new AbortController(),
      samples: [],
      view: null,
    };
    this.items.set(key, it);
    return it;
  }

  private findWaiting(f: FileLike, mtime: number, parentId?: Id, relDir?: string): Item | undefined {
    for (const it of this.items.values()) {
      if (
        it.state === "needs_file" &&
        it.name === f.name &&
        it.size === f.size &&
        it.mtime === mtime &&
        (relDir === undefined || it.relDir === relDir) &&
        (parentId === undefined || relDir !== "" || it.parentId === parentId)
      )
        return it;
    }
    return undefined;
  }

  private attach(it: Item, f: FileLike): void {
    it.file = f;
    it.state = "queued";
    it.error = null;
    it.abort = new AbortController();
    this.touch(it);
  }

  private persist(): void {
    const out: PersistedUpload[] = [];
    for (const it of this.items.values()) {
      if (it.uploadId && it.state !== "done" && it.state !== "canceled") {
        out.push({
          key: it.key,
          uploadId: it.uploadId,
          name: it.name,
          size: it.size,
          mtime: it.mtime,
          parentId: it.parentId,
          relDir: it.relDir || undefined,
        });
      }
    }
    this.o.storage.save(out);
  }

  private touch(it: Item): void {
    it.view = null;
    this.changed();
  }

  private changed(): void {
    this.dirty = true;
    if (this.notifyQueued) return;
    this.notifyQueued = true;
    this.o.schedule(() => {
      this.notifyQueued = false;
      this.listeners.forEach((l) => l());
    });
  }

  private toView(it: Item): UploadView {
    let sent = 0;
    for (const p of it.parts) sent += p.confirmed + p.inflight;
    if (it.state === "done") sent = it.size;
    // Speed over a sliding window of ~4 s of samples.
    const now = this.o.now();
    if (it.state === "uploading") {
      const last = it.samples[it.samples.length - 1];
      if (!last || last[1] !== sent || now - last[0] > 500) it.samples.push([now, sent]);
      while (it.samples.length > 2 && now - it.samples[0]![0] > 4000) it.samples.shift();
    } else {
      it.samples = [];
    }
    let speed = 0;
    const first = it.samples[0];
    if (first && now - first[0] > 250) speed = Math.max(0, (sent - first[1]) / ((now - first[0]) / 1000));
    return {
      key: it.key,
      name: it.name,
      relDir: it.relDir,
      parentId: it.parentId,
      size: it.size,
      state: it.state,
      hashed: it.hashed,
      parts: it.parts.map((p) => ({ ...p })),
      sent,
      speed,
      deduplicated: it.deduplicated,
      node: it.node,
      error: it.error,
      account: it.account,
      waitUntil: it.waitUntil,
      waitReason: it.waitReason,
    };
  }
}
