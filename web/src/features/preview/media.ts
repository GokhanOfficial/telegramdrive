import { downloads } from "@/api/endpoints";
import type { DriveNode, Id } from "@/api/types";

/**
 * What the in-browser preview can show. The lists mirror what the server
 * serves with `Content-Disposition: inline` and what browsers can decode, so
 * RAW, HEIC, TIFF, SVG, AVI and friends keep the plain download behaviour.
 */
export type MediaKind = "photo" | "video";

const PHOTO_EXT = new Set(["jpg", "jpeg", "png", "gif", "webp", "avif", "bmp"]);
const VIDEO_EXT = new Set(["mp4", "m4v", "webm", "mov", "ogv", "mkv"]);
/** Extensions that stay downloads whatever MIME type was stored for them. */
const NEVER_EXT = new Set([
  "heic", "heif", "tif", "tiff", "raw", "cr2", "cr3", "nef", "arw", "dng", "orf", "rw2", "svg", "psd",
  "avi", "wmv", "flv", "ts", "m2ts", "mpg", "mpeg", "3gp",
]);
const PHOTO_MIME = new Set(["image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/bmp"]);
const VIDEO_MIME = new Set(["video/mp4", "video/webm", "video/quicktime", "video/ogg", "video/x-matroska", "video/x-m4v"]);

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

export function mediaKind(node: Pick<DriveNode, "kind" | "name" | "mime">): MediaKind | null {
  if (node.kind !== "file") return null;
  const ext = extension(node.name);
  if (PHOTO_EXT.has(ext)) return "photo";
  if (VIDEO_EXT.has(ext)) return "video";
  if (NEVER_EXT.has(ext)) return null;
  const mime = (node.mime || "").split(";")[0]!.trim().toLowerCase();
  if (PHOTO_MIME.has(mime)) return "photo";
  if (VIDEO_MIME.has(mime)) return "video";
  return null;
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
