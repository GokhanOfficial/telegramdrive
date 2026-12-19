import type { DriveNode } from "@/api/types";

export type FileKind =
  | "folder"
  | "image"
  | "video"
  | "audio"
  | "archive"
  | "pdf"
  | "doc"
  | "sheet"
  | "slides"
  | "code"
  | "text"
  | "disk"
  | "file";

const EXT: Record<string, FileKind> = {};
const add = (kind: FileKind, exts: string) => exts.split(" ").forEach((e) => (EXT[e] = kind));
add("image", "jpg jpeg png gif webp avif heic heif bmp tiff tif svg raw cr2 nef arw dng ico");
add("video", "mp4 mkv mov avi webm m4v wmv flv mpg mpeg ts m2ts 3gp");
add("audio", "mp3 flac wav ogg opus m4a aac wma aiff alac");
add("archive", "zip rar 7z tar gz tgz bz2 xz zst lz4 cab");
add("pdf", "pdf");
add("doc", "doc docx odt rtf pages epub");
add("sheet", "xls xlsx ods csv tsv numbers");
add("slides", "ppt pptx odp key");
add("code", "js ts tsx jsx go rs py rb java kt c h cpp hpp cs php sh json yaml yml toml xml html css sql swift lua");
add("text", "txt md log ini conf cfg srt nfo");
add("disk", "iso img dmg vhd vhdx qcow2 vmdk apk exe msi deb rpm appimage");

/**
 * `.ts` is both TypeScript and an MPEG transport stream, and the stored MIME
 * type can't tell them apart (browsers report video/mp2t for both). Source
 * files this large practically don't exist, so size is the tie-breaker.
 * Mirrored in internal/api/storage_analytics.go.
 */
export const TS_SOURCE_MAX_BYTES = 4 * 1024 * 1024;

export function isTransportStream(node: { name: string; size?: number }): boolean {
  const dot = node.name.lastIndexOf(".");
  return dot > 0 && node.name.slice(dot + 1).toLowerCase() === "ts" && (node.size ?? 0) > TS_SOURCE_MAX_BYTES;
}

export function fileKind(node: Pick<DriveNode, "kind" | "name" | "mime"> & { size?: number }): FileKind {
  if (node.kind === "dir") return "folder";
  if (isTransportStream(node)) return "video";
  const dot = node.name.lastIndexOf(".");
  const ext = dot > 0 ? node.name.slice(dot + 1).toLowerCase() : "";
  const byExt = EXT[ext];
  if (byExt) return byExt;
  const mime = node.mime || "";
  if (mime.startsWith("image/")) return "image";
  if (mime.startsWith("video/")) return "video";
  if (mime.startsWith("audio/")) return "audio";
  if (mime.startsWith("text/")) return "text";
  return "file";
}
