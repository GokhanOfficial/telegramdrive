import { describe, expect, it } from "vitest";
import { applyFormat, noteFileName, utf8Length, type FormatAction } from "./markdownFormat";

/** Marks the selection with ⟦ ⟧ so the expectations read like the editor. */
function run(action: FormatAction, marked: string): string {
  const start = marked.indexOf("⟦");
  const end = marked.indexOf("⟧") - 1;
  const value = marked.replace("⟦", "").replace("⟧", "");
  const out = applyFormat(action, value, start, end);
  return out.value.slice(0, out.start) + "⟦" + out.value.slice(out.start, out.end) + "⟧" + out.value.slice(out.end);
}

describe("inline formatting", () => {
  it("wraps the selection and keeps it selected", () => {
    expect(run("bold", "a ⟦word⟧ b")).toBe("a **⟦word⟧** b");
    expect(run("italic", "a ⟦word⟧ b")).toBe("a *⟦word⟧* b");
    expect(run("code", "a ⟦word⟧ b")).toBe("a `⟦word⟧` b");
  });

  it("puts the caret between the markers when nothing is selected", () => {
    expect(run("bold", "a ⟦⟧b")).toBe("a **⟦⟧**b");
  });

  it("toggles off markers around or inside the selection", () => {
    expect(run("bold", "a **⟦word⟧** b")).toBe("a ⟦word⟧ b");
    expect(run("bold", "a ⟦**word**⟧ b")).toBe("a ⟦word⟧ b");
  });

  it("tells italic from bold", () => {
    expect(run("italic", "**⟦word⟧**")).toBe("***⟦word⟧***");
    expect(run("italic", "***⟦word⟧***")).toBe("**⟦word⟧**");
    expect(run("bold", "***⟦word⟧***")).toBe("*⟦word⟧*");
  });

  it("fences a multi-line selection as a code block and unfences it again", () => {
    const fenced = run("code", "⟦a\nb⟧");
    expect(fenced).toBe("⟦```\na\nb\n```⟧");
    expect(run("code", fenced)).toBe("⟦a\nb⟧");
  });

  it("builds a link around the selection and selects the address", () => {
    expect(run("link", "see ⟦docs⟧!")).toBe("see [docs](⟦url⟧)!");
    expect(run("link", "see ⟦⟧!")).toBe("see [⟦text⟧](url)!");
  });
});

describe("line formatting", () => {
  it("toggles a heading on the caret's line and replaces other levels", () => {
    expect(run("heading", "one\ntw⟦⟧o")).toBe("one\n## tw⟦⟧o");
    expect(run("heading", "# ⟦T⟧itle")).toBe("⟦## Title⟧");
    expect(run("heading", "## ⟦T⟧itle")).toBe("⟦Title⟧");
  });

  it("prefixes every selected line, skipping blank ones", () => {
    expect(run("bullet", "⟦a\n\nb⟧")).toBe("⟦- a\n\n- b⟧");
    expect(run("quote", "x\n⟦a\nb⟧\ny")).toBe("x\n⟦> a\n> b⟧\ny");
  });

  it("removes the prefix when every line already has it", () => {
    expect(run("bullet", "⟦- a\n- b⟧")).toBe("⟦a\nb⟧");
    expect(run("bullet", "⟦- a\nb⟧")).toBe("⟦- a\n- b⟧");
  });

  it("numbers lines in order and renumbers on toggle", () => {
    expect(run("numbered", "⟦a\n\nb\nc⟧")).toBe("⟦1. a\n\n2. b\n3. c⟧");
    expect(run("numbered", "⟦1. a\n2. b⟧")).toBe("⟦a\nb⟧");
  });

  it("does not pull in the line after a selection that ends on a line break", () => {
    const value = "a\nb\nc";
    expect(applyFormat("bullet", value, 0, 4).value).toBe("- a\n- b\nc");
  });

  it("can format an empty line", () => {
    expect(applyFormat("bullet", "", 0, 0)).toEqual({ value: "- ", start: 2, end: 2 });
  });
});

describe("helpers", () => {
  it("names notes with a text extension", () => {
    expect(noteFileName("ideas")).toBe("ideas.md");
    expect(noteFileName(" ideas ")).toBe("ideas.md");
    expect(noteFileName("todo.TXT")).toBe("todo.TXT");
    expect(noteFileName("a.markdown")).toBe("a.markdown");
    expect(noteFileName("v1.2")).toBe("v1.2.md");
  });

  it("counts UTF-8 bytes like the server does", () => {
    for (const s of ["", "abc", "Işık ğüşöç", "日本語", "😀 emoji"]) expect(utf8Length(s)).toBe(new TextEncoder().encode(s).length);
  });
});
