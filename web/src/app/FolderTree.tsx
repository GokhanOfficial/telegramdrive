import { useQuery } from "@tanstack/react-query";
import { ChevronRight } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { NavLink } from "react-router";
import { nodes } from "@/api/endpoints";
import type { DriveNode, Id } from "@/api/types";
import { FolderGlyph } from "@/components/FileIcon";
import { Spinner } from "@/components/ui/controls";
import { useFolderDrop } from "@/features/explorer/dnd";
import { cn } from "@/lib/cn";
import { readPref, writePref } from "@/lib/storage";

const EXPANDED_KEY = "tgd.tree.expanded";

async function allDirs(parent: Id, signal: AbortSignal): Promise<DriveNode[]> {
  const out: DriveNode[] = [];
  let cursor: string | null = null;
  // Folder counts are small; cap the tree at 2,000 children per folder.
  do {
    const page = await nodes.children(parent, { sort: "name", order: "asc", kind: "dir", limit: 500, cursor }, signal);
    out.push(...page.items);
    cursor = page.next_cursor;
  } while (cursor && out.length < 2000);
  return out;
}

export function useSubfolders(parent: Id, enabled = true) {
  return useQuery({
    queryKey: ["tree", parent],
    queryFn: ({ signal }) => allDirs(parent, signal),
    enabled,
    staleTime: 30_000,
  });
}

function TreeNode({
  node,
  depth,
  expanded,
  toggle,
  activePath,
  onNavigate,
}: {
  node: DriveNode;
  depth: number;
  expanded: Set<Id>;
  toggle: (id: Id, open?: boolean) => void;
  activePath: Set<Id>;
  onNavigate?: () => void;
}) {
  const { t } = useTranslation();
  const open = expanded.has(node.id);
  const children = useSubfolders(node.id, open && node.has_subdirs);
  const drop = useFolderDrop({ id: node.id, name: node.name });
  return (
    <li role="treeitem" aria-expanded={node.has_subdirs ? open : undefined}>
      <div
        {...drop.props}
        className={cn(
          "group relative flex h-8 items-center rounded-md pr-2 transition-colors",
          drop.over && "bg-accent-soft ring-1 ring-accent ring-inset",
        )}
        style={{ paddingLeft: 6 + depth * 14 }}
      >
        <button
          type="button"
          tabIndex={-1}
          aria-label={open ? t("tree.collapse") : t("tree.expand")}
          onClick={() => toggle(node.id)}
          className={cn(
            "inline-flex size-5 shrink-0 items-center justify-center rounded text-ink-3 hover:bg-press hover:text-ink",
            !node.has_subdirs && "invisible",
          )}
        >
          <ChevronRight className={cn("size-3.5 transition-transform duration-150", open && "rotate-90")} />
        </button>
        <NavLink
          to={`/files/${node.id}`}
          onClick={onNavigate}
          draggable={false}
          className={({ isActive }) =>
            cn(
              "flex min-w-0 flex-1 items-center gap-2 rounded-md px-1.5 py-1 text-sm",
              isActive ? "font-medium text-ink" : activePath.has(node.id) ? "text-ink" : "text-ink-2 hover:text-ink",
            )
          }
        >
          <FolderGlyph size={16} open={open} />
          <span className="truncate">{node.name}</span>
        </NavLink>
      </div>
      {open && node.has_subdirs && (
        <ul role="group">
          {children.isPending && (
            <li className="flex h-7 items-center" style={{ paddingLeft: 32 + depth * 14 }}>
              <Spinner className="size-3.5" />
            </li>
          )}
          {children.data?.map((c) => (
            <TreeNode
              key={c.id}
              node={c}
              depth={depth + 1}
              expanded={expanded}
              toggle={toggle}
              activePath={activePath}
              onNavigate={onNavigate}
            />
          ))}
        </ul>
      )}
    </li>
  );
}

/** Lazy folder tree under "My files"; every row is a move/upload drop target. */
export function FolderTree({ activeId, onNavigate }: { activeId: Id | null; onNavigate?: () => void }) {
  const [expanded, setExpanded] = useState<Set<Id>>(
    () => new Set(readPref<string[]>(EXPANDED_KEY, [], (v): v is string[] => Array.isArray(v))),
  );
  const root = useSubfolders("0");
  const active = useQuery({
    queryKey: ["node", activeId],
    queryFn: ({ signal }) => nodes.get(activeId!, signal),
    enabled: !!activeId && activeId !== "0",
  });
  const activePath = new Set<Id>((active.data?.path ?? []).map((p) => p.id));

  // Reveal the current folder: expand its ancestors once they are known.
  const ancestors = active.data?.path.map((p) => p.id).filter((id) => id !== "0") ?? [];
  const ancestorKey = ancestors.join("/");
  useEffect(() => {
    if (!ancestorKey) return;
    setExpanded((prev) => {
      const ids = ancestorKey.split("/");
      if (ids.every((id) => prev.has(id))) return prev;
      const next = new Set(prev);
      ids.forEach((id) => next.add(id));
      return next;
    });
  }, [ancestorKey]);

  useEffect(() => writePref(EXPANDED_KEY, [...expanded].slice(-300)), [expanded]);

  const toggle = (id: Id, open?: boolean) =>
    setExpanded((prev) => {
      const next = new Set(prev);
      if (open ?? !next.has(id)) next.add(id);
      else next.delete(id);
      return next;
    });

  if (root.isPending) {
    return (
      <div className="space-y-2 py-1 pr-3 pl-9">
        <div className="skeleton h-3 w-24" />
        <div className="skeleton h-3 w-32" />
      </div>
    );
  }
  if (!root.data?.length) return null;
  return (
    <ul role="tree" className="pb-1">
      {root.data.map((n) => (
        <TreeNode
          key={n.id}
          node={n}
          depth={1}
          expanded={expanded}
          toggle={toggle}
          activePath={activePath}
          onNavigate={onNavigate}
        />
      ))}
    </ul>
  );
}
