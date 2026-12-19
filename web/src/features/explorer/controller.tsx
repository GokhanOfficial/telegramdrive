import {
  Archive,
  ArchiveRestore,
  ClipboardPaste,
  Copy,
  Download,
  Eye,
  EyeOff,
  FileArchive,
  FolderInput,
  FolderOpen,
  FolderPlus,
  FilePlus,
  FolderUp,
  Info,
  PackageOpen,
  Pencil,
  Scissors,
  Send,
  SquareCheck,
  Star,
  StarOff,
  Trash2,
  Upload,
} from "lucide-react";
import { useCallback, useState, type KeyboardEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { DriveNode, Id } from "@/api/types";
import { clipboard, commands, useClipboard } from "@/app/commands";
import { toast } from "@/components/ui/toast";
import type { MenuEntry } from "@/components/ui/overlays";
import { CompressDialog, ExtractDialog } from "@/features/archive/ArchiveDialogs";
import { mediaKind } from "@/features/preview/media";
import { noteFileName } from "@/features/preview/markdownFormat";
import { isExtractable } from "@/lib/archiveName";
import { modKey } from "@/lib/media";
import { emptySelection, selectAll, type Selection } from "@/lib/selection";
import { downloadNodes, useNodeActions } from "./actions";
import { MoveCopyDialog, NameDialog } from "./dialogs";

/**
 * Shared behaviour for every node listing: selection, menus, keyboard
 * shortcuts, clipboard and the rename / new folder / move / copy dialogs.
 * `folder` is the listed folder (explorer) or null (search, recent).
 */
export function useBrowserController<T extends DriveNode>({
  folder,
  items,
  onOpen,
  onToggleDetails,
  onPreview,
}: {
  folder: { id: Id; name: string } | null;
  items: T[];
  onOpen: (n: T) => void;
  onPreview: (n: T, opts?: { edit?: boolean }) => void;
  onToggleDetails: () => void;
}) {
  const { t } = useTranslation();
  const actions = useNodeActions();
  const clip = useClipboard();
  const [selection, setSelection] = useState<Selection>(emptySelection);
  const [rename, setRename] = useState<T | null>(null);
  const [newFolder, setNewFolder] = useState(false);
  const [newNote, setNewNote] = useState(false);
  const [transfer, setTransfer] = useState<{ mode: "move" | "copy"; items: T[] } | null>(null);
  const [extract, setExtract] = useState<T | null>(null);
  const [compress, setCompress] = useState<T[] | null>(null);

  const setClipboard = useCallback(
    (mode: "copy" | "cut", targets: T[]) => {
      if (!targets.length) return;
      clipboard.set({ mode, ids: targets.map((n) => n.id), names: targets.map((n) => n.name), kinds: targets.map((n) => n.kind), from: targets[0]!.parent_id ?? "0" });
      toast.info(
        t(mode === "copy" ? "clipboard.copied" : "clipboard.cut", { count: targets.length }),
        { duration: 2500 },
      );
    },
    [t],
  );

  const paste = useCallback(
    async (target: { id: Id; name: string }) => {
      const c = clipboard.get();
      if (!c) return;
      const list = c.ids.map((id, i) => ({ id, name: c.names[i] ?? "", kind: c.kinds?.[i] ?? ("file" as const), parent_id: c.from }));
      if (c.mode === "cut") {
        if (await actions.move(list, target.id, target.name)) clipboard.set(null);
      } else {
        await actions.copy(list, target.id, target.name);
      }
    },
    [actions],
  );

  const menuFor = useCallback(
    (targets: T[]): MenuEntry[] => {
      const one = targets.length === 1 ? targets[0]! : null;
      const entries: MenuEntry[] = [];
      if (one?.kind === "dir") {
        entries.push({ key: "open", label: t("actions.open"), icon: <FolderOpen className="size-4" />, onSelect: () => onOpen(one) });
      }
      if (one && mediaKind(one)) {
        entries.push({ key: "preview", label: t("actions.preview"), icon: <Eye className="size-4" />, onSelect: () => onPreview(one) });
      }
      entries.push({
        key: "download",
        label: targets.length > 1 || one?.kind === "dir" ? t("actions.downloadZip") : t("actions.download"),
        icon: <Download className="size-4" />,
        onSelect: () => downloadNodes(targets),
      });
      if (one && isExtractable(one)) {
        entries.push({ key: "extract", label: t("archiveJobs.extractHere"), icon: <PackageOpen className="size-4" />, onSelect: () => setExtract(one) });
      }
      if (targets.length) {
        entries.push({ key: "compress", label: t("archiveJobs.compressZip"), icon: <FileArchive className="size-4" />, onSelect: () => setCompress(targets) });
      }
      entries.push("separator");
      if (one) {
        entries.push({ key: "rename", label: t("actions.rename"), icon: <Pencil className="size-4" />, shortcut: "F2", onSelect: () => setRename(one) });
      }
      entries.push(
        { key: "move", label: t("actions.moveTo"), icon: <FolderInput className="size-4" />, onSelect: () => setTransfer({ mode: "move", items: targets }) },
        { key: "copyTo", label: t("actions.copyTo"), icon: <Copy className="size-4" />, onSelect: () => setTransfer({ mode: "copy", items: targets }) },
        "separator",
        { key: "cut", label: t("actions.cut"), icon: <Scissors className="size-4" />, shortcut: `${modKey}+X`, onSelect: () => setClipboard("cut", targets) },
        { key: "copy", label: t("actions.copy"), icon: <Copy className="size-4" />, shortcut: `${modKey}+C`, onSelect: () => setClipboard("copy", targets) },
      );
      if (one?.kind === "dir" && clip) {
        entries.push({
          key: "pasteInto",
          label: t("actions.pasteInto"),
          icon: <ClipboardPaste className="size-4" />,
          onSelect: () => void paste({ id: one.id, name: one.name }),
        });
      }
      const allStarred = targets.every((n) => n.is_starred);
      const allArchived = targets.every((n) => n.is_archived);
      const allHidden = targets.every((n) => n.is_hidden);
      entries.push(
        "separator",
        {
          key: "star",
          label: allStarred ? t("actions.unstar") : t("actions.star"),
          icon: allStarred ? <StarOff className="size-4" /> : <Star className="size-4" />,
          onSelect: () => void actions.setFlags(targets, { is_starred: !allStarred }),
        },
        {
          key: "archive",
          label: allArchived ? t("actions.unarchive") : t("actions.archive"),
          icon: allArchived ? <ArchiveRestore className="size-4" /> : <Archive className="size-4" />,
          onSelect: () => void actions.setFlags(targets, { is_archived: !allArchived }),
        },
        {
          key: "hide",
          label: allHidden ? t("actions.unhide") : t("actions.hide"),
          icon: allHidden ? <Eye className="size-4" /> : <EyeOff className="size-4" />,
          onSelect: () => void actions.setFlags(targets, { is_hidden: !allHidden }),
        },
        "separator",
        { key: "details", label: t("actions.details"), icon: <Info className="size-4" />, shortcut: "I", onSelect: onToggleDetails },
        {
          key: "trash",
          label: t("actions.trash"),
          icon: <Trash2 className="size-4" />,
          shortcut: "Del",
          danger: true,
          onSelect: () => void actions.moveToTrash(targets),
        },
      );
      return entries;
    },
    [t, onOpen, onPreview, setClipboard, clip, paste, onToggleDetails, actions],
  );

  const backgroundMenu: MenuEntry[] | undefined = folder
    ? [
        { key: "new", label: t("nav.newFolder"), icon: <FolderPlus className="size-4" />, onSelect: () => setNewFolder(true) },
        { key: "newNote", label: t("nav.newNote"), icon: <FilePlus className="size-4" />, onSelect: () => setNewNote(true) },
        { key: "upFiles", label: t("nav.uploadFiles"), icon: <Upload className="size-4" />, onSelect: () => commands.emit("upload-files") },
        { key: "upDir", label: t("nav.uploadFolder"), icon: <FolderUp className="size-4" />, onSelect: () => commands.emit("upload-folder") },
        { key: "tgImport", label: t("nav.telegramImport"), icon: <Send className="size-4" />, onSelect: () => commands.emit("telegram-import") },
        "separator",
        {
          key: "paste",
          label: clip ? t("actions.pasteCount", { count: clip.ids.length }) : t("actions.paste"),
          icon: <ClipboardPaste className="size-4" />,
          shortcut: `${modKey}+V`,
          disabled: !clip,
          onSelect: () => void paste(folder),
        },
        {
          key: "all",
          label: t("actions.selectAll"),
          icon: <SquareCheck className="size-4" />,
          shortcut: `${modKey}+A`,
          onSelect: () => setSelection(selectAll(items.map((n) => n.id))),
        },
      ]
    : undefined;

  const onShortcut = useCallback(
    (e: KeyboardEvent, selected: T[]): boolean => {
      const mod = e.ctrlKey || e.metaKey;
      const key = e.key.toLowerCase();
      if (e.key === "F2" && selected.length === 1) {
        setRename(selected[0]!);
        return true;
      }
      if ((e.key === "Delete" || (e.key === "Backspace" && e.metaKey)) && selected.length) {
        void actions.moveToTrash(selected);
        return true;
      }
      if (mod && key === "c" && selected.length) {
        setClipboard("copy", selected);
        return true;
      }
      if (mod && key === "x" && selected.length) {
        setClipboard("cut", selected);
        return true;
      }
      if (mod && key === "v" && folder) {
        void paste(folder);
        return true;
      }
      if (!mod && !e.altKey && key === "i") {
        onToggleDetails();
        return true;
      }
      if (mod && key === "d" && selected.length) {
        downloadNodes(selected);
        return true;
      }
      return false;
    },
    [actions, setClipboard, paste, folder, onToggleDetails],
  );

  const dialogs: ReactNode = (
    <>
      <NameDialog
        open={!!rename}
        onOpenChange={(o) => !o && setRename(null)}
        title={t("actions.renameTitle")}
        submitLabel={t("actions.rename")}
        initial={rename?.name ?? ""}
        selectStem={rename?.kind === "file"}
        onSubmit={(name) => (rename ? actions.rename(rename, name) : Promise.resolve(false))}
      />
      {folder && (
        <NameDialog
          open={newFolder}
          onOpenChange={setNewFolder}
          title={t("nav.newFolder")}
          submitLabel={t("common.create")}
          initial={t("names.newFolderDefault")}
          onSubmit={async (name) => !!(await actions.mkdir(folder.id, name))}
        />
      )}
      {folder && (
        <NameDialog
          open={newNote}
          onOpenChange={setNewNote}
          title={t("nav.newNote")}
          submitLabel={t("common.create")}
          initial={t("names.newNoteDefault")}
          selectStem
          allowInitial
          onSubmit={async (name) => {
            const made = await actions.createFile(folder.id, noteFileName(name));
            // The note opens in the editor once the refreshed listing has it.
            if (made) onPreview(made as T, { edit: true });
            return !!made;
          }}
        />
      )}
      <ExtractDialog node={extract} onOpenChange={(o) => !o && setExtract(null)} />
      <CompressDialog
        items={compress}
        parentId={folder?.id ?? compress?.[0]?.parent_id ?? "0"}
        folderName={folder?.name}
        onOpenChange={(o) => !o && setCompress(null)}
      />
      <MoveCopyDialog
        open={!!transfer}
        onOpenChange={(o) => !o && setTransfer(null)}
        mode={transfer?.mode ?? "move"}
        items={transfer?.items ?? []}
        startAt={folder?.id ?? transfer?.items[0]?.parent_id ?? "0"}
      />
    </>
  );

  return {
    selection,
    setSelection,
    menuFor,
    backgroundMenu,
    onShortcut,
    dialogs,
    openNewFolder: () => setNewFolder(true),
    openNewNote: () => setNewNote(true),
    openTransfer: (mode: "move" | "copy", targets: T[]) => setTransfer({ mode, items: targets }),
    actions,
  };
}
