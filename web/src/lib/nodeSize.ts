import type { TFunction } from "i18next";
import type { DriveNode } from "@/api/types";
import { formatBytes, formatDateTime } from "./format";

type Sized = Pick<DriveNode, "kind" | "size" | "folder_size">;

/**
 * Bytes of a file, or the stored recursive size of a folder. Null when the
 * server has not calculated the folder yet (its `size` is always 0).
 */
export function nodeSize(node: Sized): number | null {
  return node.kind === "file" ? node.size : (node.folder_size ?? null);
}

/** Size for a table column: "—" when unknown. */
export function formatNodeSize(node: Sized, locale: string): string {
  const size = nodeSize(node);
  return size === null ? "—" : formatBytes(size, locale);
}

/** Says how fresh a folder's stored size is; undefined for files. */
export function folderSizeNote(node: Sized & Pick<DriveNode, "folder_size_at">, t: TFunction, locale: string): string | undefined {
  if (node.kind === "file") return undefined;
  if (nodeSize(node) === null) return t("details.sizeUnknown");
  return node.folder_size_at ? t("details.sizeAt", { when: formatDateTime(node.folder_size_at, locale) }) : undefined;
}

export interface SelectionSize {
  selectionBytes: number;
  /** Some selected folder has no known size, so the total is a lower bound. */
  selectionPartial: boolean;
}

/**
 * Total of the selected items. Search and flat pages can select a folder
 * together with something inside it; `parent_path` keeps that counted once.
 */
export function selectionSize(items: (DriveNode & { parent_path?: string })[]): SelectionSize {
  const counted = new Set<string>();
  for (const n of items) {
    if (n.kind === "dir" && n.parent_path && nodeSize(n) !== null) {
      counted.add(`${n.parent_path === "/" ? "" : n.parent_path}/${n.name}`);
    }
  }
  const isInsideCounted = (path = "") => {
    if (counted.size === 0) return false;
    for (let p = path; p.length > 1; p = p.slice(0, p.lastIndexOf("/"))) if (counted.has(p)) return true;
    return false;
  };
  let selectionBytes = 0;
  let selectionPartial = false;
  for (const n of items) {
    if (isInsideCounted(n.parent_path)) continue;
    const size = nodeSize(n);
    if (size === null) selectionPartial = true;
    else selectionBytes += size;
  }
  return { selectionBytes, selectionPartial };
}
