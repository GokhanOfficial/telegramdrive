import { useQuery } from "@tanstack/react-query";
import { ChevronRight, FolderPlus, HardDrive } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { nodes } from "@/api/endpoints";
import type { DriveNode, Id } from "@/api/types";
import { FolderGlyph } from "@/components/FileIcon";
import { Button, Input, Spinner } from "@/components/ui/controls";
import { Dialog } from "@/components/ui/overlays";
import { useSubfolders } from "@/app/FolderTree";
import { cn } from "@/lib/cn";
import { splitExt } from "@/lib/format";
import { nameProblem, useNodeActions } from "./actions";

/** New-folder and rename dialog; on rename the stem is preselected. */
export function NameDialog({
  open,
  onOpenChange,
  title,
  submitLabel,
  initial = "",
  selectStem,
  allowInitial,
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (o: boolean) => void;
  title: string;
  submitLabel: string;
  initial?: string;
  selectStem?: boolean;
  /** Submitting the suggested name is fine (creating, as opposed to renaming). */
  allowInitial?: boolean;
  onSubmit: (name: string) => Promise<boolean>;
}) {
  const { t } = useTranslation();
  const [name, setName] = useState(initial);
  const [busy, setBusy] = useState(false);
  const [touched, setTouched] = useState(false);
  const ref = useRef<HTMLInputElement>(null);

  useEffect(() => {
    if (!open) return;
    setName(initial);
    setTouched(false);
    const id = requestAnimationFrame(() => {
      const el = ref.current;
      if (!el) return;
      el.focus();
      if (selectStem) el.setSelectionRange(0, splitExt(initial)[0].length);
      else el.select();
    });
    return () => cancelAnimationFrame(id);
  }, [open, initial, selectStem]);

  const problem = nameProblem(name);
  const error = touched && problem ? t(`names.${problem}`) : null;
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={title}
      width="sm"
      onSubmit={async () => {
        setTouched(true);
        if (problem || (name === initial && !allowInitial)) {
          if (name === initial && !problem) onOpenChange(false);
          return;
        }
        setBusy(true);
        const ok = await onSubmit(name.trim() === name ? name : name.trim());
        setBusy(false);
        if (ok) onOpenChange(false);
      }}
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy}>
            {submitLabel}
          </Button>
        </>
      }
    >
      <Input
        ref={ref}
        value={name}
        onChange={(e) => {
          setName(e.target.value);
          setTouched(true);
        }}
        aria-label={t("browser.name")}
        aria-invalid={!!error}
        spellCheck={false}
        autoComplete="off"
      />
      {error && <p className="mt-2 text-xs text-danger">{error}</p>}
    </Dialog>
  );
}

/** Folder picker for Move to… / Copy to…. */
export function MoveCopyDialog({
  open,
  onOpenChange,
  mode,
  items,
  startAt,
}: {
  open: boolean;
  onOpenChange: (o: boolean) => void;
  mode: "move" | "copy";
  items: DriveNode[];
  startAt: Id;
}) {
  const { t } = useTranslation();
  const actions = useNodeActions();
  const [at, setAt] = useState<Id>(startAt);
  const [busy, setBusy] = useState(false);
  const [creating, setCreating] = useState(false);
  const [newName, setNewName] = useState("");

  useEffect(() => {
    if (open) {
      setAt(startAt);
      setCreating(false);
    }
  }, [open, startAt]);

  const here = useQuery({
    queryKey: ["node", at],
    queryFn: ({ signal }) => nodes.get(at, signal),
    enabled: open,
  });
  const subs = useSubfolders(at, open);
  const path = here.data ? [...here.data.path, ...(at === "0" ? [] : [{ id: here.data.id, name: here.data.name }])] : [];
  const selectedIds = new Set(items.map((i) => i.id));
  // Moving a folder into itself or below it is a cycle; the server rejects it too.
  const insideSelection = path.some((p) => selectedIds.has(p.id));
  const sameParent = mode === "move" && items.every((i) => (i.parent_id ?? "0") === at);
  const disabled = insideSelection || sameParent || here.isPending;
  const targetName = at === "0" ? t("nav.myFiles") : (here.data?.name ?? "");

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      width="md"
      title={
        items.length === 1
          ? t(mode === "move" ? "move.titleOne" : "copy.titleOne", { name: items[0]!.name })
          : t(mode === "move" ? "move.title" : "copy.title", { count: items.length })
      }
      footer={
        <>
          <Button variant="ghost" icon={<FolderPlus className="size-4" />} className="mr-auto" onClick={() => setCreating(true)}>
            {t("nav.newFolder")}
          </Button>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          <Button
            variant="primary"
            loading={busy}
            disabled={disabled}
            onClick={async () => {
              setBusy(true);
              const ok =
                mode === "move" ? await actions.move(items, at, targetName) : await actions.copy(items, at, targetName);
              setBusy(false);
              if (ok) onOpenChange(false);
            }}
          >
            {mode === "move" ? t("move.here") : t("copy.here")}
          </Button>
        </>
      }
    >
      <nav className="flex min-h-8 flex-wrap items-center gap-0.5 text-sm" aria-label={t("browser.breadcrumb")}>
        <button type="button" onClick={() => setAt("0")} className="inline-flex items-center gap-1.5 rounded-md px-1.5 py-1 text-ink-2 hover:bg-hover hover:text-ink">
          <HardDrive className="size-4" /> {t("nav.myFiles")}
        </button>
        {path
          .filter((p) => p.id !== "0")
          .map((p, i, arr) => (
            <span key={p.id} className="inline-flex items-center">
              <ChevronRight className="size-3.5 text-ink-3" />
              <button
                type="button"
                onClick={() => setAt(p.id)}
                className={cn("max-w-40 truncate rounded-md px-1.5 py-1 hover:bg-hover", i === arr.length - 1 ? "font-medium text-ink" : "text-ink-2")}
              >
                {p.name}
              </button>
            </span>
          ))}
      </nav>
      <div className="scroll-thin mt-2 h-64 overflow-y-auto rounded-lg border border-line bg-paper p-1">
        {creating && (
          <form
            className="flex items-center gap-2 p-1"
            onSubmit={async (e) => {
              e.preventDefault();
              if (nameProblem(newName)) return;
              const made = await actions.mkdir(at, newName);
              if (made) {
                setCreating(false);
                setNewName("");
                setAt(made.id);
              }
            }}
          >
            <FolderGlyph size={18} />
            <Input
              autoFocus
              value={newName}
              onChange={(e) => setNewName(e.target.value)}
              placeholder={t("names.newFolderPlaceholder")}
              className="h-8"
              onKeyDown={(e) => {
                if (e.key === "Escape") {
                  e.stopPropagation();
                  setCreating(false);
                }
              }}
            />
            <Button type="submit" size="sm" variant="primary">
              {t("common.create")}
            </Button>
          </form>
        )}
        {subs.isPending && (
          <div className="flex h-full items-center justify-center">
            <Spinner />
          </div>
        )}
        {subs.data?.length === 0 && !creating && (
          <p className="flex h-full items-center justify-center text-sm text-ink-3">{t("move.noFolders")}</p>
        )}
        {subs.data?.map((d) => {
          const blocked = selectedIds.has(d.id);
          return (
            <button
              key={d.id}
              type="button"
              disabled={blocked}
              onClick={() => setAt(d.id)}
              className="flex h-9 w-full items-center gap-2.5 rounded-md px-2 text-left text-sm hover:bg-hover disabled:opacity-40"
            >
              <FolderGlyph size={18} />
              <span className="flex-1 truncate">{d.name}</span>
              {d.has_subdirs && <ChevronRight className="size-4 text-ink-3" />}
            </button>
          );
        })}
      </div>
      <p className="mt-2 min-h-5 text-xs text-ink-2">
        {insideSelection ? t("move.inside") : sameParent ? t("move.same") : t(mode === "move" ? "move.into" : "copy.into", { name: targetName })}
      </p>
    </Dialog>
  );
}
