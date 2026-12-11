import { describe, expect, it } from "vitest";
import { decodeText, looksBinary, parseDelimited, prettyJson, sniffDelimiter } from "./text";

describe("decodeText", () => {
  it("reads UTF-8 and falls back to windows-1254 for legacy Turkish files", () => {
    expect(decodeText(new TextEncoder().encode("﻿şğİ"))).toBe("şğİ");
    // "Işık" saved as windows-1254.
    expect(decodeText(new Uint8Array([0x49, 0xfe, 0xfd, 0x6b]))).toBe("Işık");
  });

  it("does not mistake a character cut at the preview limit for a legacy file", () => {
    const whole = new TextEncoder().encode("çay €");
    expect(decodeText(whole.subarray(0, whole.length - 1), true)).toBe("çay ");
  });

  it("spots binary data but not UTF-16", () => {
    expect(looksBinary(new Uint8Array([0x47, 0x40, 0x00, 0x10]))).toBe(true);
    expect(looksBinary(new Uint8Array([0xff, 0xfe, 0x61, 0x00]))).toBe(false);
  });
});

describe("prettyJson", () => {
  it("indents without rewriting any value", () => {
    expect(prettyJson('{"id":12345678901234567890,"x":1.50,"s":"a, {b}: \\"c\\"","e":[],"o":{}}')).toBe(
      '{\n  "id": 12345678901234567890,\n  "x": 1.50,\n  "s": "a, {b}: \\"c\\"",\n  "e": [],\n  "o": {}\n}',
    );
  });

  it("keeps a string as long as the whole preview in one piece", () => {
    const long = "a\\n".repeat(700_000);
    expect(prettyJson(`["${long}"]`)).toBe(`[\n  "${long}"\n]`);
  });

  it("returns null for invalid or absurdly nested input", () => {
    expect(prettyJson("{oops")).toBeNull();
    expect(prettyJson("[".repeat(5000) + "]".repeat(5000))).toBeNull();
  });
});

describe("delimited files", () => {
  it("follows RFC 4180 quoting", () => {
    expect(parseDelimited('a,b,c\r\n"x,y","say ""hi""","two\nlines"\r\n1,,\r\n', ",")).toEqual({
      rows: [["a", "b", "c"], ["x,y", 'say "hi"', "two\nlines"], ["1", "", ""]],
      clipped: false,
    });
  });

  it("clips very large tables", () => {
    const table = parseDelimited("a\n".repeat(5000), ",", 10);
    expect(table.rows).toHaveLength(10);
    expect(table.clipped).toBe(true);
    expect(parseDelimited("a,b,c", ",", 10, 2)).toEqual({ rows: [["a", "b"]], clipped: true });
  });

  it("detects semicolon exports without being fooled by quoted commas", () => {
    expect(sniffDelimiter('"Ad, soyad";Not;Ort\n')).toBe(";");
    expect(sniffDelimiter("a,b,c\n")).toBe(",");
    expect(sniffDelimiter("a\tb\n")).toBe("\t");
  });
});
