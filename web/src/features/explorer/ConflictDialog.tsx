import { File as FileIcon } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import type { ConflictMatch, NodeKind } from "@/api/types";
import { FolderGlyph } from "@/components/FileIcon";
import { Button, CheckboxField } from "@/components/ui/controls";
import { Dialog } from "@/components/ui/overlays";
import { formatBytes, formatDateTime } from "@/lib/format";

export type ConflictDecision = "replace" | "keep_both" | "skip";

export interface ConflictItem {
  /** Name of the incoming item (also the key of its decision). */
  name: string;
  existing: ConflictMatch;
  incoming: NodeKind;
}

/**
 * Asks, one name at a time, what to do with items whose name is taken in the
 * target folder. Resolves with a decision per name, or cancels the whole batch.
 */
export function ConflictDialog({
  items,
  onResolve,
  onCancel,
}: {
  items: ConflictItem[];
  onResolve: (decisions: Map<string, ConflictDecision>) => void;
  onCancel: () => void;
}) {
  const { t, i18n } = useTranslation();
  const [index, setIndex] = useState(0);
  const [applyAll, setApplyAll] = useState(false);
  const [decisions, setDecisions] = useState<Map<string, ConflictDecision>>(() => new Map());

  const current = items[index];
  if (!current) return null;
  const remaining = items.length - index;
  const isDir = current.existing.kind === "dir" || current.incoming === "dir";

  const choose = (decision: ConflictDecision) => {
    const next = new Map(decisions);
    const last = applyAll && remaining > 1 ? items.length : index + 1;
    for (let i = index; i < last; i++) {
      const it = items[i]!;
      // A folder can never be replaced: it is kept next to the existing one instead.
      const folder = it.existing.kind === "dir" || it.incoming === "dir";
      next.set(it.name, decision === "replace" && folder ? "keep_both" : decision);
    }
    if (last >= items.length) onResolve(next);
    else {
      setDecisions(next);
      setIndex(last);
    }
  };

  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onCancel()}
      width="md"
      title={items.length === 1 ? t("conflict.title", { count: 1, name: current.name }) : t("conflict.title", { count: items.length })}
      description={items.length > 1 ? t("conflict.progress", { index: index + 1, total: items.length }) : undefined}
      footer={
        <>
          <Button variant="ghost" onClick={onCancel}>
            {t("common.cancel")}
          </Button>
          <Button variant="secondary" onClick={() => choose("skip")}>
            {t("conflict.skip")}
          </Button>
          <Button variant="secondary" onClick={() => choose("keep_both")}>
            {t("conflict.keepBoth")}
          </Button>
          <Button variant="primary" disabled={isDir} onClick={() => choose("replace")}>
            {t("conflict.replace")}
          </Button>
        </>
      }
    >
      <p className="flex items-center gap-2 text-sm font-medium break-all text-ink">
        {current.existing.kind === "dir" ? <FolderGlyph size={18} /> : <FileIcon className="size-[18px] shrink-0 text-ink-3" />}
        {t("conflict.heading", { name: current.name })}
      </p>
      <dl className="mt-3 rounded-lg border border-line bg-paper px-3 py-2 text-sm">
        <dt className="text-xs text-ink-3">{t("conflict.existing")}</dt>
        <dd className="text-ink-2" data-testid="conflict-existing">
          {current.existing.kind === "dir"
            ? t("conflict.folder")
            : `${formatBytes(current.existing.size, i18n.language)} · ${formatDateTime(current.existing.modified_at, i18n.language)}`}
        </dd>
      </dl>
      {isDir && <p className="mt-2 text-xs text-ink-2">{t("conflict.folderNoReplace")}</p>}
      {remaining > 1 && (
        <div className="mt-3">
          <CheckboxField checked={applyAll} onCheckedChange={setApplyAll} label={t("conflict.applyAll", { count: remaining })} />
        </div>
      )}
    </Dialog>
  );
}
