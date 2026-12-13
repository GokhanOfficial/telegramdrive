import { useRef, useState, type DragEvent } from "react";
import type { DriveNode, Id } from "@/api/types";
import { useEnqueueUploads } from "@/upload/UploadProvider";
import { entriesFromDrop, hasFiles } from "@/upload/collect";
import { useNodeActions } from "./actions";

/** MIME type of an internal drag of drive nodes. */
export const NODE_MIME = "application/x-tgd-nodes";

type Dragged = Pick<DriveNode, "id" | "name" | "parent_id" | "kind">[];
// dataTransfer.getData() is unreadable during dragover, so the dragged
// selection is also kept here for validation (e.g. no folder into itself).
let dragging: Dragged = [];

export function startNodeDrag(e: DragEvent, items: Dragged, label: string): void {
  dragging = items;
  e.dataTransfer.effectAllowed = "copyMove";
  e.dataTransfer.setData(NODE_MIME, JSON.stringify(items.map((i) => i.id)));
  e.dataTransfer.setData("text/plain", items.map((i) => i.name).join("\n"));
  // A compact drag image: "3 items" chip instead of the whole row.
  const chip = document.createElement("div");
  chip.textContent = label;
  chip.style.cssText =
    "position:fixed;top:-100px;left:-100px;padding:6px 10px;border-radius:8px;font:500 13px 'IBM Plex Sans',sans-serif;background:var(--accent);color:var(--accent-ink);box-shadow:var(--shadow-pop)";
  document.body.appendChild(chip);
  e.dataTransfer.setDragImage(chip, -8, -8);
  setTimeout(() => chip.remove(), 0);
}

export function endNodeDrag(): void {
  dragging = [];
}

function isNodeDrag(e: DragEvent): boolean {
  return Array.from(e.dataTransfer.types).includes(NODE_MIME);
}

/**
 * Makes an element a drop target for a folder: internal node drags move
 * (Ctrl/Alt copies), external files upload into it.
 */
export function useFolderDrop(folder: { id: Id; name: string } | null, opts: { files?: boolean } = {}) {
  const [over, setOver] = useState(false);
  const depth = useRef(0);
  const actions = useNodeActions();
  const uploads = useEnqueueUploads();
  const acceptFiles = opts.files ?? true;

  const accepts = (e: DragEvent) => {
    if (!folder) return false;
    if (isNodeDrag(e)) return !dragging.some((d) => d.id === folder.id);
    return acceptFiles && hasFiles(e.dataTransfer);
  };

  return {
    over,
    props: {
      onDragEnter(e: DragEvent) {
        if (!accepts(e)) return;
        e.preventDefault();
        e.stopPropagation();
        depth.current++;
        setOver(true);
      },
      onDragOver(e: DragEvent) {
        if (!accepts(e)) return;
        e.preventDefault();
        e.stopPropagation();
        e.dataTransfer.dropEffect = isNodeDrag(e) ? (e.ctrlKey || e.altKey ? "copy" : "move") : "copy";
      },
      onDragLeave(e: DragEvent) {
        if (!folder) return;
        e.stopPropagation();
        depth.current = Math.max(0, depth.current - 1);
        if (depth.current === 0) setOver(false);
      },
      async onDrop(e: DragEvent) {
        if (!accepts(e) || !folder) return;
        e.preventDefault();
        e.stopPropagation();
        depth.current = 0;
        setOver(false);
        if (isNodeDrag(e)) {
          const items = dragging;
          dragging = [];
          if (items.length === 0) return;
          if (e.ctrlKey || e.altKey) await actions.copy(items, folder.id, folder.name);
          else await actions.move(items, folder.id, folder.name);
          return;
        }
        const entries = await entriesFromDrop(e.dataTransfer, folder.id);
        if (entries.length) await uploads(entries);
      },
    },
  };
}
