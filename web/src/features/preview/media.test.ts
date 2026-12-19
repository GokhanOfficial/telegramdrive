import { describe, expect, it } from "vitest";
import type { DriveNode } from "@/api/types";
import { findSubtitles, mediaKind, previewUrl, textFlavor } from "./media";
import { sanitizeVtt, subtitleEncoding } from "./playback";

const file = (name: string, mime = "application/octet-stream", extra: Partial<DriveNode> = {}): DriveNode => ({
  id: name,
  uid: name,
  parent_id: "1",
  name,
  kind: "file",
  size: 10,
  mime,
  encrypted: false,
  status: "stored",
  part_count: 1,
  created_at: "2026-12-01T00:00:00Z",
  modified_at: "2026-12-01T00:00:00Z",
  has_subdirs: false,
  ...extra,
});

describe("mediaKind", () => {
  it.each(["a.jpg", "a.JPEG", "a.png", "a.gif", "a.webp", "a.avif", "a.bmp"])("%s is a photo", (name) => {
    expect(mediaKind(file(name))).toBe("photo");
  });

  it.each(["a.mp4", "a.m4v", "a.webm", "a.MOV", "a.ogv", "a.mkv"])("%s is a video", (name) => {
    expect(mediaKind(file(name))).toBe("video");
  });

  it("falls back to the MIME type for files without a telling extension", () => {
    expect(mediaKind(file("scan", "image/jpeg"))).toBe("photo");
    expect(mediaKind(file("clip.bin", "video/mp4; codecs=avc1"))).toBe("video");
  });

  it("keeps formats the browser or server can't show inline as downloads", () => {
    for (const n of [
      file("a.heic", "image/heic"),
      file("a.tiff", "image/tiff"),
      file("a.cr2", "image/jpeg"),
      file("a.svg", "image/svg+xml"),
      file("logo", "image/svg+xml"),
      file("a.avi", "video/x-msvideo"),
      file("a.rtf", "text/rtf"),
      file("a.wma", "audio/x-ms-wma"),
      file(".bashrc"),
      file("a.rar", "application/vnd.rar"),
      file("a.7z", "application/x-7z-compressed"),
      file("a.tar.gz", "application/gzip"),
      file("a.tar"),
      file(".jpg"),
      file("photos.jpg", "", { kind: "dir" }),
    ]) {
      expect(mediaKind(n), n.name).toBeNull();
    }
  });

  it.each(["a.mp3", "a.M4A", "a.ogg", "a.oga", "a.wav", "a.flac", "a.opus", "a.aac"])("%s is audio", (name) => {
    expect(mediaKind(file(name))).toBe("audio");
  });

  it.each([
    "a.txt", "a.md", "a.markdown", "a.json", "a.yaml", "a.yml", "a.toml", "a.ini", "a.conf", "a.cfg", "a.log",
    "a.csv", "a.tsv", "a.srt", "a.vtt", "a.nfo", "a.xml", "a.sql", "a.sh", "a.bash", "a.zsh", "a.py", "a.go",
    "a.ts", "a.tsx", "a.js", "a.jsx", "a.mjs", "a.cjs", "a.css", "a.scss", "a.html", "a.htm", "a.rs", "a.c",
    "a.h", "a.cpp", "a.hpp", "a.java", "a.kt", "a.rb", "a.php", "prod.env", ".env", ".env.local", ".gitignore",
  ])("%s is text", (name) => {
    expect(mediaKind(file(name))).toBe("text");
  });

  it("recognises PDF, audio and text by MIME type too", () => {
    expect(mediaKind(file("Book.PDF"))).toBe("pdf");
    expect(mediaKind(file("scan", "application/pdf"))).toBe("pdf");
    expect(mediaKind(file("voice", "audio/mpeg"))).toBe("audio");
    expect(mediaKind(file("README", "text/plain; charset=utf-8"))).toBe("text");
    expect(mediaKind(file("data", "application/json"))).toBe("text");
    // TypeScript sources are often typed as MPEG transport streams.
    expect(mediaKind(file("main.ts", "video/mp2t"))).toBe("text");
  });

  it("keeps a transport-stream-sized .ts as a download instead of opening it as text", () => {
    expect(mediaKind(file("main.ts", "video/mp2t", { size: 4 * 1024 * 1024 }))).toBe("text");
    expect(mediaKind(file("lecture.TS", "video/mp2t", { size: 646_871_340 }))).toBeNull();
  });

  it("lists ZIP archives by extension or MIME type", () => {
    expect(mediaKind(file("a.zip"))).toBe("archive");
    expect(mediaKind(file("B.ZIP", "application/x-zip-compressed"))).toBe("archive");
    expect(mediaKind(file("bundle", "application/zip"))).toBe("archive");
    expect(mediaKind(file("bundle", "application/x-zip-compressed; charset=binary"))).toBe("archive");
    expect(mediaKind(file("folder.zip", "", { kind: "dir" }))).toBeNull();
  });

  it("picks a reading view per file type", () => {
    const flavors = ["a.md", "a.json", "a.csv", "a.tsv", "a.go", ".env", "a.log", "LICENSE"].map((n) => textFlavor(file(n)));
    expect(flavors).toEqual(["markdown", "json", "table", "table", "code", "code", "plain", "plain"]);
  });

  it("builds the inline content URL", () => {
    expect(previewUrl("42")).toBe("/api/nodes/42/content?inline=1");
  });
});

describe("sidecar subtitles", () => {
  const video = file("Film (2026).mkv");

  it("matches only the exact stem in the same folder, WebVTT first", () => {
    const found = findSubtitles(video, [
      video,
      file("Film (2026).srt"),
      file("Film (2026).vtt"),
      file("Film (2026).en.srt"),
      file("film (2026).srt"),
      file("Film (2026).srt", "", { id: "elsewhere", parent_id: "2" }),
      file("Film (2026).txt"),
    ]);
    expect(found.map((s) => [s.name, s.type])).toEqual([
      ["Film (2026).vtt", "vtt"],
      ["Film (2026).srt", "srt"],
    ]);
  });

  it("strips cue markup and detects legacy Turkish encodings", () => {
    expect(sanitizeVtt("00:01.000 --> 00:02.000\n{\\an8}<i>Selam</i> <font color=\"red\">2 < 3</font>")).toBe(
      "00:01.000 --> 00:02.000\nSelam 2 < 3",
    );
    expect(subtitleEncoding(new TextEncoder().encode("şğ").buffer, "tr")).toBe("utf-8");
    // "ş" as a single windows-1254 byte is not valid UTF-8.
    expect(subtitleEncoding(new Uint8Array([0x61, 0xfe, 0x62]).buffer, "tr")).toBe("windows-1254");
    expect(subtitleEncoding(new Uint8Array([0x61, 0xfe, 0x62]).buffer, "en")).toBe("windows-1252");
  });
});
