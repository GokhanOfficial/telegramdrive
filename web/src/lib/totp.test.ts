import { describe, expect, it } from "vitest";
import { base32, newTotpSecret, otpauthUri } from "./totp";

const enc = (s: string) => base32(new TextEncoder().encode(s));

describe("base32", () => {
  it("matches the RFC 4648 test vectors without padding", () => {
    expect(enc("")).toBe("");
    expect(enc("f")).toBe("MY");
    expect(enc("fo")).toBe("MZXQ");
    expect(enc("foo")).toBe("MZXW6");
    expect(enc("foob")).toBe("MZXW6YQ");
    expect(enc("fooba")).toBe("MZXW6YTB");
    expect(enc("foobar")).toBe("MZXW6YTBOI");
  });

  it("encodes 20 random bytes as 32 characters the server can decode", () => {
    const s = newTotpSecret();
    expect(s).toMatch(/^[A-Z2-7]{32}$/);
  });
});

describe("otpauthUri", () => {
  it("escapes the label and carries the server's TOTP parameters", () => {
    const uri = otpauthUri("ABC", "ali veli", "TelegramDrive");
    expect(uri.startsWith("otpauth://totp/TelegramDrive%3Aali%20veli?")).toBe(true);
    const q = new URLSearchParams(uri.split("?")[1]);
    expect(Object.fromEntries(q)).toEqual({ secret: "ABC", issuer: "TelegramDrive", algorithm: "SHA1", digits: "6", period: "30" });
  });
});
