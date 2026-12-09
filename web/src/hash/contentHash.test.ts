import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";
import { contentHashFromSegments, segmentDigests } from "./contentHash";

// Shared with the Go implementation (internal/contenthash); the browser hash
// must reproduce it byte for byte or dedup silently never matches.
const vectorsPath = fileURLToPath(new URL("../../../internal/contenthash/testdata/vectors.json", import.meta.url));
const vectors = JSON.parse(readFileSync(vectorsPath, "utf8")) as { size: number; segments: string[]; sum: string }[];

function patternRead(start: number, end: number): Promise<Uint8Array> {
  const out = new Uint8Array(end - start);
  for (let i = 0; i < out.length; i++) out[i] = (start + i) % 251;
  return Promise.resolve(out);
}

describe("content hash", () => {
  it("has vectors to check", () => {
    expect(vectors.length).toBeGreaterThan(0);
  });

  it.each(vectors)("matches the Go vector for size $size", async ({ size, segments, sum }) => {
    const got = await segmentDigests(size, patternRead);
    expect(got).toEqual(segments);
    expect(await contentHashFromSegments(got)).toBe(sum);
  });
});
