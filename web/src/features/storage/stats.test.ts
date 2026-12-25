import { describe, expect, it } from "vitest";
import type { StorageCategory } from "@/api/types";
import { barFraction, breakdown, normalizeCategories, percent, shares } from "./stats";

const trash0 = { bytes: 0, count: 0 };

describe("normalizeCategories", () => {
  it("returns every kind, largest first, and folds unknown kinds into other", () => {
    const rows = [
      { kind: "videos", bytes: 900, count: 3 },
      { kind: "photos", bytes: 100, count: 10 },
      { kind: "hologram", bytes: 50, count: 1 },
      { kind: "other", bytes: 25, count: 2 },
    ] as unknown as StorageCategory[];
    const out = normalizeCategories(rows);
    expect(out).toHaveLength(7);
    expect(out.map((r) => r.kind).slice(0, 3)).toEqual(["videos", "photos", "other"]);
    expect(out.find((r) => r.kind === "other")).toEqual({ kind: "other", bytes: 75, count: 3 });
    expect(out.find((r) => r.kind === "audio")).toEqual({ kind: "audio", bytes: 0, count: 0 });
  });

  it("copes with a missing list", () => {
    expect(normalizeCategories(undefined).every((r) => r.bytes === 0)).toBe(true);
  });
});

describe("breakdown", () => {
  it("scales segments against the quota and reports what is free", () => {
    const b = breakdown({
      used_bytes: 600,
      quota_bytes: 1000,
      categories: [{ kind: "photos", bytes: 400, count: 4 }, { kind: "videos", bytes: 100, count: 1 }],
      trash: { bytes: 100, count: 2 },
    });
    expect(b.segments.map((s) => [s.key, s.width])).toEqual([["photos", 40], ["videos", 10], ["trash", 10]]);
    expect(b.ratio).toBeCloseTo(0.6);
    expect(b.free).toBe(400);
  });

  it("fills the bar when unlimited, with no free figure", () => {
    const b = breakdown({
      used_bytes: 300,
      quota_bytes: null,
      categories: [{ kind: "documents", bytes: 100, count: 1 }, { kind: "audio", bytes: 200, count: 2 }],
      trash: trash0,
    });
    expect(b.segments.reduce((n, s) => n + s.width, 0)).toBeCloseTo(100);
    expect(b.ratio).toBeNull();
    expect(b.free).toBeNull();
  });

  it("never overflows the bar when the parts exceed the quota", () => {
    const b = breakdown({ used_bytes: 1200, quota_bytes: 1000, categories: [{ kind: "videos", bytes: 1200, count: 1 }], trash: trash0 });
    expect(b.segments[0]!.width).toBeLessThanOrEqual(100);
    expect(b.ratio).toBe(1);
    expect(b.free).toBe(0);
  });

  it("treats a zero quota as full rather than unlimited", () => {
    const b = breakdown({ used_bytes: 500, quota_bytes: 0, categories: [{ kind: "photos", bytes: 500, count: 1 }], trash: trash0 });
    expect(b.ratio).toBe(1);
    expect(b.free).toBe(0);
    expect(b.segments[0]!.width).toBeCloseTo(100);
  });

  it("is empty for an empty drive", () => {
    expect(breakdown({ used_bytes: 0, quota_bytes: null, categories: [], trash: trash0 }).segments).toEqual([]);
  });
});

describe("percent and barFraction", () => {
  it("avoids misleading 0% and 100%", () => {
    expect(percent(1, 10_000)).toBe(1);
    expect(percent(9_999, 10_000)).toBe(99);
    expect(percent(10, 10)).toBe(100);
    expect(percent(0, 10)).toBe(0);
    expect(percent(5, 0)).toBe(0);
  });
  it("keeps tiny non-zero bars visible", () => {
    expect(barFraction(1, 1_000_000)).toBe(0.03);
    expect(barFraction(0, 10)).toBe(0);
    expect(barFraction(10, 10)).toBe(1);
  });
});

describe("shares", () => {
  it("marks tiny parts instead of rounding them up, so the rest stays within 100", () => {
    expect(shares([8000, 1880, 60, 50, 10, 0])).toEqual([80, 18, null, null, null, 0]);
    expect(shares([9_960, 40])).toEqual([99, null]);
  });
  it("adds up to 100 when nothing is tiny", () => {
    expect(shares([1, 1, 1])).toEqual([34, 33, 33]);
    expect(shares([335, 335, 330])).toEqual([34, 33, 33]);
    expect(shares([5])).toEqual([100]);
    expect(shares([29, 71])).toEqual([29, 71]);
    expect(shares([])).toEqual([]);
    expect(shares([0, 0])).toEqual([0, 0]);
  });
});
