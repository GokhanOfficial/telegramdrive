/** Pure text transforms behind the Markdown editor's toolbar. */

export type FormatAction = "bold" | "italic" | "heading" | "bullet" | "numbered" | "code" | "link" | "quote";

export interface Edit {
  value: string;
  /** New selection, as textarea offsets. */
  start: number;
  end: number;
}

const run = (value: string, from: number, step: 1 | -1, ch: string): number => {
  let n = 0;
  for (let i = from; i >= 0 && i < value.length && value[i] === ch; i += step) n++;
  return n;
};

/**
 * Wraps the selection in `open`/`close`, or removes the markers when the
 * selection already has them (inside or just around it).
 */
function wrap(value: string, start: number, end: number, open: string, close = open): Edit {
  const sel = value.slice(start, end);
  // For `*`, a run of two is bold, not italic: only an odd run is italic.
  const italic = open === "*";
  const marked = (before: number, after: number) => !italic || (before % 2 === 1 && after % 2 === 1);

  if (
    sel.length >= open.length + close.length &&
    sel.startsWith(open) &&
    sel.endsWith(close) &&
    marked(run(sel, 0, 1, "*"), run(sel, sel.length - 1, -1, "*"))
  ) {
    const inner = sel.slice(open.length, sel.length - close.length);
    return { value: value.slice(0, start) + inner + value.slice(end), start, end: start + inner.length };
  }
  if (
    value.slice(start - open.length, start) === open &&
    value.slice(end, end + close.length) === close &&
    start >= open.length &&
    marked(run(value, start - 1, -1, "*"), run(value, end, 1, "*"))
  ) {
    return {
      value: value.slice(0, start - open.length) + sel + value.slice(end + close.length),
      start: start - open.length,
      end: end - open.length,
    };
  }
  return {
    value: value.slice(0, start) + open + sel + close + value.slice(end),
    start: start + open.length,
    end: end + open.length,
  };
}

/** Applies `transform` to every line the selection touches. */
function lines(value: string, start: number, end: number, transform: (lines: string[]) => string[]): Edit {
  const from = value.lastIndexOf("\n", start - 1) + 1;
  // A selection that ends right after a line break doesn't include the next line.
  const stop = end > start && value[end - 1] === "\n" ? end - 1 : end;
  const nl = value.indexOf("\n", stop);
  const to = nl === -1 ? value.length : nl;
  const before = value.slice(from, to);
  const after = transform(before.split("\n")).join("\n");
  const next = value.slice(0, from) + after + value.slice(to);
  if (start === end) {
    const at = Math.min(Math.max(from, start + after.length - before.length), from + after.length);
    return { value: next, start: at, end: at };
  }
  return { value: next, start: from, end: from + after.length };
}

/** Lines that take part: the non-empty ones, or the only line when it is empty. */
const targets = (ls: string[]): number[] => {
  const idx = ls.flatMap((l, i) => (l.trim() ? [i] : []));
  return idx.length ? idx : ls.length === 1 ? [0] : [];
};

function prefixed(value: string, start: number, end: number, test: RegExp, add: string): Edit {
  return lines(value, start, end, (ls) => {
    const at = targets(ls);
    const all = at.length > 0 && at.every((i) => test.test(ls[i]!));
    return ls.map((l, i) => (!at.includes(i) ? l : all ? l.replace(test, "") : test.test(l) ? l : add + l));
  });
}

const HEADING = /^#{1,6}[ \t]+/;
const BULLET = /^[-*+][ \t]+/;
const NUMBER = /^\d+\.[ \t]+/;
const QUOTE = /^>[ \t]?/;

export function applyFormat(action: FormatAction, value: string, start: number, end: number): Edit {
  switch (action) {
    case "bold":
      return wrap(value, start, end, "**");
    case "italic":
      return wrap(value, start, end, "*");
    case "code":
      // A multi-line selection becomes a fenced block, anything else inline code.
      if (value.slice(start, end).includes("\n")) {
        const sel = value.slice(start, end);
        const fenced = /^```\n[\s\S]*\n```$/.test(sel);
        const inner = fenced ? sel.slice(4, sel.length - 4) : sel;
        const out = fenced ? inner : "```\n" + sel.replace(/\n$/, "") + "\n```" + (sel.endsWith("\n") ? "\n" : "");
        return { value: value.slice(0, start) + out + value.slice(end), start, end: start + out.length };
      }
      return wrap(value, start, end, "`");
    case "link": {
      const sel = value.slice(start, end);
      const text = sel || "text";
      const out = `[${text}](url)`;
      const urlAt = start + text.length + 3;
      return {
        value: value.slice(0, start) + out + value.slice(end),
        // Select what is left to fill in: the link text, or the address.
        start: sel ? urlAt : start + 1,
        end: sel ? urlAt + 3 : start + 1 + text.length,
      };
    }
    case "heading":
      return lines(value, start, end, (ls) => {
        const at = targets(ls);
        const all = at.length > 0 && at.every((i) => /^##[ \t]+/.test(ls[i]!) && !/^###/.test(ls[i]!));
        return ls.map((l, i) => (!at.includes(i) ? l : all ? l.replace(HEADING, "") : "## " + l.replace(HEADING, "")));
      });
    case "bullet":
      return prefixed(value, start, end, BULLET, "- ");
    case "quote":
      return prefixed(value, start, end, QUOTE, "> ");
    case "numbered":
      return lines(value, start, end, (ls) => {
        const at = targets(ls);
        const all = at.length > 0 && at.every((i) => NUMBER.test(ls[i]!));
        let n = 0;
        return ls.map((l, i) => (!at.includes(i) ? l : all ? l.replace(NUMBER, "") : `${++n}. ${l.replace(NUMBER, "")}`));
      });
  }
}

const NOTE_EXT = /\.(md|markdown|txt)$/i;

/** A note keeps a text extension the user typed; otherwise it becomes `.md`. */
export function noteFileName(name: string): string {
  const trimmed = name.trim();
  return NOTE_EXT.test(trimmed) ? trimmed : `${trimmed}.md`;
}

/** Bytes the text takes as UTF-8, which is what the server limits. */
export function utf8Length(text: string): number {
  let n = 0;
  for (let i = 0; i < text.length; i++) {
    const c = text.charCodeAt(i);
    if (c < 0x80) n += 1;
    else if (c < 0x800) n += 2;
    else if (c >= 0xd800 && c <= 0xdbff && i + 1 < text.length && (text.charCodeAt(i + 1) & 0xfc00) === 0xdc00) {
      n += 4;
      i++;
    } else n += 3;
  }
  return n;
}
