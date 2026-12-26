import { downloads } from "@/api/endpoints";
import type { DriveNode, Id } from "@/api/types";
import { isTransportStream } from "@/lib/fileKind";

/**
 * What the in-browser preview can show. The lists follow what browsers can
 * decode (or what we can render safely as text), so RAW, HEIC, TIFF, SVG, AVI
 * and friends keep the plain download behaviour.
 */
export type MediaKind = "photo" | "video" | "audio" | "pdf" | "text" | "archive";

const PHOTO_EXT = new Set(["jpg", "jpeg", "png", "gif", "webp", "avif", "bmp"]);
const VIDEO_EXT = new Set(["mp4", "m4v", "webm", "mov", "ogv", "mkv"]);
const AUDIO_EXT = new Set(["mp3", "m4a", "ogg", "oga", "wav", "flac", "opus", "aac"]);
const PLAIN_EXT = new Set(["txt", "log", "srt", "vtt", "nfo"]);
const TEXT_EXT = new Set([
  ...PLAIN_EXT, "md", "markdown", "json", "yaml", "yml", "toml", "ini", "conf", "cfg", "csv", "tsv", "xml", "sql",
  "sh", "bash", "zsh", "py", "go", "ts", "tsx", "js", "jsx", "mjs", "cjs", "css", "scss", "html", "htm", "rs", "c",
  "h", "cpp", "hpp", "java", "kt", "rb", "php", "env", "gitignore",
]);
/** `.env`, `.env.local` and `.gitignore` have no extension to go by. */
const TEXT_DOTFILE = /^\.(env|gitignore)(\.[\w-]+)?$/i;
/** Extensions that stay downloads whatever MIME type was stored for them. */
const NEVER_EXT = new Set([
  "heic", "heif", "tif", "tiff", "raw", "cr2", "cr3", "nef", "arw", "dng", "orf", "rw2", "svg", "psd",
  "avi", "wmv", "flv", "m2ts", "mpg", "mpeg", "3gp",
]);
const PHOTO_MIME = new Set(["image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/bmp"]);
const VIDEO_MIME = new Set(["video/mp4", "video/webm", "video/quicktime", "video/ogg", "video/x-matroska", "video/x-m4v"]);
const AUDIO_MIME = new Set([
  "audio/mpeg", "audio/mp3", "audio/mp4", "audio/x-m4a", "audio/aac", "audio/ogg", "audio/opus", "audio/wav",
  "audio/x-wav", "audio/flac", "audio/x-flac", "audio/webm",
]);

/** Stops an image that is still downloading; one that has arrived is left alone. */
export function cancelImage(img: HTMLImageElement): void {
  if (!img.complete) img.removeAttribute("src");
}

/** Neighbouring photos above this size are not preloaded (bot download quota). */
export const PRELOAD_MAX_BYTES = 10 * 1024 * 1024;
const SUBTITLE_MAX_BYTES = 5 * 1024 * 1024;

export function extension(name: string): string {
  const dot = name.lastIndexOf(".");
  return dot > 0 ? name.slice(dot + 1).toLowerCase() : "";
}

function stem(name: string): string {
  const dot = name.lastIndexOf(".");
  return dot > 0 ? name.slice(0, dot) : name;
}

const baseMime = (mime: string | undefined) => (mime || "").split(";")[0]!.trim().toLowerCase();

export function mediaKind(node: Pick<DriveNode, "kind" | "name" | "mime"> & { size?: number }): MediaKind | null {
  if (node.kind !== "file") return null;
  // Browsers can't play raw transport streams, so a large `.ts` stays a download.
  if (isTransportStream(node)) return null;
  const ext = extension(node.name);
  if (PHOTO_EXT.has(ext)) return "photo";
  if (VIDEO_EXT.has(ext)) return "video";
  if (AUDIO_EXT.has(ext)) return "audio";
  if (ext === "pdf") return "pdf";
  // Only ZIP can be listed with Range requests; rar, 7z and tar stay downloads.
  if (ext === "zip") return "archive";
  // A small `.ts` is TypeScript; one that slips through is caught by the binary check.
  if (TEXT_EXT.has(ext) || TEXT_DOTFILE.test(node.name)) return "text";
  if (NEVER_EXT.has(ext)) return null;
  const mime = baseMime(node.mime);
  if (PHOTO_MIME.has(mime)) return "photo";
  if (VIDEO_MIME.has(mime)) return "video";
  if (AUDIO_MIME.has(mime)) return "audio";
  if (mime === "application/pdf") return "pdf";
  if (mime === "application/zip" || mime === "application/x-zip-compressed") return "archive";
  if (mime === "application/json" || (mime.startsWith("text/") && mime !== "text/rtf")) return "text";
  return null;
}

/** How a text file is best read. */
export type TextFlavor = "markdown" | "json" | "table" | "code" | "plain";

export function textFlavor(node: Pick<DriveNode, "name" | "mime">): TextFlavor {
  const ext = extension(node.name);
  const mime = baseMime(node.mime);
  if (ext === "md" || ext === "markdown" || mime === "text/markdown") return "markdown";
  if (ext === "json" || (!ext && mime === "application/json")) return "json";
  if (ext === "csv" || ext === "tsv" || (!ext && (mime === "text/csv" || mime === "text/tab-separated-values"))) return "table";
  if (PLAIN_EXT.has(ext) || (!TEXT_EXT.has(ext) && !TEXT_DOTFILE.test(node.name))) return "plain";
  return "code";
}

/** Same-origin, cookie-authenticated URL the browser renders in place. */
export const previewUrl = (id: Id): string => `${downloads.fileUrl(id)}?inline=1`;

export interface SubtitleSource {
  id: Id;
  name: string;
  url: string;
  type: "vtt" | "srt";
}

/**
 * Sidecar subtitles: files in the same folder with exactly the video's name and
 * a `.vtt` or `.srt` extension. WebVTT comes first.
 */
export function findSubtitles(video: DriveNode, siblings: readonly DriveNode[]): SubtitleSource[] {
  const base = stem(video.name);
  const out: SubtitleSource[] = [];
  for (const n of siblings) {
    if (n.kind !== "file" || n.parent_id !== video.parent_id || n.size > SUBTITLE_MAX_BYTES) continue;
    const ext = extension(n.name);
    if ((ext !== "vtt" && ext !== "srt") || stem(n.name) !== base) continue;
    out.push({ id: n.id, name: n.name, url: previewUrl(n.id), type: ext });
  }
  return out.sort((a, b) => b.type.localeCompare(a.type));
}

export type LoadProblem = "format" | "network" | "locked" | "session";

/**
 * Media elements only report "it failed". A HEAD request (free: no Telegram
 * traffic) tells a decode problem apart from a server refusal.
 */
export async function probeFailure(url: string): Promise<LoadProblem> {
  try {
    const res = await fetch(url, { method: "HEAD", credentials: "same-origin" });
    if (res.status === 423) return "locked";
    if (res.status === 401 || res.status === 403) return "session";
    return res.ok ? "format" : "network";
  } catch {
    return "network";
  }
}
