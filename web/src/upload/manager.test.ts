import { describe, expect, it } from "vitest";
import { ApiError } from "@/api/client";
import type { ChunkResponse, CreateUploadRequest, CreateUploadResponse, DriveNode, UploadStatus } from "@/api/types";
import {
  chunkRange,
  UploadManager,
  type FileLike,
  type ManagerOptions,
  type PersistedUpload,
  type UploadStorage,
  type UploadTransport,
} from "./manager";

// A small in-memory model of the server's upload protocol: fixed-size parts,
// chunk grid per part, authoritative `confirmed` offsets, and injectable
// failures. Sizes are tiny so every boundary case is cheap to hit.

interface Session {
  id: string;
  req: CreateUploadRequest;
  parts: { no: number; offset: number; size: number; confirmed: number }[];
  completed: boolean;
  cancelled: boolean;
  copy: boolean;
  data: Uint8Array;
}

type Fault = (call: { uploadId: string; partNo: number; offset: number }) => Error | undefined;

class FakeServer implements UploadTransport {
  sessions = new Map<string, Session>();
  nextId = 1;
  puts: { uploadId: string; partNo: number; offset: number; length: number }[] = [];
  inflight = 0;
  maxInflight = 0;
  faults: Fault[] = [];
  createFaults: (() => Error | undefined)[] = [];
  dirs: { parentId: string; name: string }[] = [];
  creates: CreateUploadRequest[] = [];
  cancels: string[] = [];
  copyPolls = 0;
  copyAfterPolls = -1;

  constructor(
    readonly partSize: number,
    readonly chunkSize: number,
  ) {}

  node(s: Session): DriveNode {
    return {
      id: `n${s.id}`,
      uid: s.id,
      parent_id: s.req.parent_id,
      name: s.req.name,
      kind: "file",
      size: s.req.size,
      mime: "",
      encrypted: false,
      status: "stored",
      part_count: s.parts.length,
      created_at: "",
      modified_at: "",
      has_subdirs: false,
    };
  }

  async create(req: CreateUploadRequest): Promise<CreateUploadResponse> {
    await Promise.resolve();
    const fault = this.createFaults.shift()?.();
    if (fault) throw fault;
    this.creates.push(req);
    const id = String(this.nextId++);
    const parts = [];
    for (let off = 0, no = 1; off < req.size; off += this.partSize, no++) {
      parts.push({ no, offset: off, size: Math.min(this.partSize, req.size - off), confirmed: 0 });
    }
    const s: Session = {
      id,
      req,
      parts,
      completed: false,
      cancelled: false,
      copy: this.copyAfterPolls >= 0,
      data: new Uint8Array(req.size),
    };
    this.sessions.set(id, s);
    if (s.copy) return { status: "copy_pending", upload_id: id, expires_at: "", deduplicated: true };
    return {
      status: "pending",
      upload_id: id,
      chunk_size: this.chunkSize,
      parts: parts.map(({ no, offset, size }) => ({ no, offset, size })),
      expires_at: "",
    };
  }

  async status(uploadId: string): Promise<UploadStatus> {
    await Promise.resolve();
    const s = this.sessions.get(uploadId);
    if (!s || s.cancelled) throw new ApiError(404, "upload_expired", "expired");
    if (s.copy) {
      this.copyPolls++;
      if (this.copyPolls >= this.copyAfterPolls) s.completed = true;
    }
    return {
      upload_id: uploadId,
      state: s.completed ? "completed" : "uploading",
      name: s.req.name,
      size: s.req.size,
      parent_id: s.req.parent_id,
      chunk_size: this.chunkSize,
      parts: s.parts.map((p) => ({ ...p, account: null })),
      deduplicated: s.copy || undefined,
      node: s.completed ? this.node(s) : undefined,
    };
  }

  async putChunk(
    uploadId: string,
    partNo: number,
    offset: number,
    body: Blob,
    onProgress: (n: number) => void,
  ): Promise<ChunkResponse> {
    this.inflight++;
    this.maxInflight = Math.max(this.maxInflight, this.inflight);
    try {
      const bytes = new Uint8Array(await body.arrayBuffer());
      this.puts.push({ uploadId, partNo, offset, length: bytes.length });
      const fault = this.faults.shift()?.({ uploadId, partNo, offset });
      if (fault) throw fault;
      const s = this.sessions.get(uploadId);
      if (!s || s.cancelled) throw new ApiError(404, "upload_expired", "expired");
      const p = s.parts[partNo - 1]!;
      if (offset !== p.confirmed) {
        throw new ApiError(409, "offset_mismatch", "mismatch", { confirmed: p.confirmed });
      }
      const [, end] = chunkRange(p.size, offset, this.chunkSize);
      if (bytes.length !== end - offset) throw new ApiError(400, "invalid_chunk", "bad length");
      s.data.set(bytes, p.offset + offset);
      onProgress(bytes.length);
      p.confirmed = end;
      if (s.parts.every((x) => x.confirmed === x.size)) s.completed = true;
      return {
        confirmed: p.confirmed,
        upload_state: s.completed ? "completed" : "uploading",
        account: { id: "7", label: "bot", kind: "bot", premium: false },
        node: s.completed ? this.node(s) : undefined,
      };
    } finally {
      this.inflight--;
    }
  }

  async cancel(uploadId: string): Promise<void> {
    this.cancels.push(uploadId);
    const s = this.sessions.get(uploadId);
    if (s) s.cancelled = true;
  }

  async ensureDir(parentId: string, name: string): Promise<string> {
    await Promise.resolve();
    this.dirs.push({ parentId, name });
    return `${parentId}/${name}`;
  }
}

function makeFile(size: number, name = "f.bin", lastModified = 1_700_000_000_000): FileLike {
  const data = new Uint8Array(size);
  for (let i = 0; i < size; i++) data[i] = (i * 7 + 3) % 256;
  return new File([data], name, { lastModified });
}

function memoryStorage(initial: PersistedUpload[] = []): UploadStorage & { items: PersistedUpload[] } {
  const store = {
    items: initial,
    load: () => store.items,
    save: (items: PersistedUpload[]) => {
      store.items = items;
    },
  };
  return store;
}

function setup(server: FakeServer, opts: Partial<ManagerOptions> = {}) {
  const sleeps: number[] = [];
  const completed: DriveNode[] = [];
  const hashed: Blob[] = [];
  const storage = (opts.storage as ReturnType<typeof memoryStorage>) ?? memoryStorage();
  const m = new UploadManager({
    transport: server,
    hasher: {
      segments: async (file) => {
        hashed.push(file);
        return ["ab".repeat(32)];
      },
    },
    storage,
    concurrency: 2,
    dedupMinBytes: 1000,
    sleep: async (ms) => {
      sleeps.push(ms);
      await Promise.resolve();
    },
    onCompleted: (n) => completed.push(n),
    ...opts,
  });
  return { m, sleeps, completed, hashed, storage };
}

async function settle(m: UploadManager) {
  // Work can re-enter the queue after an idle moment (e.g. a replan).
  for (let i = 0; i < 5; i++) {
    await m.whenIdle();
    await new Promise((r) => setTimeout(r, 0));
  }
}

describe("chunkRange", () => {
  it("keeps chunk boundaries on the part's grid when resuming mid-chunk", () => {
    expect(chunkRange(10, 0, 4)).toEqual([0, 4]);
    expect(chunkRange(10, 6, 4)).toEqual([6, 8]);
    expect(chunkRange(10, 8, 4)).toEqual([8, 10]);
  });
});

describe("UploadManager", () => {
  it("reports each folder that gained a folder during a folder upload", async () => {
    const server = new FakeServer(10, 4);
    const parents: string[] = [];
    const { m } = setup(server, { onFolder: (p) => parents.push(p) });
    m.add([
      { file: makeFile(10, "a.bin"), parentId: "0", dirs: ["top", "sub"] },
      { file: makeFile(10, "b.bin"), parentId: "0", dirs: ["top"] },
    ]);
    await settle(m);
    expect(parents.sort()).toEqual(["0", "0/top"]);
  });

  it("scopes directory resolution to each upload batch so a moved folder is not reused", async () => {
    const server = new FakeServer(10, 4);
    let version = 1;
    server.ensureDir = async (parentId: string, name: string) => {
      await Promise.resolve();
      server.dirs.push({ parentId, name });
      return `${parentId}/${name}-v${version}`;
    };
    const { m } = setup(server);

    // Batch 1: two files share one ensureDir call for "Docs".
    m.add([
      { file: makeFile(5, "a.bin"), parentId: "0", dirs: ["Docs"] },
      { file: makeFile(5, "b.bin"), parentId: "0", dirs: ["Docs"] },
    ]);
    await settle(m);
    expect(server.dirs).toEqual([{ parentId: "0", name: "Docs" }]);
    expect(server.creates.map((c) => c.parent_id)).toEqual(["0/Docs-v1", "0/Docs-v1"]);

    // Simulate moving the original folder away so the server creates a new folder ID.
    version = 2;
    m.add([{ file: makeFile(5, "c.bin"), parentId: "0", dirs: ["Docs"] }]);
    await settle(m);
    expect(server.dirs).toHaveLength(2);
    expect(server.creates[2]?.parent_id).toBe("0/Docs-v2");
  });

  it("uploads every part on the chunk grid with bounded concurrency", async () => {
    const server = new FakeServer(10, 4);
    const { m, completed } = setup(server, { concurrency: 2 });
    const file = makeFile(25);
    m.add([{ file, parentId: "0" }]);
    await settle(m);

    const [view] = m.getSnapshot();
    expect(view?.state).toBe("done");
    expect(completed).toHaveLength(1);
    expect(server.maxInflight).toBeLessThanOrEqual(2);
    const s = server.sessions.get("1")!;
    expect(Array.from(s.data)).toEqual(Array.from(new Uint8Array(await file.arrayBuffer())));
    // Part 1 (10 bytes, chunk 4): 0-4, 4-8, 8-10. Part 3 is 5 bytes: 0-4, 4-5.
    const part1 = server.puts.filter((p) => p.partNo === 1).map((p) => [p.offset, p.length]);
    expect(part1).toEqual([
      [0, 4],
      [4, 4],
      [8, 2],
    ]);
  });

  it("sends the chosen conflict policy with create and omits it otherwise", async () => {
    const server = new FakeServer(10, 4);
    const { m } = setup(server);
    m.add([
      { file: makeFile(5, "a.bin"), parentId: "0", conflict: "replace" },
      { file: makeFile(5, "b.bin"), parentId: "0" },
    ]);
    await settle(m);
    const byName = new Map([...server.sessions.values()].map((x) => [x.req.name, x.req]));
    expect(byName.get("a.bin")?.conflict).toBe("replace");
    expect(byName.get("b.bin")).not.toHaveProperty("conflict");
  });

  it("only hashes files at or above the dedup threshold", async () => {
    const server = new FakeServer(4096, 4096);
    const { m, hashed } = setup(server, { dedupMinBytes: 1000 });
    m.add([
      { file: makeFile(999, "small"), parentId: "0" },
      { file: makeFile(1000, "big"), parentId: "0" },
    ]);
    await settle(m);
    expect(hashed).toHaveLength(1);
    const byName = Object.fromEntries(server.creates.map((c) => [c.name, c.segment_hashes]));
    expect(byName.small).toBeUndefined();
    expect(byName.big).toHaveLength(1);
  });

  it("continues from the server's offset after offset_mismatch", async () => {
    const server = new FakeServer(12, 4);
    const { m } = setup(server, { concurrency: 1 });
    server.faults.push(() => undefined, () => undefined);
    // Before the third chunk arrives the server rewinds the part to a
    // durable boundary (4): the PUT at 8 must be answered with 409.
    server.faults.push(({ uploadId }) => {
      server.sessions.get(uploadId)!.parts[0]!.confirmed = 4;
      return undefined;
    });
    m.add([{ file: makeFile(12), parentId: "0" }]);
    await settle(m);
    expect(m.getSnapshot()[0]?.state).toBe("done");
    expect(server.puts.map((p) => p.offset)).toEqual([0, 4, 8, 4, 8]);
    const s = server.sessions.get("1")!;
    expect(s.completed).toBe(true);
  });

  it("waits exactly Retry-After for throttling without counting it as a failure", async () => {
    const server = new FakeServer(4, 4);
    const { m, sleeps } = setup(server, { concurrency: 1, maxRetries: 1 });
    for (let i = 0; i < 3; i++) {
      server.faults.push(() => new ApiError(429, "flood_wait", "pause", {}, 17));
    }
    m.add([{ file: makeFile(4), parentId: "0" }]);
    await settle(m);
    expect(m.getSnapshot()[0]?.state).toBe("done");
    expect(sleeps).toEqual([17_000, 17_000, 17_000]);
  });

  it("retries upload_outcome_pending (503 + Retry-After) on the same offset", async () => {
    const server = new FakeServer(8, 8);
    const { m, sleeps } = setup(server, { concurrency: 1 });
    server.faults.push(() => new ApiError(503, "upload_outcome_pending", "reconciling", {}, 2));
    m.add([{ file: makeFile(8), parentId: "0" }]);
    await settle(m);
    expect(m.getSnapshot()[0]?.state).toBe("done");
    expect(sleeps).toEqual([2000]);
    expect(server.puts.map((p) => p.offset)).toEqual([0, 0]);
  });

  it("gives up after maxRetries transient failures and resumes from the server on retry", async () => {
    const server = new FakeServer(8, 4);
    const { m, sleeps } = setup(server, { concurrency: 1, maxRetries: 2 });
    server.faults.push(() => undefined); // first chunk lands
    for (let i = 0; i < 3; i++) server.faults.push(() => new ApiError(502, "telegram_error", "boom"));
    m.add([{ file: makeFile(8), parentId: "0" }]);
    await settle(m);
    const failed = m.getSnapshot()[0]!;
    expect(failed.state).toBe("error");
    expect(failed.error).toBe("telegram_error");
    expect(sleeps).toEqual([1000, 2000]);

    m.retry(failed.key);
    await settle(m);
    expect(m.getSnapshot()[0]?.state).toBe("done");
    // The retry asked the server where to continue and never re-sent offset 0.
    expect(server.puts.filter((p) => p.offset === 0)).toHaveLength(1);
  });

  it("resumes a persisted session after a reload once the file is supplied again", async () => {
    const server = new FakeServer(8, 4);
    const file = makeFile(16, "movie.mkv");
    // First "page": upload one chunk, then lose the page.
    const first = setup(server, { concurrency: 1 });
    server.faults.push(() => undefined);
    server.faults.push(() => new ApiError(400, "invalid_request", "stop here"));
    first.m.add([{ file, parentId: "42" }]);
    await settle(first.m);
    const persisted = first.storage.items;
    expect(persisted).toHaveLength(1);
    expect(persisted[0]).toMatchObject({ name: "movie.mkv", size: 16, parentId: "42" });

    // Second "page": the upload is waiting for its file.
    server.puts = [];
    const second = setup(server, { storage: memoryStorage(persisted), concurrency: 1 });
    expect(second.m.getSnapshot()[0]?.state).toBe("needs_file");
    expect(second.m.resumeWith([makeFile(16, "other.bin")])).toBe(0);
    expect(second.m.resumeWith([file])).toBe(1);
    await settle(second.m);
    expect(second.m.getSnapshot()[0]?.state).toBe("done");
    expect(server.creates).toHaveLength(1);
    // Only the unconfirmed bytes were sent again.
    expect(server.puts.map((p) => [p.partNo, p.offset])).toEqual([
      [1, 4],
      [2, 0],
      [2, 4],
    ]);
    expect(second.storage.items).toEqual([]);
  });

  it("re-plans the session on upload_replan_required", async () => {
    const server = new FakeServer(8, 8);
    const { m } = setup(server, { concurrency: 1 });
    server.faults.push(() => new ApiError(409, "upload_replan_required", "replan"));
    m.add([{ file: makeFile(8), parentId: "0" }]);
    await settle(m);
    expect(m.getSnapshot()[0]?.state).toBe("done");
    expect(server.cancels).toEqual(["1"]);
    expect(server.creates).toHaveLength(2);
  });

  it("starts a new session when the old one expired mid-upload", async () => {
    const server = new FakeServer(8, 4);
    const { m } = setup(server, { concurrency: 1 });
    server.faults.push(() => new ApiError(404, "upload_expired", "gone"));
    m.add([{ file: makeFile(8), parentId: "0" }]);
    await settle(m);
    expect(m.getSnapshot()[0]?.state).toBe("done");
    expect(server.creates).toHaveLength(2);
  });

  it("polls a deduplicated copy until the node exists", async () => {
    const server = new FakeServer(4096, 4096);
    server.copyAfterPolls = 3;
    const { m, sleeps, completed } = setup(server, { dedupMinBytes: 1, copyPollMs: 1500 });
    m.add([{ file: makeFile(64), parentId: "0" }]);
    await settle(m);
    const v = m.getSnapshot()[0]!;
    expect(v.state).toBe("done");
    expect(v.deduplicated).toBe(true);
    expect(server.puts).toHaveLength(0);
    expect(sleeps).toEqual([1500, 1500, 1500]);
    expect(completed).toHaveLength(1);
  });

  it("marks changed files as failed on segment_mismatch", async () => {
    const server = new FakeServer(8, 8);
    const { m } = setup(server, { concurrency: 1 });
    server.faults.push(() => new ApiError(409, "segment_mismatch", "changed"));
    m.add([{ file: makeFile(8), parentId: "0" }]);
    await settle(m);
    expect(m.getSnapshot()[0]).toMatchObject({ state: "error", error: "file_changed" });
  });

  it("cancels the server session and stops sending", async () => {
    const server = new FakeServer(8, 4);
    const { m } = setup(server, { concurrency: 1 });
    let key = "";
    server.faults.push(() => {
      m.cancel(key);
      return undefined;
    });
    m.add([{ file: makeFile(8), parentId: "0" }]);
    key = m.getSnapshot()[0]!.key;
    await settle(m);
    expect(m.getSnapshot()[0]?.state).toBe("canceled");
    expect(server.cancels).toEqual(["1"]);
    expect(server.puts).toHaveLength(1);
  });

  it("creates each folder of a folder upload once", async () => {
    const server = new FakeServer(4096, 4096);
    const { m } = setup(server, { concurrency: 3 });
    m.add([
      { file: makeFile(1, "a"), parentId: "9", dirs: ["Photos", "2024"] },
      { file: makeFile(1, "b"), parentId: "9", dirs: ["Photos", "2024"] },
      { file: makeFile(1, "c"), parentId: "9", dirs: ["Photos"] },
    ]);
    await settle(m);
    expect(m.getSnapshot().every((v) => v.state === "done")).toBe(true);
    expect(server.dirs).toEqual([
      { parentId: "9", name: "Photos" },
      { parentId: "9/Photos", name: "2024" },
    ]);
    expect(server.creates.map((c) => c.parent_id).sort()).toEqual(["9/Photos", "9/Photos/2024", "9/Photos/2024"]);
  });

  it("fails a create that the server rejects and allows retrying under another name", async () => {
    const server = new FakeServer(8, 8);
    const { m } = setup(server);
    server.createFaults.push(() => new ApiError(409, "name_conflict", "exists"));
    m.add([{ file: makeFile(8, "report.pdf"), parentId: "0" }]);
    await settle(m);
    const v = m.getSnapshot()[0]!;
    expect(v).toMatchObject({ state: "error", error: "name_conflict" });
    m.retryAs(v.key, "report (2).pdf");
    await settle(m);
    expect(m.getSnapshot()[0]).toMatchObject({ state: "done", name: "report (2).pdf" });
  });
});
