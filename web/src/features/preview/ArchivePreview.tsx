import { ArrowLeft, ChevronRight, Download, Eye, Lock, Moon, Search, Sun, X } from "lucide-react";
import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { isApiError } from "@/api/client";
import { downloads, nodes } from "@/api/endpoints";
import type { ArchiveEntry, ArchiveListing, DriveNode } from "@/api/types";
import { FileIcon, FolderGlyph } from "@/components/FileIcon";
import { startDownload } from "@/features/explorer/actions";
import { formatBytes, formatDate, formatNumber } from "@/lib/format";
import { readPref, writePref } from "@/lib/storage";
import { useTheme } from "@/lib/theme";
import {
  buildArchiveTree,
  crumbs,
  entryPreview,
  fileItem,
  listFolder,
  parentPath,
  savedPercent,
  searchArchive,
  type ArchiveItem,
  type EntryPreview,
} from "./archiveTree";
import Markdown from "./Markdown";
import { cancelImage, probeFailure, type LoadProblem } from "./media";
import { CinemaButton, PreviewFailure } from "./parts";
import { loadText, type TextLoad } from "./text";

/** Same key and shape as the text reader, so the surface tone is shared. */
const KEY = "tgd.reader";
const isPrefs = (v: unknown): v is { tone?: "light" | "dark" } => typeof v === "object" && v !== null;

/** Search results beyond this are cut; narrow the search to see the rest. */
const MAX_RESULTS = 500;

type Load =
  | { status: "loading" }
  | { status: "ok"; listing: ArchiveListing }
  | { status: "problem"; problem: LoadProblem };

function problemOf(e: unknown): LoadProblem {
  if (isApiError(e)) {
    if (e.status === 423 || e.code === "key_locked") return "locked";
    if (e.status === 401 || e.status === 403) return "session";
    if (e.code === "invalid_archive" || e.code === "encrypted_archive_entry") return "format";
  }
  return "network";
}

function Spinner({ label }: { label: string }) {
  return (
    <div className="tgd-loading" role="status">
      <span className="tgd-spinner" aria-hidden />
      <span className="sr-only">{label}</span>
    </div>
  );
}

type EntryLoad = { status: "loading" } | { status: "text"; text: string; truncated: boolean } | { status: "image" } | { status: "problem"; problem: LoadProblem };

/** One member read in place: Markdown, a plain code block or an image. Never HTML. */
function EntryViewer({
  node,
  entry,
  preview,
  tone,
  onBack,
  onDownload,
}: {
  node: DriveNode;
  entry: ArchiveEntry;
  preview: EntryPreview;
  tone: "light" | "dark";
  onBack: () => void;
  onDownload: () => void;
}) {
  const { t } = useTranslation();
  const url = downloads.archiveEntryUrl(node.id, entry.index, true);
  const [load, setLoad] = useState<EntryLoad>({ status: "loading" });
  const [attempt, setAttempt] = useState(0);
  const flavor = preview.kind === "text" ? preview.flavor : null;

  useEffect(() => {
    setLoad({ status: "loading" });
    if (preview.kind === "image") {
      setLoad({ status: "image" });
      return;
    }
    const abort = new AbortController();
    loadText(url, entry.size, abort.signal).then(
      (r: TextLoad) =>
        !abort.signal.aborted &&
        setLoad(
          r.status === "ok"
            ? { status: "text", text: r.text, truncated: r.truncated }
            : r.status === "binary"
              ? { status: "problem", problem: "format" }
              : r,
        ),
      () => undefined,
    );
    return () => abort.abort();
  }, [url, entry.size, preview.kind, attempt]);

  const failure = load.status === "problem" ? load.problem : null;
  const media = preview.kind === "image" ? "photo" : "text";
  const [imageReady, setImageReady] = useState(false);
  const [imageProblem, setImageProblem] = useState<LoadProblem | null>(null);
  const problem = failure ?? imageProblem;

  // Going back or closing must not leave the picture downloading.
  const imageRef = useCallback(
    (img: HTMLImageElement | null) => {
      if (!img) return;
      if (img.getAttribute("src") !== url) img.setAttribute("src", url);
      return () => cancelImage(img);
    },
    [url],
  );

  return (
    <>
      <div className="tgd-docbar" role="toolbar" aria-label={t("preview.archive.entryControls")}>
        <button type="button" className="tgd-pill" onClick={onBack}>
          <ArrowLeft aria-hidden />
          {t("preview.archive.back")}
        </button>
        <span className="tgd-archive-viewing" title={entry.path}>
          {entry.path}
        </span>
        <span className="tgd-docbar-space" />
        <button type="button" className="tgd-pill" data-primary onClick={onDownload}>
          <Download aria-hidden />
          {t("actions.download")}
        </button>
      </div>
      <div className="tgd-doc-body">
        {!problem && load.status === "loading" && <Spinner label={t("preview.loading")} />}
        {!problem && load.status === "image" && !imageReady && <Spinner label={t("preview.loading")} />}
        {problem && (
          <PreviewFailure
            media={media}
            problem={problem}
            onDownload={onDownload}
            onRetry={
              problem === "network"
                ? () => {
                    setImageProblem(null);
                    setAttempt((a) => a + 1);
                  }
                : undefined
            }
          />
        )}
        {load.status === "image" && !imageProblem && (
          <div className="tgd-reader tgd-archive-image" data-tone={tone}>
            <img
              key={attempt}
              ref={imageRef}
              src={url}
              alt={entry.name}
              decoding="async"
              onLoad={() => setImageReady(true)}
              onError={(e) => {
                // A cancelled load is not a failure, and probing it would fetch it again.
                if (e.currentTarget.getAttribute("src")) void probeFailure(url).then(setImageProblem);
              }}
            />
          </div>
        )}
        {load.status === "text" && (
          <div className="tgd-reader" data-tone={tone} tabIndex={0} role="region" aria-label={entry.name}>
            {load.text === "" ? (
              <p className="tgd-reader-empty">{t("preview.emptyFile")}</p>
            ) : flavor === "markdown" ? (
              <article className="tgd-md">
                <Markdown source={load.text} />
              </article>
            ) : (
              <pre className="tgd-code" data-wrap={flavor === "plain"}>
                {load.text}
              </pre>
            )}
          </div>
        )}
      </div>
    </>
  );
}

export default function ArchivePreview({
  node,
  topbar,
  onDownload,
}: {
  node: DriveNode;
  topbar: ReactNode;
  /** Downloads the whole archive. */
  onDownload: () => void;
}) {
  const { t, i18n } = useTranslation();
  const [load, setLoad] = useState<Load>({ status: "loading" });
  const [attempt, setAttempt] = useState(0);
  const [folder, setFolder] = useState("");
  const [query, setQuery] = useState("");
  const [viewing, setViewing] = useState<{ entry: ArchiveEntry; preview: EntryPreview } | null>(null);
  const [tone, setTone] = useState<"light" | "dark" | undefined>(() => readPref(KEY, {}, isPrefs).tone);
  const theme = useTheme();
  const readerRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);

  const surface =
    tone ?? (theme !== "system" ? theme : window.matchMedia?.("(prefers-color-scheme: light)").matches ? "light" : "dark");
  const toggleTone = () => {
    const next = surface === "dark" ? "light" : "dark";
    setTone(next);
    writePref(KEY, { ...readPref(KEY, {}, isPrefs), tone: next });
  };

  useEffect(() => {
    const abort = new AbortController();
    setLoad({ status: "loading" });
    nodes.archive(node.id, abort.signal).then(
      (listing) => !abort.signal.aborted && setLoad({ status: "ok", listing }),
      (e: unknown) => !abort.signal.aborted && setLoad({ status: "problem", problem: problemOf(e) }),
    );
    return () => abort.abort();
  }, [node.id, attempt]);

  const listing = load.status === "ok" ? load.listing : null;
  const tree = useMemo(() => (listing ? buildArchiveTree(listing.entries) : null), [listing]);
  const needle = query.trim();
  const rows = useMemo<ArchiveItem[]>(() => {
    if (!listing || !tree) return [];
    if (needle) return searchArchive(listing.entries, needle).slice(0, MAX_RESULTS).map(fileItem);
    return listFolder(tree, folder);
  }, [listing, tree, needle, folder]);
  const matches = useMemo(() => (listing && needle ? searchArchive(listing.entries, needle).length : 0), [listing, needle]);
  const trail = useMemo(() => crumbs(folder), [folder]);

  useEffect(() => {
    if (listing && !viewing) readerRef.current?.focus({ preventScroll: true });
  }, [listing, viewing]);

  const downloadEntry = (e: ArchiveEntry) => startDownload(downloads.archiveEntryUrl(node.id, e.index), e.name);
  const cd = (path: string) => {
    setFolder(path);
    readerRef.current?.scrollTo?.({ top: 0 });
  };
  const locale = i18n.language;
  const saved = listing ? savedPercent(listing.total_uncompressed, listing.total_compressed) : 0;

  const toneButton = (
    <CinemaButton
      label={t(surface === "dark" ? "preview.lightReader" : "preview.darkReader")}
      onClick={toggleTone}
    >
      {surface === "dark" ? <Sun /> : <Moon />}
    </CinemaButton>
  );

  const failure = load.status === "problem" ? load.problem : null;

  return (
    <div className="tgd-doc">
      {topbar}
      {viewing ? (
        <EntryViewer
          key={viewing.entry.index}
          node={node}
          entry={viewing.entry}
          preview={viewing.preview}
          tone={surface}
          onBack={() => setViewing(null)}
          onDownload={() => downloadEntry(viewing.entry)}
        />
      ) : (
        <>
          {listing && (
            <div className="tgd-docbar tgd-archive-bar" role="toolbar" aria-label={t("preview.archive.controls")}>
              <p className="tgd-archive-summary">
                <span>{t("preview.archive.entries", { count: listing.total_entries, formatted: formatNumber(listing.total_entries, locale) })}</span>
                <span>{t("preview.archive.unpacked", { size: formatBytes(listing.total_uncompressed, locale) })}</span>
                <span>
                  {t("preview.archive.packed", { size: formatBytes(listing.total_compressed, locale) })}
                  {saved > 0 && ` · ${t("preview.archive.saved", { percent: saved })}`}
                </span>
              </p>
              <span className="tgd-docbar-space" />
              <label className="tgd-archive-search">
                <Search aria-hidden />
                <input
                  ref={searchRef}
                  type="search"
                  value={query}
                  onChange={(e) => setQuery(e.target.value)}
                  placeholder={t("preview.archive.searchPlaceholder")}
                  aria-label={t("preview.archive.search")}
                  autoComplete="off"
                  spellCheck={false}
                />
                {query && (
                  <button
                    type="button"
                    aria-label={t("preview.archive.clearSearch")}
                    onClick={() => {
                      setQuery("");
                      searchRef.current?.focus();
                    }}
                  >
                    <X aria-hidden />
                  </button>
                )}
              </label>
              {toneButton}
            </div>
          )}
          {listing?.truncated && (
            <div className="tgd-banner" role="status">
              <span>
                {t("preview.archive.truncated", {
                  shown: formatNumber(listing.entries.length, locale),
                  total: formatNumber(listing.total_entries, locale),
                })}
              </span>
              <button type="button" onClick={onDownload}>
                <Download aria-hidden />
                {t("actions.download")}
              </button>
            </div>
          )}
          {listing && !needle && trail.length > 0 && (
            <nav className="tgd-archive-crumbs" aria-label={t("browser.breadcrumb")}>
              <button type="button" onClick={() => cd("")} title={node.name}>
                {node.name}
              </button>
              {trail.map((c, i) => (
                <span key={c.path} className="tgd-archive-crumb">
                  <ChevronRight aria-hidden />
                  {i === trail.length - 1 ? (
                    <span aria-current="page">{c.name}</span>
                  ) : (
                    <button type="button" onClick={() => cd(c.path)}>
                      {c.name}
                    </button>
                  )}
                </span>
              ))}
            </nav>
          )}
          <div className="tgd-doc-body">
            {load.status === "loading" && <Spinner label={t("preview.loading")} />}
            {failure && (
              <PreviewFailure
                media="archive"
                problem={failure}
                onDownload={onDownload}
                onRetry={failure === "network" ? () => setAttempt((a) => a + 1) : undefined}
              />
            )}
            {listing && (
              <div ref={readerRef} className="tgd-reader" data-tone={surface} tabIndex={0} role="region" aria-label={node.name}>
                {rows.length === 0 ? (
                  <p className="tgd-reader-empty">
                    {needle ? t("preview.archive.noMatches", { query: needle }) : t("preview.archive.emptyFolder")}
                  </p>
                ) : (
                  <>
                    {needle && (
                      <p className="tgd-archive-found" role="status">
                        {t("preview.archive.matches", { count: matches, formatted: formatNumber(matches, locale) })}
                      </p>
                    )}
                    <table className="tgd-archive-table">
                      <thead>
                        <tr>
                          <th scope="col">{t("browser.name")}</th>
                          <th scope="col" className="tgd-num">
                            {t("preview.archive.size")}
                          </th>
                          <th scope="col" className="tgd-num tgd-archive-wide">
                            {t("preview.archive.packedSize")}
                          </th>
                          <th scope="col" className="tgd-archive-wide">
                            {t("browser.modified")}
                          </th>
                          <th scope="col">
                            <span className="sr-only">{t("browser.moreActions")}</span>
                          </th>
                        </tr>
                      </thead>
                      <tbody>
                        {rows.map((item) => (
                          <ArchiveRow
                            key={`${item.kind}:${item.entry?.index ?? item.path}`}
                            item={item}
                            flat={!!needle}
                            locale={locale}
                            onOpenFolder={cd}
                            onDownload={downloadEntry}
                            onPreview={(entry, preview) => setViewing({ entry, preview })}
                          />
                        ))}
                      </tbody>
                    </table>
                    {needle && matches > rows.length && (
                      <p className="tgd-reader-note">
                        {t("preview.archive.moreMatches", { shown: formatNumber(rows.length, locale) })}
                      </p>
                    )}
                  </>
                )}
              </div>
            )}
          </div>
        </>
      )}
    </div>
  );
}

function ArchiveRow({
  item,
  flat,
  locale,
  onOpenFolder,
  onDownload,
  onPreview,
}: {
  item: ArchiveItem;
  /** Search results: show where each file lives. */
  flat: boolean;
  locale: string;
  onOpenFolder: (path: string) => void;
  onDownload: (e: ArchiveEntry) => void;
  onPreview: (e: ArchiveEntry, p: EntryPreview) => void;
}) {
  const { t } = useTranslation();
  const entry = item.entry;
  const where = flat ? parentPath(item.path) : "";
  if (item.kind === "dir") {
    return (
      <tr>
        <td>
          <button type="button" className="tgd-archive-name" onClick={() => onOpenFolder(item.path)}>
            <FolderGlyph size={20} />
            <span className="tgd-archive-label">{item.name}</span>
            <span className="tgd-archive-sub">
              {t("preview.archive.filesCount", { count: item.fileCount, formatted: formatNumber(item.fileCount, locale) })}
            </span>
          </button>
        </td>
        <td className="tgd-num">{formatBytes(item.size, locale)}</td>
        <td className="tgd-num tgd-archive-wide">{formatBytes(item.compressedSize, locale)}</td>
        <td className="tgd-archive-wide">{formatDate(item.modifiedAt, locale)}</td>
        <td />
      </tr>
    );
  }
  const e = entry!;
  const preview = entryPreview(e);
  return (
    <tr data-encrypted={e.encrypted}>
      <td>
        <div className="tgd-archive-name" title={e.path}>
          <FileIcon node={{ kind: "file", name: e.name, mime: "", size: e.size }} size="md" />
          <span className="tgd-archive-label">
            {e.name}
            {where && <span className="tgd-archive-where">{where}</span>}
          </span>
          {e.encrypted && (
            <span className="tgd-archive-lock" title={t("preview.archive.encryptedHint")}>
              <Lock aria-hidden />
              {t("preview.archive.encrypted")}
            </span>
          )}
        </div>
      </td>
      <td className="tgd-num">{formatBytes(e.size, locale)}</td>
      <td className="tgd-num tgd-archive-wide">{formatBytes(e.compressed_size, locale)}</td>
      <td className="tgd-archive-wide">{formatDate(e.modified_at, locale)}</td>
      <td className="tgd-archive-actions">
        {preview && (
          <CinemaButton
            label={t("preview.archive.previewEntry", { name: e.name })}
            className="tgd-archive-act"
            onClick={() => onPreview(e, preview)}
          >
            <Eye />
          </CinemaButton>
        )}
        {!e.encrypted && (
          <CinemaButton
            label={t("preview.archive.downloadEntry", { name: e.name })}
            className="tgd-archive-act"
            onClick={() => onDownload(e)}
          >
            <Download />
          </CinemaButton>
        )}
      </td>
    </tr>
  );
}
