import { describe, expect, it } from "vitest";
import type { ArchiveEntry } from "@/api/types";
import {
  buildArchiveTree,
  crumbs,
  entryPreview,
  findFolder,
  listFolder,
  parentPath,
  savedPercent,
  searchArchive,
} from "./archiveTree";

let next = 0;
const entry = (path: string, extra: Partial<ArchiveEntry> = {}): ArchiveEntry => ({
  index: next++,
  path,
  name: path.split("/").filter(Boolean).pop() ?? path,
  dir: path.endsWith("/"),
  size: 100,
  compressed_size: 40,
  modified_at: "2026-12-01T10:00:00Z",
  method: "deflate",
  encrypted: false,
  ...extra,
});

describe("buildArchiveTree", () => {
  it("synthesizes parent folders a ZIP never listed", () => {
    const root = buildArchiveTree([entry("a/b/c.txt"), entry("top.txt")]);
    expect([...root.folders.keys()]).toEqual(["a"]);
    expect(findFolder(root, "a")!.folders.has("b")).toBe(true);
    expect(findFolder(root, "a/b")!.files.map((f) => f.name)).toEqual(["c.txt"]);
    expect(findFolder(root, "a/b/c.txt")).toBeNull();
    expect(findFolder(root, "nope")).toBeNull();
  });

  it("keeps explicit directory entries and their timestamps, and empty folders", () => {
    const root = buildArchiveTree([entry("docs/", { size: 0, compressed_size: 0, modified_at: "2026-01-02T00:00:00Z" }), entry("empty/")]);
    expect(listFolder(root, "").map((i) => [i.kind, i.name, i.fileCount, i.modifiedAt])).toEqual([
      ["dir", "docs", 0, "2026-01-02T00:00:00Z"],
      ["dir", "empty", 0, "2026-12-01T10:00:00Z"],
    ]);
  });

  it("aggregates size, packed size and file count through nested folders", () => {
    const root = buildArchiveTree([
      entry("a/x.bin", { size: 1000, compressed_size: 600 }),
      entry("a/b/y.bin", { size: 500, compressed_size: 100 }),
      entry("a/b/c/z.bin", { size: 20, compressed_size: 10 }),
      entry("a/b/c/", { size: 0, compressed_size: 0 }),
      entry("r.bin", { size: 7, compressed_size: 7 }),
    ]);
    const a = listFolder(root, "").find((i) => i.name === "a")!;
    expect(a).toMatchObject({ size: 1520, compressedSize: 710, fileCount: 3 });
    expect(listFolder(root, "a/b").find((i) => i.name === "c")).toMatchObject({ size: 20, fileCount: 1 });
    expect(root).toMatchObject({ size: 1527, fileCount: 4 });
  });

  it("lists folders before files and sorts each naturally, ignoring case", () => {
    const root = buildArchiveTree([
      entry("b.txt"),
      entry("File10.txt"),
      entry("file2.txt"),
      entry("Zeta/x"),
      entry("alpha/x"),
      entry("a.txt"),
    ]);
    expect(listFolder(root, "").map((i) => i.name)).toEqual(["alpha", "Zeta", "a.txt", "b.txt", "file2.txt", "File10.txt"]);
    expect(listFolder(root, "missing")).toEqual([]);
  });

  it("copes with odd paths: leading ./ and /, doubled and backslash separators, empty paths", () => {
    const root = buildArchiveTree([entry("./a//b.txt"), entry("/c.txt"), entry("d\\e.txt", { name: "e.txt" }), entry(""), entry("/")]);
    expect(listFolder(root, "").map((i) => i.path)).toEqual(["a", "d", "c.txt"]);
    expect(listFolder(root, "/a/").map((i) => i.name)).toEqual(["b.txt"]);
    expect(findFolder(root, "d")!.files[0]!.name).toBe("e.txt");
  });

  it("shows a folder and a file that share a name side by side", () => {
    const root = buildArchiveTree([entry("a"), entry("a/b.txt")]);
    expect(listFolder(root, "").map((i) => [i.kind, i.name])).toEqual([
      ["dir", "a"],
      ["file", "a"],
    ]);
  });
});

describe("searchArchive", () => {
  const entries = [entry("src/Main.go"), entry("src/util/helper.GO"), entry("docs/"), entry("docs/readme.md"), entry("README")];

  it("matches the whole path case-insensitively, files only, in path order", () => {
    expect(searchArchive(entries, ".go").map((e) => e.path)).toEqual(["src/Main.go", "src/util/helper.GO"]);
    expect(searchArchive(entries, "UTIL/").map((e) => e.path)).toEqual(["src/util/helper.GO"]);
    expect(searchArchive(entries, "docs").map((e) => e.path)).toEqual(["docs/readme.md"]);
    expect(searchArchive(entries, "readme").map((e) => e.path)).toEqual(["docs/readme.md", "README"]);
  });

  it("ignores surrounding blanks and returns nothing for an empty or unmatched query", () => {
    expect(searchArchive(entries, "  main ").map((e) => e.name)).toEqual(["Main.go"]);
    expect(searchArchive(entries, "   ")).toEqual([]);
    expect(searchArchive(entries, "zzz")).toEqual([]);
  });
});

describe("path helpers", () => {
  it("builds breadcrumbs and parent paths", () => {
    expect(crumbs("")).toEqual([]);
    expect(crumbs("a/b")).toEqual([
      { name: "a", path: "a" },
      { name: "b", path: "a/b" },
    ]);
    expect(parentPath("a/b/c.txt")).toBe("a/b");
    expect(parentPath("c.txt")).toBe("");
  });

  it("reports the share saved by compression", () => {
    expect(savedPercent(1000, 250)).toBe(75);
    expect(savedPercent(1000, 1000)).toBe(0);
    expect(savedPercent(1000, 1200)).toBe(0);
    expect(savedPercent(0, 0)).toBe(0);
    expect(savedPercent(1000, 0)).toBe(0);
  });
});

describe("entryPreview", () => {
  it("offers text up to 512 KiB and images up to 5 MiB", () => {
    expect(entryPreview(entry("a/readme.md", { size: 512 * 1024 }))).toEqual({ kind: "text", flavor: "markdown" });
    expect(entryPreview(entry("main.go"))).toEqual({ kind: "text", flavor: "code" });
    expect(entryPreview(entry("notes.txt"))).toEqual({ kind: "text", flavor: "plain" });
    expect(entryPreview(entry("big.txt", { size: 512 * 1024 + 1 }))).toBeNull();
    expect(entryPreview(entry("p.PNG", { size: 5 * 1024 * 1024 }))).toEqual({ kind: "image" });
    expect(entryPreview(entry("p.png", { size: 5 * 1024 * 1024 + 1 }))).toBeNull();
  });

  it("never previews encrypted members, folders, SVG, or binaries", () => {
    expect(entryPreview(entry("s.txt", { encrypted: true }))).toBeNull();
    expect(entryPreview(entry("dir.txt/"))).toBeNull();
    expect(entryPreview(entry("logo.svg"))).toBeNull();
    expect(entryPreview(entry("app.exe"))).toBeNull();
    expect(entryPreview(entry("movie.mp4"))).toBeNull();
  });
});
