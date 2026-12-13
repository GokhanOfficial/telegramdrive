import { describe, expect, it } from "vitest";
import {
  bytesToMib,
  clearFilterParams,
  hasActiveFilters,
  mibToBytes,
  parseSearchParams,
  patchSearchParams,
  toApiSearchParams,
} from "./searchFilters";

const p = (s: string) => new URLSearchParams(s);

describe("parseSearchParams", () => {
  it("reads valid filters and drops invalid ones", () => {
    const s = parseSearchParams(
      p("q=%20inv%20&kind=video&ext=.PDF&min_size=10&max_size=-5&after=2024-01-02&before=garbage&sort=size&dir=up"),
    );
    expect(s).toEqual({ q: "inv", kind: "video", ext: "pdf", min_size: 10, after: "2024-01-02", sort: "size" });
  });
  it("rejects unknown kinds and sorts", () => {
    expect(parseSearchParams(p("kind=exe&sort=color"))).toEqual({});
  });
  it("drops impossible calendar dates and malformed RFC3339 timestamps", () => {
    expect(parseSearchParams(p("after=2026-13-45&before=2026-02-30"))).toEqual({});
    expect(parseSearchParams(p("after=2026-01-02Tgarbage&before=2026-02-29T10:00:00Z"))).toEqual({});
    expect(parseSearchParams(p("after=2024-02-29&before=2026-01-02T10:00:00Z"))).toEqual({
      after: "2024-02-29",
      before: "2026-01-02T10:00:00Z",
    });
  });
});

describe("toApiSearchParams", () => {
  it("converts date-only bounds to local-day RFC3339 timestamps and preserves full timestamps", () => {
    const out = toApiSearchParams({ after: "2026-01-02", before: "2026-01-02" });
    expect(out.after).toBe(new Date(2026, 0, 2, 0, 0, 0, 0).toISOString());
    expect(out.before).toBe(new Date(2026, 0, 2, 23, 59, 59, 999).toISOString());
    const exact = toApiSearchParams({ after: "2026-01-02T10:00:00Z", before: "2026-01-02T12:00:00+03:00" });
    expect(exact.after).toBe("2026-01-02T10:00:00Z");
    expect(exact.before).toBe("2026-01-02T12:00:00+03:00");
  });
});

describe("hasActiveFilters", () => {
  it("ignores q, sort and dir", () => {
    expect(hasActiveFilters(parseSearchParams(p("q=a&sort=name&dir=desc")))).toBe(false);
    expect(hasActiveFilters(parseSearchParams(p("ext=md")))).toBe(true);
    expect(hasActiveFilters(parseSearchParams(p("min_size=0")))).toBe(true);
  });
});

describe("patchSearchParams", () => {
  it("sets, removes and preserves unrelated params", () => {
    const next = patchSearchParams(p("q=a&kind=photo&x=1"), { kind: undefined, ext: "md" });
    expect(next.get("q")).toBe("a");
    expect(next.get("x")).toBe("1");
    expect(next.has("kind")).toBe(false);
    expect(next.get("ext")).toBe("md");
  });
  it("omits dir when it equals the server default for the sort", () => {
    expect(patchSearchParams(p("sort=name"), { dir: "asc" }).has("dir")).toBe(false);
    expect(patchSearchParams(p("sort=name"), { dir: "desc" }).get("dir")).toBe("desc");
    expect(patchSearchParams(p("q=a"), { dir: "desc" }).has("dir")).toBe(false);
  });
  it("resets dir when the sort key changes", () => {
    const next = patchSearchParams(p("sort=size&dir=asc"), { sort: "name", dir: undefined });
    expect(next.get("sort")).toBe("name");
    expect(next.has("dir")).toBe(false);
  });
});

describe("clearFilterParams", () => {
  it("keeps q and sort but drops filters", () => {
    const next = clearFilterParams(p("q=a&kind=audio&ext=mp3&min_size=1&sort=name&dir=desc"));
    expect(next.toString()).toBe("q=a&sort=name&dir=desc");
  });
});

describe("size conversion", () => {
  it("round-trips MiB and bytes", () => {
    expect(mibToBytes("1.5")).toBe(1572864);
    expect(bytesToMib(1572864)).toBe("1.5");
    expect(mibToBytes("")).toBeUndefined();
    expect(mibToBytes("-1")).toBeUndefined();
    expect(bytesToMib(undefined)).toBe("");
  });
});

describe("organisation flags", () => {
  it("parses true/1 and drops everything else", () => {
    expect(parseSearchParams(p("starred=true&archived=1&include_hidden=true"))).toEqual({
      starred: true,
      archived: true,
      include_hidden: true,
    });
    expect(parseSearchParams(p("starred=false&archived=yes&include_hidden="))).toEqual({});
  });

  it("starred and archived are active filters, include_hidden alone is not", () => {
    expect(hasActiveFilters({ starred: true })).toBe(true);
    expect(hasActiveFilters({ archived: true })).toBe(true);
    expect(hasActiveFilters({ include_hidden: true })).toBe(false);
  });

  it("patches booleans in and out of the URL and clears them", () => {
    const on = patchSearchParams(p("q=a"), { starred: true, include_hidden: true });
    expect(on.get("starred")).toBe("true");
    expect(on.get("include_hidden")).toBe("true");
    const off = patchSearchParams(on, { starred: undefined });
    expect(off.has("starred")).toBe(false);
    const cleared = clearFilterParams(on);
    expect(cleared.toString()).toBe("q=a");
  });
});
