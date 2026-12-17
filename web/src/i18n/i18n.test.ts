/// <reference types="node" />
import { readFileSync, readdirSync, statSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";
import { en } from "./en";
import { tr } from "./tr";

type Tree = { [k: string]: string | Tree };

function flatten(tree: Tree, prefix = ""): Map<string, string> {
  const out = new Map<string, string>();
  for (const [k, v] of Object.entries(tree)) {
    const key = prefix ? `${prefix}.${k}` : k;
    if (typeof v === "string") out.set(key, v);
    else for (const [kk, vv] of flatten(v, key)) out.set(kk, vv);
  }
  return out;
}

const placeholders = (s: string) => [...s.matchAll(/\{\{(\w+)\}\}/g)].map((m) => m[1]).sort();
const EN = flatten(en);
const TR = flatten(tr as Tree);

describe("locales", () => {
  it("have the same keys", () => {
    expect([...TR.keys()].sort()).toEqual([...EN.keys()].sort());
  });

  it("use the same interpolation placeholders", () => {
    const mismatched = [...EN].filter(([k, v]) => placeholders(v).join() !== placeholders(TR.get(k) ?? "").join()).map(([k]) => k);
    expect(mismatched).toEqual([]);
  });

  it("have no empty strings", () => {
    expect([...EN, ...TR].filter(([, v]) => !v.trim()).map(([k]) => k)).toEqual([]);
  });

  it("define every literal key the source code references", () => {
    const files: string[] = [];
    const walk = (dir: string) => {
      for (const name of readdirSync(dir)) {
        const p = join(dir, name);
        if (statSync(p).isDirectory()) walk(p);
        else if (/\.tsx?$/.test(name) && !/\.test\.tsx?$/.test(name) && !p.includes("/i18n/")) files.push(p);
      }
    };
    walk(join(__dirname, ".."));
    const namespaces = Object.keys(en).join("|");
    const re = new RegExp(`["'\`]((?:${namespaces})\\.[A-Za-z0-9_.]+)["'\`]`, "g");
    const missing = new Set<string>();
    for (const f of files) {
      for (const m of readFileSync(f, "utf8").matchAll(re)) {
        const key = m[1]!;
        if (!EN.has(key) && !EN.has(`${key}_one`) && !EN.has(`${key}_other`)) missing.add(key);
      }
    }
    expect([...missing]).toEqual([]);
  });

  it("cover the server's error codes used in the API package", () => {
    const codes = new Set<string>();
    const dir = join(__dirname, "../../../internal/api");
    for (const name of readdirSync(dir).filter((n) => n.endsWith(".go") && !n.endsWith("_test.go"))) {
      const src = readFileSync(join(dir, name), "utf8");
      for (const m of src.matchAll(/problem\(w, http\.Status\w+, "([a-z_]+)"/g)) codes.add(m[1]!);
      for (const m of src.matchAll(/return result, "(invalid_[a-z_]+)"/g)) codes.add(m[1]!);
    }
    expect(codes.size).toBeGreaterThan(20);
    expect([...codes].filter((c) => !EN.has(`errors.${c}`))).toEqual([]);
  });
});
