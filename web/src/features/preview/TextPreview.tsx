import { useQueryClient } from "@tanstack/react-query";
import { Check, Copy, Download, ListOrdered, Moon, Pencil, Save, Sun, WrapText } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { isApiError } from "@/api/client";
import { nodes } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { DriveNode } from "@/api/types";
import { invalidateAndBroadcast } from "@/app/tabSync";
import { toast } from "@/components/ui/toast";
import { copyText } from "@/lib/clipboard";
import { formatBytes, formatNumber } from "@/lib/format";
import { readPref, writePref } from "@/lib/storage";
import { useTheme } from "@/lib/theme";
import Markdown from "./Markdown";
import { extension, textFlavor } from "./media";
import { utf8Length } from "./markdownFormat";
import { CinemaButton, PreviewFailure } from "./parts";
import { FormatBar, TextEditor, type EditorHandle } from "./TextEditor";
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
  initialEdit = false,
  onDirtyChange,
  onSaved,
}: {
  node: DriveNode;
  src: string;
  topbar: ReactNode;
  onDownload: () => void;
  /** Open straight in the editor (a note that was just created). */
  initialEdit?: boolean;
  /** Reports whether the editor holds changes that are not saved yet. */
  onDirtyChange?: (dirty: boolean) => void;
  /** The server's answer after a successful save. */
  onSaved?: (node: DriveNode) => void;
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
  const queryClient = useQueryClient();
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState("");
  const [mdPreview, setMdPreview] = useState(false);
  const [saving, setSaving] = useState(false);
  const [saveError, setSaveError] = useState<{ message: string; conflict: boolean } | null>(null);
  /** `modified_at` from our own last save, which the listing may not have caught up with. */
  const [savedModified, setSavedModified] = useState<string | null>(null);
  const editor = useRef<EditorHandle>(null);
  const skipLoad = useRef<{ id: string; size: number } | null>(null);
  const autoEdit = useRef(initialEdit);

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
    // A save replaces the node ID and size; keep the in-memory text without reloading.
    if (skipLoad.current && skipLoad.current.id === node.id && skipLoad.current.size === node.size) {
      skipLoad.current = null;
      return;
    }
    const abort = new AbortController();
    setLoad(null);
    loadText(src, node.size, abort.signal).then(setLoad, () => undefined);
    return () => abort.abort();
  }, [src, node.id, node.size, attempt]);

  const text = load?.status === "ok" ? load.text : "";
  const editable = load?.status === "ok" && !load.truncated && node.size <= TEXT_LIMIT;
  const dirty = editing && draft !== text;
  const draftBytes = useMemo(() => (editing ? utf8Length(draft) : 0), [editing, draft]);
  const tooLarge = draftBytes > TEXT_LIMIT;
  const hasText = text !== "";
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
    if (loaded && !editing) readerRef.current?.focus({ preventScroll: true });
  }, [loaded, editing]);

  const startEdit = useCallback(() => {
    setDraft(text);
    setMdPreview(false);
    setSaveError(null);
    setEditing(true);
  }, [text]);
  useEffect(() => {
    if (autoEdit.current && editable) {
      autoEdit.current = false;
      startEdit();
    }
  }, [editable, startEdit]);

  const dirtyCallback = useRef(onDirtyChange);
  dirtyCallback.current = onDirtyChange;
  useEffect(() => dirtyCallback.current?.(dirty), [dirty]);
  useEffect(() => () => dirtyCallback.current?.(false), []);
  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);

  const cancelEdit = () => {
    if (dirty && !window.confirm(t("editor.discardConfirm"))) return;
    setEditing(false);
    setSaveError(null);
  };

  const save = async (overwrite = false) => {
    if (!editing || saving || !dirty || tooLarge) return;
    setSaving(true);
    setSaveError(null);
    const known = savedModified && Date.parse(savedModified) > Date.parse(node.modified_at) ? savedModified : node.modified_at;
    try {
      const saved = await nodes.saveContent(node.id, draft, {
        mime: flavor === "markdown" ? "text/markdown" : "text/plain",
        expectedModified: overwrite ? undefined : known,
      });
      skipLoad.current = { id: saved.id, size: saved.size };
      setLoad({ status: "ok", text: draft, truncated: false, total: saved.size });
      setSavedModified(saved.modified_at);
      invalidateAndBroadcast(queryClient, [["children"], ["node"], ["tree"], ["storage"], ["search"], ["recent"]]);
      toast.success(t("editor.saved"));
      onSaved?.(saved);
    } catch (e) {
      setSaveError({ message: errorMessage(e, t), conflict: isApiError(e, "edit_conflict") });
    } finally {
      setSaving(false);
    }
  };

  const onDocKey = (e: KeyboardEvent) => {
    if (editing && (e.ctrlKey || e.metaKey) && !e.altKey && e.key.toLowerCase() === "s") {
      e.preventDefault();
      void save();
    }
  };

  useEffect(() => {
    if (copied === null) return;
    const id = window.setTimeout(() => setCopied(null), 2000);
    return () => window.clearTimeout(id);
  }, [copied]);

  const failure =
    load?.status === "problem" ? load.problem : load?.status === "binary" ? ("format" as const) : null;

  const toneButton = (
    <CinemaButton
      label={t(tone === "dark" ? "preview.lightReader" : "preview.darkReader")}
      onClick={() => change({ tone: tone === "dark" ? "light" : "dark" })}
    >
      {tone === "dark" ? <Sun /> : <Moon />}
    </CinemaButton>
  );
  const wrapButton = (
    <CinemaButton label={t("preview.wordWrap")} pressed={wrap} onClick={() => change({ wrap: !wrap })}>
      <WrapText />
    </CinemaButton>
  );
  const markdown = flavor === "markdown";

  return (
    <div className="tgd-doc" onKeyDown={onDocKey}>
      {topbar}
      {loaded && editing && (
        <div className="tgd-docbar" role="toolbar" aria-label={t("editor.controls")}>
          {markdown && (
            <div className="tgd-segment" role="group" aria-label={t("preview.viewMode")}>
              <button type="button" aria-pressed={!mdPreview} onClick={() => setMdPreview(false)}>
                {t("editor.write")}
              </button>
              <button type="button" aria-pressed={mdPreview} onClick={() => setMdPreview(true)}>
                {t("editor.previewTab")}
              </button>
            </div>
          )}
          {markdown && <FormatBar disabled={mdPreview} onFormat={(a) => editor.current?.format(a)} />}
          <span className="tgd-docbar-space" />
          {!mdPreview && wrapButton}
          {toneButton}
          <button type="button" className="tgd-pill" onClick={cancelEdit} disabled={saving}>
            {t(dirty ? "editor.cancel" : "editor.done")}
          </button>
          <button
            type="button"
            className="tgd-pill"
            data-primary
            onClick={() => void save()}
            disabled={!dirty || saving || tooLarge}
            title={t("editor.saveHint")}
          >
            <Save aria-hidden />
            {t(saving ? "editor.saving" : "editor.save")}
          </button>
        </div>
      )}
      {loaded && !editing && (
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
          {editable && (
            <button type="button" className="tgd-pill" data-primary onClick={startEdit}>
              <Pencil aria-hidden />
              {t("editor.edit")}
            </button>
          )}
          {hasText && showCode && (
            <>
              {wrapButton}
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
          {toneButton}
          {hasText && (
            <CinemaButton
              label={copied ? t("common.copied") : t("common.copy")}
              onClick={() => void copyText(source).then(setCopied)}
            >
              {copied ? <Check className="tgd-ok" /> : <Copy />}
            </CinemaButton>
          )}
          <span className="sr-only" role="status">
            {copied === null ? "" : copied ? t("common.copied") : t("preview.copyFailed")}
          </span>
        </div>
      )}

      {editing && saveError && (
        <div className="tgd-banner" data-tone="danger" role="alert">
          <span>{saveError.message}</span>
          {saveError.conflict && (
            <button type="button" onClick={() => void save(true)} disabled={saving}>
              {t("editor.overwrite")}
            </button>
          )}
        </div>
      )}
      {editing && tooLarge && (
        <div className="tgd-banner" role="status">
          {t("editor.tooLarge", { size: formatBytes(draftBytes, i18n.language), limit: formatBytes(TEXT_LIMIT, i18n.language) })}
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
        {loaded && editing && (
          <div className="tgd-reader tgd-reader-edit" data-tone={tone} data-preview={markdown && mdPreview}>
            {markdown && mdPreview ? (
              draft === "" ? (
                <p className="tgd-reader-empty">{t("editor.nothingToPreview")}</p>
              ) : (
                <article className="tgd-md">
                  <Markdown source={draft.slice(0, MAX_MARKDOWN)} />
                  {draft.length > MAX_MARKDOWN && <p className="tgd-reader-note">{t("preview.markdownClipped")}</p>}
                </article>
              )
            ) : (
              <TextEditor
                ref={editor}
                value={draft}
                onChange={setDraft}
                label={t("editor.textLabel", { name: node.name })}
                wrap={wrap}
                markdown={markdown}
              />
            )}
          </div>
        )}
        {loaded && !editing && (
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
