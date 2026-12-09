import type { AddEntry, FileLike } from "./manager";

// Turns a drop or a folder picker into upload entries with their folder path,
// so a dropped folder recreates its tree (folders use mkdir exist_ok).

type FsEntry = {
  isFile: boolean;
  isDirectory: boolean;
  name: string;
  file?: (ok: (f: File) => void, err: (e: unknown) => void) => void;
  createReader?: () => { readEntries: (ok: (e: FsEntry[]) => void, err: (e: unknown) => void) => void };
};

function readAll(entry: FsEntry): Promise<FsEntry[]> {
  const reader = entry.createReader!();
  const out: FsEntry[] = [];
  return new Promise((resolve, reject) => {
    // readEntries returns batches (100 in Chrome) until it yields an empty one.
    const next = () =>
      reader.readEntries((batch) => {
        if (batch.length === 0) return resolve(out);
        out.push(...batch);
        next();
      }, reject);
    next();
  });
}

async function walk(entry: FsEntry, dirs: string[], parentId: string, out: AddEntry[]): Promise<void> {
  if (entry.isFile && entry.file) {
    const file = await new Promise<File>((ok, err) => entry.file!(ok, err));
    out.push({ file, parentId, dirs });
  } else if (entry.isDirectory) {
    for (const child of await readAll(entry)) await walk(child, [...dirs, entry.name], parentId, out);
  }
}

/** Reads files (and folders, recursively) from a drop. */
export async function entriesFromDrop(dt: DataTransfer, parentId: string): Promise<AddEntry[]> {
  const out: AddEntry[] = [];
  const roots: FsEntry[] = [];
  const loose: File[] = [];
  for (const item of Array.from(dt.items)) {
    if (item.kind !== "file") continue;
    const entry = (item as DataTransferItem & { webkitGetAsEntry?: () => FsEntry | null }).webkitGetAsEntry?.();
    if (entry) roots.push(entry);
    else {
      const f = item.getAsFile();
      if (f) loose.push(f);
    }
  }
  for (const r of roots) await walk(r, [], parentId, out);
  for (const f of loose) out.push({ file: f, parentId });
  return out;
}

/** Entries from <input type=file webkitdirectory> (paths in webkitRelativePath). */
export function entriesFromInput(files: FileList | File[], parentId: string): AddEntry[] {
  return Array.from(files).map((file) => {
    const rel = (file as File & { webkitRelativePath?: string }).webkitRelativePath ?? "";
    const parts = rel.split("/").filter(Boolean);
    return { file: file as FileLike, parentId, dirs: parts.length > 1 ? parts.slice(0, -1) : [] };
  });
}

export function hasFiles(dt: DataTransfer | null): boolean {
  return !!dt && Array.from(dt.types).includes("Files");
}
