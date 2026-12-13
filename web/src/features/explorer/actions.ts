import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useMemo } from "react";
import { useTranslation } from "react-i18next";
import { isApiError } from "@/api/client";
import { downloads, nodes, trash, uploads } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { DriveNode, Id, NodeFlagsPatch } from "@/api/types";
import { toast } from "@/components/ui/toast";

/** Query keys touched by tree mutations; listing caches are cheap to refetch. */
const TREE_KEYS = [["starred"], ["archived"], ["hidden"], ["children"], ["tree"], ["node"], ["search"], ["recent"], ["trash"], ["me"], ["storage"]] as const;

export function useInvalidateTree() {
  const qc = useQueryClient();
  return useCallback(() => {
    for (const key of TREE_KEYS) void qc.invalidateQueries({ queryKey: key });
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

  const move = useCallback(
    async (items: Pick<DriveNode, "id" | "name" | "parent_id">[], target: Id, targetName: string, undo = true) => {
      const moving = items.filter((i) => i.id !== target && i.parent_id !== target);
      if (moving.length === 0) return false;
      try {
        await nodes.move(
          moving.map((i) => i.id),
          target,
        );
        const from = moving[0]!.parent_id ?? "0";
        const sameSource = moving.every((i) => (i.parent_id ?? "0") === from);
        toast.success(
          moving.length === 1
            ? t("toast.movedOne", { name: moving[0]!.name, target: targetName })
            : t("toast.moved", { count: moving.length, target: targetName }),
          undo && sameSource
            ? {
                action: {
                  label: t("common.undo"),
                  onClick: () => {
                    void nodes
                      .move(
                        moving.map((i) => i.id),
                        from,
                      )
                      .then(invalidate, fail);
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
    [fail, invalidate, t],
  );

  const copy = useCallback(
    async (items: Pick<DriveNode, "id" | "name">[], target: Id, targetName: string) => {
      try {
        await nodes.copy(
          items.map((i) => i.id),
          target,
        );
        toast.success(
          items.length === 1
            ? t("toast.copiedOne", { name: items[0]!.name, target: targetName })
            : t("toast.copied", { count: items.length, target: targetName }),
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
    [fail, invalidate, t],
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
