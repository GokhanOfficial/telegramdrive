import { Check, Copy, Download, ListOrdered, Moon, Sun, WrapText } from "lucide-react";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { DriveNode } from "@/api/types";
import { copyText } from "@/lib/clipboard";
import { formatBytes, formatNumber } from "@/lib/format";
import { readPref, writePref } from "@/lib/storage";
import { useTheme } from "@/lib/theme";
import Markdown from "./Markdown";
import { extension, textFlavor } from "./media";
import { CinemaButton, PreviewFailure } from "./parts";
import { TEXT_LIMIT, loadText, parseDelimited, prettyJson, sniffDelimiter, type TextLoad } from "./text";

const KEY = "tgd.reader";
/** Beyond this many lines the text is shown as one block, without numbers. */
const MAX_NUMBERED = 30_000;
const CHUNK = 500;
/** Formatted Markdown stops here; the raw view has the whole preview. */
const MAX_MARKDOWN = 512 * 1024;

interface ReaderPrefs {
  wrap?: boolean;
  numbers?: boolean;
  tone?: "light" | "dark";
}

const isPrefs = (v: unknown): v is ReaderPrefs => typeof v === "object" && v !== null;

function CodeView({ lines, text, wrap, numbers }: { lines: string[]; text: string; wrap: boolean; numbers: boolean }) {
  if (!numbers) {
    return (
      <pre className="tgd-code" data-wrap={wrap}>
        {text}
      </pre>
    );
  }
  const chunks: ReactNode[] = [];
  for (let from = 0; from < lines.length; from += CHUNK) {
    chunks.push(
      <div key={from} className="tgd-code-chunk">
        {lines.slice(from, from + CHUNK).map((line, i) => (
          <div key={i} className="tgd-line" data-n={from + i + 1}>
            <span>{line || <br />}</span>
          </div>
        ))}
      </div>,
    );
  }
  return (
    <div
      className="tgd-code tgd-code-numbered"
      data-wrap={wrap}
      data-large={lines.length > CHUNK * 4}
      style={{ "--tgd-gutter": `${Math.max(2, String(lines.length).length)}ch` } as React.CSSProperties}
    >
      {chunks}
    </div>
  );
}

function TableView({ text, delimiter }: { text: string; delimiter: string }) {
  const { t, i18n } = useTranslation();
  const table = useMemo(() => parseDelimited(text, delimiter), [text, delimiter]);
  const [head = [], ...rows] = table.rows;
  const width = table.rows.reduce((max, r) => Math.max(max, r.length), 0);
  const columns = Array.from({ length: width }, (_, i) => i);
  return (
    <>
      <table className="tgd-table">
        <thead>
          <tr>
            <th aria-hidden />
            {columns.map((c) => (
              <th key={c} scope="col">
                {head[c]}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row, r) => (
            <tr key={r}>
              <th scope="row">{r + 1}</th>
              {columns.map((c) => (
                <td key={c}>{row[c]}</td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
      {table.clipped && (
        <p className="tgd-reader-note">{t("preview.tableClipped", { rows: formatNumber(rows.length, i18n.language) })}</p>
      )}
    </>
  );
}

export default function TextPreview({
  node,
  src,
  topbar,
  onDownload,
}: {
  node: DriveNode;
  src: string;
  topbar: ReactNode;
  onDownload: () => void;
}) {
  const { t, i18n } = useTranslation();
  const flavor = textFlavor(node);
  const [load, setLoad] = useState<TextLoad | null>(null);
  const [attempt, setAttempt] = useState(0);
  const [raw, setRaw] = useState(false);
  const [copied, setCopied] = useState<boolean | null>(null);
  const [prefs, setPrefs] = useState<ReaderPrefs>(() => readPref(KEY, {}, isPrefs));
  const readerRef = useRef<HTMLDivElement>(null);
  const theme = useTheme();

  const wrap = prefs.wrap ?? (flavor === "plain" || flavor === "markdown");
  const numbers = prefs.numbers ?? (flavor === "code" || flavor === "json");
  const tone =
    prefs.tone ??
    (theme !== "system" ? theme : window.matchMedia?.("(prefers-color-scheme: light)").matches ? "light" : "dark");
  const change = (next: ReaderPrefs) => {
    const merged = { ...prefs, ...next };
    setPrefs(merged);
    writePref(KEY, merged);
  };

  useEffect(() => {
    const abort = new AbortController();
    setLoad(null);
    loadText(src, node.size, abort.signal).then(setLoad, () => undefined);
    return () => abort.abort();
  }, [src, node.size, attempt]);

  const text = load?.status === "ok" ? load.text : "";
  const pretty = useMemo(() => (flavor === "json" && text ? prettyJson(text) : null), [flavor, text]);
  /** The nicer view this file offers next to its source, if any. */
  const rich =
    !text ? null : flavor === "markdown" || flavor === "table" ? flavor : flavor === "json" && pretty !== null ? "json" : null;
  const formatted = rich !== null && !raw;
  const source = formatted && rich === "json" ? pretty! : text;
  const showCode = !formatted || rich === "json";
  const lines = useMemo(() => {
    const out = source.split(/\r\n|\r|\n/);
    if (out.length > 1 && out[out.length - 1] === "") out.pop();
    return out;
  }, [source]);
  const numberable = lines.length <= MAX_NUMBERED;
  const delimiter = useMemo(
    () => (extension(node.name) === "tsv" ? "\t" : rich === "table" ? sniffDelimiter(text) : ","),
    [node.name, rich, text],
  );

  // A cut file ends mid-row: leave that row out of the table.
  const tableText = useMemo(
    () => (load?.status === "ok" && load.truncated ? text.slice(0, text.lastIndexOf("\n") + 1) : text),
    [load, text],
  );

  // Arrow and Page keys should scroll the file straight away.
  const loaded = load?.status === "ok";
  useEffect(() => {
    if (loaded) readerRef.current?.focus({ preventScroll: true });
  }, [loaded]);

  useEffect(() => {
    if (copied === null) return;
    const id = window.setTimeout(() => setCopied(null), 2000);
    return () => window.clearTimeout(id);
  }, [copied]);

  const failure =
    load?.status === "problem" ? load.problem : load?.status === "binary" ? ("format" as const) : null;

  return (
    <div className="tgd-doc">
      {topbar}
      {loaded && text !== "" && (
        <div className="tgd-docbar" role="toolbar" aria-label={t("preview.readerControls")}>
          {rich && (
            <div className="tgd-segment" role="group" aria-label={t("preview.viewMode")}>
              <button type="button" aria-pressed={!raw} onClick={() => setRaw(false)}>
                {t(rich === "table" ? "preview.viewTable" : rich === "json" ? "preview.viewPretty" : "preview.viewFormatted")}
              </button>
              <button type="button" aria-pressed={raw} onClick={() => setRaw(true)}>
                {t("preview.viewRaw")}
              </button>
            </div>
          )}
          <span className="tgd-docbar-space" />
          {showCode && (
            <>
              <CinemaButton label={t("preview.wordWrap")} pressed={wrap} onClick={() => change({ wrap: !wrap })}>
                <WrapText />
              </CinemaButton>
              <CinemaButton
                label={t("preview.lineNumbers")}
                pressed={numbers && numberable}
                disabled={!numberable}
                onClick={() => change({ numbers: !numbers })}
              >
                <ListOrdered />
              </CinemaButton>
            </>
          )}
          <CinemaButton
            label={t(tone === "dark" ? "preview.lightReader" : "preview.darkReader")}
            onClick={() => change({ tone: tone === "dark" ? "light" : "dark" })}
          >
            {tone === "dark" ? <Sun /> : <Moon />}
          </CinemaButton>
          <CinemaButton
            label={copied ? t("common.copied") : t("common.copy")}
            onClick={() => void copyText(source).then(setCopied)}
          >
            {copied ? <Check className="tgd-ok" /> : <Copy />}
          </CinemaButton>
          <span className="sr-only" role="status">
            {copied === null ? "" : copied ? t("common.copied") : t("preview.copyFailed")}
          </span>
        </div>
      )}

      {load?.status === "ok" && load.truncated && (
        <div className="tgd-banner" role="status">
          <span>
            {t("preview.truncated", {
              shown: formatBytes(TEXT_LIMIT, i18n.language),
              total: formatBytes(load.total, i18n.language),
            })}
          </span>
          <button type="button" onClick={onDownload}>
            <Download aria-hidden />
            {t("actions.download")}
          </button>
        </div>
      )}

      <div className="tgd-doc-body">
        {!load && (
          <div className="tgd-loading" role="status">
            <span className="tgd-spinner" aria-hidden />
            <span className="sr-only">{t("preview.loading")}</span>
          </div>
        )}
        {failure && (
          <PreviewFailure
            media="text"
            problem={failure}
            onDownload={onDownload}
            onRetry={failure === "network" ? () => setAttempt((a) => a + 1) : undefined}
          />
        )}
        {loaded && (
          <div ref={readerRef} className="tgd-reader" data-tone={tone} tabIndex={0} role="region" aria-label={node.name}>
            {text === "" ? (
              <p className="tgd-reader-empty">{t("preview.emptyFile")}</p>
            ) : formatted && rich === "markdown" ? (
              <article className="tgd-md">
                <Markdown source={text.slice(0, MAX_MARKDOWN)} />
                {text.length > MAX_MARKDOWN && <p className="tgd-reader-note">{t("preview.markdownClipped")}</p>}
              </article>
            ) : formatted && rich === "table" ? (
              <TableView text={tableText} delimiter={delimiter} />
            ) : (
              <CodeView lines={lines} text={source} wrap={wrap} numbers={numbers && numberable} />
            )}
          </div>
        )}
      </div>
    </div>
  );
}
