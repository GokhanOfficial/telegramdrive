import { describe, expect, it } from "vitest";
import { defaultZipName, isExtractable, withZipExtension } from "./archiveName";

const file = (name: string) => ({ kind: "file", name });

describe("isExtractable", () => {
  it.each(["a.zip", "A.ZIP", "a.rar", "a.part1.rar", "a.part02.rar", "a.r00", "a.r123", "a.7z", "a.7z.001", "a.zip.002", "a.zip.0001", "a.r1000"])(
    "offers extraction for %s",
    (name) => expect(isExtractable(file(name))).toBe(true),
  );

  it.each(["a.z01", "a.tar.gz", "a.001", "a.7zip", "zip", "a.zipx", "notes.txt"])("leaves %s alone", (name) => {
    expect(isExtractable(file(name))).toBe(false);
  });

  it("never offers it for folders", () => {
    expect(isExtractable({ kind: "dir", name: "backup.zip" })).toBe(false);
  });
});

describe("ZIP names", () => {
  it("names a single item after itself and a selection after the folder", () => {
    expect(defaultZipName([file("report.final.pdf")])).toBe("report.final.zip");
    expect(defaultZipName([{ kind: "dir", name: "Photos 2020" }])).toBe("Photos 2020.zip");
    expect(defaultZipName([file("a"), file("b")], "Lectures")).toBe("Lectures.zip");
    expect(defaultZipName([file("a"), file("b")])).toBe("Archive.zip");
  });

  it("adds the extension only when missing", () => {
    expect(withZipExtension(" notes ")).toBe("notes.zip");
    expect(withZipExtension("Notes.ZIP")).toBe("Notes.ZIP");
  });
});
