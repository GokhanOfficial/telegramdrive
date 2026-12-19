import {
  AppWindow,
  FileArchive,
  FileAudio,
  FileCode2,
  FileImage,
  FileSpreadsheet,
  FileText,
  FileType2,
  FileVideo,
  File,
  Presentation,
  ScrollText,
} from "lucide-react";
import type { DriveNode } from "@/api/types";
import { fileKind, type FileKind } from "@/lib/fileKind";
import { cn } from "@/lib/cn";

// Muted hues: each kind is recognisable at a glance without turning the list
// into a colouring book. Tiles are tinted, never saturated.
const HUE: Record<Exclude<FileKind, "folder">, string> = {
  image: "#3f8f76",
  video: "#7b62c4",
  audio: "#b8568a",
  archive: "#a87a2e",
  pdf: "#c2412d",
  doc: "#2d5bd7",
  sheet: "#2f8a5b",
  slides: "#c46a2c",
  code: "#4b6b8a",
  text: "#66707b",
  disk: "#5b636c",
  file: "#7c848d",
};

const ICON = {
  image: FileImage,
  video: FileVideo,
  audio: FileAudio,
  archive: FileArchive,
  pdf: FileType2,
  doc: FileText,
  sheet: FileSpreadsheet,
  slides: Presentation,
  code: FileCode2,
  text: ScrollText,
  disk: AppWindow,
  file: File,
} as const;

export function FolderGlyph({ size = 20, className, open }: { size?: number; className?: string; open?: boolean }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" className={cn("shrink-0", className)} aria-hidden>
      <path d="M2.5 6.2c0-1 .8-1.7 1.7-1.7h5l2 2.1h8.6c1 0 1.7.8 1.7 1.7v.7H2.5z" fill="var(--folder-dark)" />
      <path
        d={open ? "M3.6 9.2h17.9c.7 0 1.1.6.9 1.2l-2.1 8.1c-.2.6-.7 1-1.3 1H3.4c-.6 0-1-.5-.9-1.1z" : "M2.5 8.6h19v9.7c0 1-.8 1.7-1.7 1.7H4.2c-1 0-1.7-.8-1.7-1.7z"}
        fill="var(--folder)"
      />
    </svg>
  );
}

export function FileIcon({
  node,
  size = "md",
}: {
  node: Pick<DriveNode, "kind" | "name" | "mime"> & { size?: number };
  size?: "sm" | "md" | "lg" | "xl";
}) {
  const kind = fileKind(node);
  const px = { sm: 16, md: 22, lg: 40, xl: 64 }[size];
  if (kind === "folder") return <FolderGlyph size={px} />;
  const Icon = ICON[kind];
  const hue = HUE[kind];
  const box = { sm: "size-4 rounded", md: "size-[22px] rounded-[5px]", lg: "size-10 rounded-lg", xl: "size-16 rounded-xl" }[size];
  const icon = { sm: "size-3", md: "size-[14px]", lg: "size-5", xl: "size-8" }[size];
  return (
    <span
      className={cn("inline-flex shrink-0 items-center justify-center", box)}
      style={{ background: `color-mix(in srgb, ${hue} 15%, transparent)`, color: hue }}
      aria-hidden
    >
      <Icon className={icon} strokeWidth={size === "xl" ? 1.5 : 1.9} />
    </span>
  );
}
