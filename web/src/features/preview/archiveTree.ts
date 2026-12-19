import type { ArchiveEntry } from "@/api/types";
import { mediaKind, textFlavor, type TextFlavor } from "./media";

/** Quick preview limits: bigger members are downloaded instead. */
export const ENTRY_TEXT_LIMIT = 512 * 1024;
export const ENTRY_IMAGE_LIMIT = 5 * 1024 * 1024;

export interface ArchiveFolder {
  /** "" for the archive root, otherwise "a/b" (no leading or trailing slash). */
  path: string;
  name: string;
  folders: Map<string, ArchiveFolder>;
  files: ArchiveEntry[];
  /** Set when the ZIP lists the directory itself. */
  entry?: ArchiveEntry;
  /** Uncompressed bytes of every file below. */
  size: number;
  compressedSize: number;
  /** Files (not directories) below. */
  fileCount: number;
}

export interface ArchiveItem {
  kind: "dir" | "file";
  name: string;
  path: string;
  /** Uncompressed bytes; for a folder, everything below it. */
  size: number;
  compressedSize: number;
  /** Files inside a folder; 1 for a file. */
  fileCount: number;
  modifiedAt: string | null;
  entry?: ArchiveEntry;
}

/** Splits a stored path into clean segments: no empty or "." parts, "\" read as "/". */
export function pathSegments(path: string): string[] {
  return path.split(/[\\/]+/).filter((s) => s !== "" && s !== ".");
}

export const joinPath = (segments: readonly string[]): string => segments.join("/");

function newFolder(path: string, name: string): ArchiveFolder {
  return { path, name, folders: new Map(), files: [], size: 0, compressedSize: 0, fileCount: 0 };
}

/**
 * Builds the folder tree. ZIPs often list only files (`a/b/c.txt`), so the
 * parent folders `a` and `a/b` are created as needed.
 */
export function buildArchiveTree(entries: readonly ArchiveEntry[]): ArchiveFolder {
  const root = newFolder("", "");
  const ensure = (segments: readonly string[]): ArchiveFolder => {
    let at = root;
    segments.forEach((name, i) => {
      let next = at.folders.get(name);
      if (!next) {
        next = newFolder(joinPath(segments.slice(0, i + 1)), name);
        at.folders.set(name, next);
      }
      at = next;
    });
    return at;
  };
  for (const e of entries) {
    const segments = pathSegments(e.path);
    if (segments.length === 0) continue;
    if (e.dir) ensure(segments).entry = e;
    else ensure(segments.slice(0, -1)).files.push(e);
  }
  const total = (f: ArchiveFolder) => {
    f.size = f.compressedSize = f.fileCount = 0;
    for (const e of f.files) {
      f.size += e.size;
      f.compressedSize += e.compressed_size;
      f.fileCount++;
    }
    for (const child of f.folders.values()) {
      total(child);
      f.size += child.size;
      f.compressedSize += child.compressedSize;
      f.fileCount += child.fileCount;
    }
  };
  total(root);
  return root;
}

/** The folder at `path` ("" is the root), or null when the archive has none. */
export function findFolder(root: ArchiveFolder, path: string): ArchiveFolder | null {
  let at = root;
  for (const name of pathSegments(path)) {
    const next = at.folders.get(name);
    if (!next) return null;
    at = next;
  }
  return at;
}

const byName = (a: { name: string }, b: { name: string }) =>
  a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" }) || (a.name < b.name ? -1 : a.name > b.name ? 1 : 0);

/** What a folder holds: sub-folders first, then files, each sorted by name. */
export function listFolder(root: ArchiveFolder, path: string): ArchiveItem[] {
  const folder = findFolder(root, path);
  if (!folder) return [];
  const dirs: ArchiveItem[] = [...folder.folders.values()].sort(byName).map((f) => ({
    kind: "dir",
    name: f.name,
    path: f.path,
    size: f.size,
    compressedSize: f.compressedSize,
    fileCount: f.fileCount,
    modifiedAt: f.entry?.modified_at ?? null,
    entry: f.entry,
  }));
  const files: ArchiveItem[] = [...folder.files].sort(byName).map((e) => fileItem(e));
  return [...dirs, ...files];
}

export function fileItem(e: ArchiveEntry): ArchiveItem {
  return {
    kind: "file",
    name: e.name,
    path: joinPath(pathSegments(e.path)),
    size: e.size,
    compressedSize: e.compressed_size,
    fileCount: 1,
    modifiedAt: e.modified_at,
    entry: e,
  };
}

/**
 * Files anywhere in the archive whose full path contains `query`
 * (case-insensitive), by path. An empty query matches nothing.
 */
export function searchArchive(entries: readonly ArchiveEntry[], query: string): ArchiveEntry[] {
  const needle = query.trim().toLowerCase();
  if (!needle) return [];
  return entries
    .filter((e) => !e.dir && joinPath(pathSegments(e.path)).toLowerCase().includes(needle))
    .sort((a, b) => byName({ name: a.path }, { name: b.path }));
}

/** Breadcrumb trail for a folder path, without the root. */
export function crumbs(path: string): { name: string; path: string }[] {
  const segments = pathSegments(path);
  return segments.map((name, i) => ({ name, path: joinPath(segments.slice(0, i + 1)) }));
}

/** The folder part of a file path ("" at the root). */
export function parentPath(path: string): string {
  return joinPath(pathSegments(path).slice(0, -1));
}

/** Compressed size as a share saved, in whole percent; 0 when nothing was saved. */
export function savedPercent(uncompressed: number, compressed: number): number {
  if (uncompressed <= 0 || compressed <= 0 || compressed >= uncompressed) return 0;
  return Math.round((1 - compressed / uncompressed) * 100);
}

export type EntryPreview = { kind: "image" } | { kind: "text"; flavor: TextFlavor };

/**
 * How a member can be read in place: small text or images only. Encrypted
 * members and anything else are downloads.
 */
export function entryPreview(e: ArchiveEntry): EntryPreview | null {
  if (e.dir || e.encrypted) return null;
  const node = { kind: "file" as const, name: e.name, mime: "", size: e.size };
  const kind = mediaKind(node);
  if (kind === "photo" && e.size <= ENTRY_IMAGE_LIMIT) return { kind: "image" };
  if (kind === "text" && e.size <= ENTRY_TEXT_LIMIT) return { kind: "text", flavor: textFlavor(node) };
  return null;
}
