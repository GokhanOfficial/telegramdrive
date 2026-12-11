import { memo, type ReactNode } from "react";

/*
 * A small Markdown reader that only ever builds React elements: file contents
 * are never parsed as HTML, so tags in the source show up as text. Links are
 * limited to http(s) and images are not fetched.
 */

const MAX_DEPTH = 6;
/** Longer runs are shown as plain text. */
const MAX_INLINE = 8000;
/** How far a closing delimiter or bracket is looked for. */
const REACH = 2000;

function safeHref(url: string): string | null {
  try {
    const parsed = new URL(url);
    return parsed.protocol === "http:" || parsed.protocol === "https:" ? parsed.href : null;
  } catch {
    return null;
  }
}

function link(url: string, children: ReactNode, key: number): ReactNode {
  const href = safeHref(url);
  return href ? (
    <a key={key} href={href} target="_blank" rel="noopener noreferrer">
      {children}
    </a>
  ) : (
    <span key={key}>{children}</span>
  );
}

/** Index of the bracket closing the one at `open`, or -1. */
function closing(text: string, open: number, left: string, right: string): number {
  let depth = 0;
  for (let i = open; i < text.length && i < open + REACH; i++) {
    if (text[i] === "\\") i++;
    else if (text[i] === left) depth++;
    else if (text[i] === right && --depth === 0) return i;
  }
  return -1;
}

const isWord = (c: string | undefined) => !!c && /[\p{L}\p{N}]/u.test(c);

function inline(text: string, depth = 0): ReactNode[] {
  if (depth > MAX_DEPTH || text.length > MAX_INLINE) return [text];
  const out: ReactNode[] = [];
  let plain = "";
  let key = 0;
  /** Delimiters already known to have no closer further on. */
  const none = new Set<string>();
  const push = (node: ReactNode) => {
    if (plain) out.push(plain);
    plain = "";
    out.push(node);
  };
  const find = (what: string, from: number) => {
    if (none.has(what)) return -1;
    const at = text.indexOf(what, from);
    if (at < 0) none.add(what);
    return at > from + REACH ? -1 : at;
  };
  const bare = /https?:\/\/[^\s<>"'`]+/y;

  for (let i = 0; i < text.length; i++) {
    const c = text[i]!;
    if (c === "\\" && /[!-/:-@[-`{-~]/.test(text[i + 1] ?? "")) {
      plain += text[++i];
      continue;
    }
    if (c === "`") {
      let run = 1;
      while (text[i + run] === "`") run++;
      const ticks = "`".repeat(run);
      const end = find(ticks, i + run);
      if (end >= 0) {
        push(<code key={key++}>{text.slice(i + run, end).replace(/^ (.*) $/s, "$1")}</code>);
        i = end + run - 1;
      } else {
        plain += ticks;
        i += run - 1;
      }
      continue;
    }
    const image = c === "!" && text[i + 1] === "[";
    if (c === "[" || image) {
      const open = image ? i + 1 : i;
      const label = closing(text, open, "[", "]");
      const end = label >= 0 && text[label + 1] === "(" ? closing(text, label + 1, "(", ")") : -1;
      if (end >= 0) {
        const url = text.slice(label + 2, end).trim().split(/\s/)[0]!.replace(/^<|>$/g, "");
        const inner = text.slice(open + 1, label);
        push(link(url, image ? inner || url : inline(inner, depth + 1), key++));
        i = end;
        continue;
      }
    }
    if (c === "<") {
      const end = find(">", i + 1);
      const url = end >= 0 ? text.slice(i + 1, end) : "";
      if (/^https?:\/\/\S+$/.test(url)) {
        push(link(url, url, key++));
        i = end;
        continue;
      }
    }
    if (c === "h" && !isWord(text[i - 1])) {
      bare.lastIndex = i;
      let url = bare.exec(text)?.[0];
      if (url) {
        while (/[.,;:!?)\]]$/.test(url)) url = url.slice(0, -1);
        push(link(url, url, key++));
        i += url.length - 1;
        continue;
      }
    }
    if (c === "*" || c === "_" || c === "~") {
      const double = text[i + 1] === c;
      if (c !== "~" || double) {
        const mark = double ? c + c : c;
        const start = i + mark.length;
        // Underscores inside a word (snake_case) are just underscores.
        if (text[start] && !/\s/.test(text[start]!) && !(c === "_" && isWord(text[i - 1]))) {
          const end = find(mark, start + 1);
          if (end >= 0 && !/\s/.test(text[end - 1]!) && !(c === "_" && isWord(text[end + mark.length]))) {
            const Tag = c === "~" ? "del" : double ? "strong" : "em";
            push(<Tag key={key++}>{inline(text.slice(start, end), depth + 1)}</Tag>);
            i = end + mark.length - 1;
            continue;
          }
        }
        plain += mark;
        i += mark.length - 1;
        continue;
      }
    }
    plain += c;
  }
  if (plain) out.push(plain);
  return out;
}

const FENCE = /^ {0,3}(`{3,}|~{3,})([^`]*)$/;
const HEADING = /^ {0,3}(#{1,6})(\s.*)?$/;
const QUOTE = /^ {0,3}>/;
const ITEM = /^( *)([-*+]|\d{1,9}[.)])(?: +|$)(.*)$/;

const isRule = (line: string) => /^(-{3,}|\*{3,}|_{3,})$/.test(line.replace(/\s/g, ""));

function cells(line: string): string[] {
  return line
    .trim()
    .replace(/^\|/, "")
    .replace(/\|$/, "")
    .split(/(?<!\\)\|/)
    .map((c) => c.trim().replaceAll("\\|", "|"));
}

const isTableRule = (line: string | undefined) =>
  !!line && line.includes("-") && line.includes("|") && cells(line).every((c) => /^:?-+:?$/.test(c));

const startsBlock = (line: string) =>
  FENCE.test(line) || HEADING.test(line) || QUOTE.test(line) || ITEM.test(line) || isRule(line);

const indentOf = (line: string) => line.length - line.trimStart().length;

function heading(text: string): string {
  let t = text.trim();
  let end = t.length;
  while (t[end - 1] === "#") end--;
  if (end === 0 || t[end - 1] === " ") t = t.slice(0, end).trimEnd();
  return t;
}

function blocks(lines: string[], depth = 0): ReactNode[] {
  if (depth > MAX_DEPTH) return [<p key={0}>{lines.join("\n")}</p>];
  const out: ReactNode[] = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i]!;
    const key = i;
    let match: RegExpExecArray | null;
    if (!line.trim()) {
      i++;
    } else if ((match = FENCE.exec(line))) {
      const fence = match[1]!;
      const language = match[2]!.trim().split(/\s/)[0];
      const body: string[] = [];
      for (i++; i < lines.length; i++) {
        const t = lines[i]!.trim();
        if (t.startsWith(fence) && t === fence[0]!.repeat(t.length)) break;
        body.push(lines[i]!);
      }
      i++;
      out.push(
        <pre key={key} data-language={language || undefined}>
          <code>{body.join("\n")}</code>
        </pre>,
      );
    } else if ((match = HEADING.exec(line))) {
      const Tag = `h${match[1]!.length}` as "h1";
      out.push(<Tag key={key}>{inline(heading(match[2] ?? ""))}</Tag>);
      i++;
    } else if (isRule(line)) {
      out.push(<hr key={key} />);
      i++;
    } else if (QUOTE.test(line)) {
      const body: string[] = [];
      while (i < lines.length && QUOTE.test(lines[i]!)) body.push(lines[i++]!.replace(/^ {0,3}> ?/, ""));
      out.push(<blockquote key={key}>{blocks(body, depth + 1)}</blockquote>);
    } else if ((match = ITEM.exec(line))) {
      const indent = match[1]!.length;
      const ordered = /\d/.test(match[2]!);
      const start = ordered ? Number.parseInt(match[2]!, 10) : undefined;
      const items: string[][] = [];
      while (i < lines.length) {
        const current = lines[i]!;
        const item = ITEM.exec(current);
        if (item && item[1]!.length <= indent + 1) {
          if (item[1]!.length < indent || /\d/.test(item[2]!) !== ordered || isRule(current)) break;
          items.push([item[3]!]);
        } else if (!current.trim()) {
          // A blank line stays in the item only if indented text follows.
          const next = lines[i + 1];
          if (next === undefined || (indentOf(next) <= indent && !ITEM.test(next))) break;
          items[items.length - 1]!.push("");
        } else if (indentOf(current) > indent) {
          items[items.length - 1]!.push(current.slice(Math.min(indentOf(current), indent + 2)));
        } else if (!startsBlock(current)) {
          items[items.length - 1]!.push(current);
        } else break;
        i++;
      }
      const List = ordered ? "ol" : "ul";
      out.push(
        <List key={key} start={start !== 1 ? start : undefined}>
          {items.map((body, n) => {
            const task = /^\[([ xX])\] +/.exec(body[0]!);
            if (task) body[0] = body[0]!.slice(task[0].length);
            // The first paragraph of an item sits on the marker's line.
            let end = 1;
            while (end < body.length && body[end]!.trim() && !startsBlock(body[end]!.trimStart())) end++;
            return (
              <li key={n} data-task={task ? true : undefined}>
                {task && <input type="checkbox" checked={task[1] !== " "} readOnly disabled />}
                {inline(body.slice(0, end).join("\n"))}
                {end < body.length && blocks(body.slice(end), depth + 1)}
              </li>
            );
          })}
        </List>,
      );
    } else if (line.includes("|") && isTableRule(lines[i + 1])) {
      const head = cells(line);
      const rows: string[][] = [];
      for (i += 2; i < lines.length && lines[i]!.includes("|"); i++) rows.push(cells(lines[i]!));
      out.push(
        <div key={key} className="tgd-md-table">
          <table>
            <thead>
              <tr>
                {head.map((c, n) => (
                  <th key={n}>{inline(c)}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.map((row, r) => (
                <tr key={r}>
                  {head.map((_, n) => (
                    <td key={n}>{inline(row[n] ?? "")}</td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>,
      );
    } else if (line.startsWith("    ")) {
      const body: string[] = [];
      while (i < lines.length && (lines[i]!.startsWith("    ") || !lines[i]!.trim())) body.push(lines[i++]!.slice(4));
      out.push(
        <pre key={key}>
          <code>{body.join("\n").trimEnd()}</code>
        </pre>,
      );
    } else {
      const body: string[] = [line];
      for (i++; i < lines.length && lines[i]!.trim() && !startsBlock(lines[i]!); i++) {
        if (lines[i]!.includes("|") && isTableRule(lines[i + 1])) break;
        body.push(lines[i]!);
      }
      // Two trailing spaces or a backslash force a line break.
      const parts = body.join("\n").split(/(?: {2}|\\)\n/);
      out.push(<p key={key}>{parts.flatMap((part, n) => [n ? <br key={`br${n}`} /> : null, <span key={n}>{inline(part)}</span>])}</p>);
    }
  }
  return out;
}

const Markdown = memo(function Markdown({ source }: { source: string }) {
  return <>{blocks(source.replace(/\r\n?/g, "\n").split("\n"))}</>;
});

export default Markdown;
