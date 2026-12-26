import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useMemo } from "react";
import { useTranslation } from "react-i18next";
import { isApiError } from "@/api/client";
import { downloads, nodes, trash, uploads } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { ConflictPolicy, DriveNode, Id, NodeFlagsPatch } from "@/api/types";
import { invalidateAndBroadcast } from "@/app/tabSync";
import { toast } from "@/components/ui/toast";
import { resolveConflicts } from "./conflictPrompt";

/** Query keys touched by tree mutations; listing caches are cheap to refetch. */
const TREE_KEYS = [["starred"], ["archived"], ["hidden"], ["children"], ["tree"], ["node"], ["search"], ["recent"], ["trash"], ["me"], ["storage"]] as const;

export function useInvalidateTree() {
  const qc = useQueryClient();
  return useCallback(() => {
    invalidateAndBroadcast(qc, TREE_KEYS);
  }, [qc]);
}

/** Starts a browser download without leaving the page. */
export function startDownload(url: string, name?: string): void {
  const a = document.createElement("a");
  a.href = url;
  if (name) a.download = name;
  a.rel = "noopener";
  document.body.appendChild(a);
  a.click();
  a.remove();
}

export function downloadNodes(items: Pick<DriveNode, "id" | "kind" | "name">[]): void {
  if (items.length === 0) return;
  const only = items[0]!;
  if (items.length === 1 && only.kind === "file") startDownload(downloads.fileUrl(only.id), only.name);
  else startDownload(downloads.zipUrl(items.map((i) => i.id)));
}

export function useNodeActions() {
  const { t } = useTranslation();
  const invalidate = useInvalidateTree();

  const fail = useCallback((e: unknown) => toast.error(errorMessage(e, t)), [t]);

  const restore = useCallback(
    async (ids: Id[]) => {
      try {
        await trash.restore(ids);
        toast.success(t("toast.restored", { count: ids.length }));
      } catch (e) {
        fail(e);
      } finally {
        invalidate();
      }
    },
    [fail, invalidate, t],
  );

  /**
   * Runs move/copy for `items` into `target` after resolving name conflicts.
   * Returns null when the user cancels, else the number of items processed and
   * skipped. Each distinct policy becomes one request; non-conflicting items
   * ride along with the first one.
   */
  const transfer = useCallback(
    async (kind: "move" | "copy", items: Pick<DriveNode, "id" | "name" | "kind">[], target: Id) => {
      const decisions = await resolveConflicts(
        target,
        items.map((i) => ({ name: i.name, kind: i.kind })),
      );
      if (decisions === null) return null;
      const send = items.filter((i) => decisions.get(i.name) !== "skip");
      const groups = new Map<ConflictPolicy | undefined, Id[]>();
      const policies = new Set<ConflictPolicy>();
      for (const i of send) {
        const d = decisions.get(i.name);
        if (d === "replace" || d === "keep_both") policies.add(d);
      }
      const free = policies.size ? [...policies][0] : undefined;
      for (const i of send) {
        const p = decisions.get(i.name) ?? free;
        groups.set(p, [...(groups.get(p) ?? []), i.id]);
      }
      let skipped = items.length - send.length;
      const done: Id[] = [];
      for (const [policy, ids] of groups) {
        const res = await (kind === "move" ? nodes.move(ids, target, policy) : nodes.copy(ids, target, policy));
        const server = new Set(res.skipped ?? []);
        skipped += server.size;
        done.push(...ids.filter((id) => !server.has(id)));
      }
      return { done, skipped, replaced: policies.has("replace") };
    },
    [],
  );

  const skippedNote = useCallback((n: number) => (n > 0 ? ` · ${t("conflict.skippedSuffix", { count: n })}` : ""), [t]);

  const move = useCallback(
    async (items: Pick<DriveNode, "id" | "name" | "kind" | "parent_id">[], target: Id, targetName: string, undo = true) => {
      const moving = items.filter((i) => i.id !== target && i.parent_id !== target);
      if (moving.length === 0) return false;
      try {
        const r = await transfer("move", moving, target);
        if (!r) return false;
        if (r.done.length === 0) {
          toast.info(t("toast.allSkipped"));
          return true;
        }
        const movedItems = moving.filter((i) => r.done.includes(i.id));
        const from = movedItems[0]!.parent_id ?? "0";
        const sameSource = movedItems.every((i) => (i.parent_id ?? "0") === from);
        toast.success(
          (movedItems.length === 1
            ? t("toast.movedOne", { name: movedItems[0]!.name, target: targetName })
            : t("toast.moved", { count: movedItems.length, target: targetName })) + skippedNote(r.skipped),
          // A replaced item cannot be brought back by moving, so no undo then.
          undo && sameSource && !r.replaced
            ? {
                action: {
                  label: t("common.undo"),
                  onClick: () => {
                    void nodes.move(r.done, from).then(invalidate, fail);
                  },
                },
              }
            : undefined,
        );
        return true;
      } catch (e) {
        fail(e);
        return false;
      } finally {
        invalidate();
      }
    },
    [fail, invalidate, t, transfer, skippedNote],
  );

  const copy = useCallback(
    async (items: Pick<DriveNode, "id" | "name" | "kind" | "parent_id">[], target: Id, targetName: string) => {
      try {
        // Pasting into the folder an item already lives in is a duplicate, not a conflict.
        const external = items.filter((i) => i.parent_id !== target);
        const inPlace = items.filter((i) => i.parent_id === target);
        let skipped = 0;
        let count = 0;
        if (inPlace.length) {
          await nodes.copy(
            inPlace.map((i) => i.id),
            target,
            "keep_both",
          );
          count += inPlace.length;
        }
        if (external.length) {
          const r = await transfer("copy", external, target);
          if (!r) return false;
          skipped = r.skipped;
          count += r.done.length;
        }
        if (count === 0) {
          toast.info(t("toast.allSkipped"));
          return true;
        }
        toast.success(
          (count === 1 && items.length === 1
            ? t("toast.copiedOne", { name: items[0]!.name, target: targetName })
            : t("toast.copied", { count, target: targetName })) + skippedNote(skipped),
        );
        return true;
      } catch (e) {
        // A queued Telegram copy is not a failure: the job finishes it.
        if (isApiError(e, "copy_pending")) {
          toast.info(t("toast.copyQueued"));
          return true;
        }
        fail(e);
        return false;
      } finally {
        invalidate();
      }
    },
    [fail, invalidate, t, transfer, skippedNote],
  );

  const moveToTrash = useCallback(
    async (items: Pick<DriveNode, "id" | "name">[]) => {
      if (items.length === 0) return;
      const ids = items.map((i) => i.id);
      try {
        await nodes.trash(ids);
        toast.success(
          items.length === 1 ? t("toast.trashedOne", { name: items[0]!.name }) : t("toast.trashed", { count: items.length }),
          { action: { label: t("common.undo"), onClick: () => void restore(ids) } },
        );
      } catch (e) {
        fail(e);
      } finally {
        invalidate();
      }
    },
    [fail, invalidate, restore, t],
  );

  const rename = useCallback(
    async (item: Pick<DriveNode, "id">, name: string) => {
      try {
        await nodes.rename(item.id, name);
        return true;
      } catch (e) {
        fail(e);
        return false;
      } finally {
        invalidate();
      }
    },
    [fail, invalidate],
  );

  const mkdir = useCallback(
    async (parent: Id, name: string): Promise<DriveNode | null> => {
      try {
        return await nodes.mkdir({ parent_id: parent, name });
      } catch (e) {
        fail(e);
        return null;
      } finally {
        invalidate();
      }
    },
    [fail, invalidate],
  );

  /** Creates an empty file (a 0-byte upload completes at once). */
  const createFile = useCallback(
    async (parent: Id, name: string): Promise<DriveNode | null> => {
      try {
        const res = await uploads.create({ parent_id: parent, name, size: 0, mtime: Math.floor(Date.now() / 1000) });
        return res.status === "completed" ? res.node : null;
      } catch (e) {
        fail(e);
        return null;
      } finally {
        invalidate();
      }
    },
    [fail, invalidate],
  );

  const setFlags = useCallback(
    async (items: Pick<DriveNode, "id">[], flags: NodeFlagsPatch) => {
      if (items.length === 0) return false;
      const key =
        flags.is_starred !== undefined
          ? flags.is_starred
            ? "starred"
            : "unstarred"
          : flags.is_archived !== undefined
            ? flags.is_archived
              ? "archived"
              : "unarchived"
            : flags.is_hidden
              ? "hidden"
              : "unhidden";
      try {
        await nodes.setFlags(
          items.map((i) => i.id),
          flags,
        );
        toast.success(t(`toast.flag.${key}`, { count: items.length }));
        return true;
      } catch (e) {
        fail(e);
        return false;
      } finally {
        invalidate();
      }
    },
    [fail, invalidate, t],
  );

  return useMemo(
    () => ({ setFlags, move, copy, moveToTrash, rename, mkdir, createFile, restore, invalidate }),
    [setFlags, move, copy, moveToTrash, rename, mkdir, createFile, restore, invalidate],
  );
}

/** Validates a file or folder name like the server's caption rules (subset). */
export function nameProblem(name: string): "empty" | "slash" | "dots" | null {
  const trimmed = name.trim();
  if (!trimmed) return "empty";
  if (name.includes("/") || name.includes("\\")) return "slash";
  if (name === "." || name === "..") return "dots";
  return null;
}
