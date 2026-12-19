import { describe, expect, it } from "vitest";
import { TS_SOURCE_MAX_BYTES, fileKind } from "./fileKind";

const file = (name: string, size?: number) => ({ kind: "file" as const, name, mime: "video/mp2t", size });

describe("fileKind for .ts", () => {
  it("treats source-sized or unsized .ts files as code", () => {
    expect(fileKind(file("main.ts", 1200))).toBe("code");
    expect(fileKind(file("main.ts", TS_SOURCE_MAX_BYTES))).toBe("code");
    expect(fileKind(file("main.ts"))).toBe("code");
  });

  it("treats .ts files too large to be source as video", () => {
    expect(fileKind(file("otokoid.ts", 646_871_340))).toBe("video");
    expect(fileKind(file("CLIP.TS", TS_SOURCE_MAX_BYTES + 1))).toBe("video");
  });

  it("leaves other large code files alone", () => {
    expect(fileKind(file("bundle.tsx", 646_871_340))).toBe("code");
  });
});
