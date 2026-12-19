import { useSyncExternalStore } from "react";
import type { Id, NodeKind } from "@/api/types";

// Small app-wide stores shared by the shell and the explorer.

function store<T>(initial: T) {
  let value = initial;
  const listeners = new Set<() => void>();
  return {
    get: () => value,
    set(next: T) {
      if (Object.is(next, value)) return;
      value = next;
      listeners.forEach((l) => l());
    },
    subscribe(fn: () => void) {
      listeners.add(fn);
      return () => {
        listeners.delete(fn);
      };
    },
  };
}

/** Folder the explorer is showing; "New" actions target it. */
export const currentFolder = store<Id>("0");
export const useCurrentFolder = () => useSyncExternalStore(currentFolder.subscribe, currentFolder.get);

export type ClipboardState = { mode: "copy" | "cut"; ids: Id[]; names: string[]; kinds?: NodeKind[]; from: Id } | null;
export const clipboard = store<ClipboardState>(null);
export const useClipboard = () => useSyncExternalStore(clipboard.subscribe, clipboard.get);

type Command = "new-folder" | "new-note" | "upload-files" | "upload-folder" | "telegram-import";
const commandListeners = new Set<(c: Command) => void>();
export const commands = {
  emit(c: Command) {
    commandListeners.forEach((l) => l(c));
  },
  on(fn: (c: Command) => void) {
    commandListeners.add(fn);
    return () => {
      commandListeners.delete(fn);
    };
  },
};

/** Whether the desktop transfers panel is shown. */
export const dockVisible = store(true);
export const useDockVisible = () => useSyncExternalStore(dockVisible.subscribe, dockVisible.get);

/** Whether the archive jobs panel is shown; starting a job brings it back. */
export const archiveDockVisible = store(true);
export const useArchiveDockVisible = () => useSyncExternalStore(archiveDockVisible.subscribe, archiveDockVisible.get);
