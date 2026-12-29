import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Bot, ChevronRight, Lock, MessageSquare } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { imports } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { Id, ImportSession } from "@/api/types";
import { Badge, Button, EmptyState, Notice, ProgressBar, Spinner } from "@/components/ui/controls";
import { toast } from "@/components/ui/toast";
import { cn } from "@/lib/cn";
import { formatRelative } from "@/lib/format";
import { isActiveState, reconcileImportSessions } from "./hooks";
import { ImportItemList, SessionBadge } from "./shared";

/** Tab 3: every import session with live per-file status. */
export function QueueTab({ focusId, pollMs }: { focusId: Id | null; pollMs: number }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const list = useQuery({
    queryKey: ["imports", "list"],
    queryFn: ({ signal }) => imports.list(signal),
    refetchInterval: (q) => (q.state.data?.sessions.some((s) => isActiveState(s.state)) ? pollMs : false),
  });
  const sessions = list.data?.sessions ?? [];
  useEffect(() => {
    if (list.data) reconcileImportSessions(qc, list.data.sessions, { trackActive: true, completeList: true });
  }, [list.data, qc]);

  if (list.isPending) {
    return (
      <div className="flex justify-center py-10">
        <Spinner />
      </div>
    );
  }
  if (list.isError) {
    return (
      <Notice tone="danger" action={<Button size="sm" onClick={() => void list.refetch()}>{t("common.retry")}</Button>}>
        {t("imports.queueFailed")} {errorMessage(list.error, t)}
      </Notice>
    );
  }
  if (sessions.length === 0) return <EmptyState className="py-10" title={t("imports.queueEmpty")} />;
  return (
    <ul className="space-y-2">
      {sessions.map((s) => (
        <SessionRow key={s.id} session={s} pollMs={pollMs} initiallyOpen={s.id === focusId} />
      ))}
    </ul>
  );
}

function SessionRow({ session: s, pollMs, initiallyOpen }: { session: ImportSession; pollMs: number; initiallyOpen: boolean }) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const [open, setOpen] = useState(initiallyOpen);
  const active = isActiveState(s.state);
  const detail = useQuery({
    queryKey: ["imports", "session", s.id],
    queryFn: ({ signal }) => imports.get(s.id, signal),
    enabled: open,
    refetchInterval: active ? pollMs : false,
  });
  const cancel = useMutation({
    mutationFn: () => imports.cancel(s.id),
    onSuccess: () => {
      toast.info(t("imports.cancelled"));
      void qc.invalidateQueries({ queryKey: ["imports"] });
    },
    onError: (e) => toast.error(errorMessage(e, t)),
  });
  const title = s.mode === "bot" ? t("imports.botSession", { name: s.bot_username }) : t("imports.accountSession", { title: s.source_chat_title });
  const Icon = s.mode === "bot" ? Bot : MessageSquare;
  const { total, completed, failed } = s.counts;

  return (
    <li className="rounded-lg border border-line bg-paper" data-testid="import-session">
      <div className="flex items-center gap-2 px-3 py-2.5">
        <button
          type="button"
          aria-expanded={open}
          aria-label={`${open ? t("imports.hideFiles") : t("imports.showFiles")}: ${title}`}
          onClick={() => setOpen((o) => !o)}
          className="inline-flex size-6 shrink-0 items-center justify-center rounded text-ink-3 hover:bg-hover hover:text-ink"
        >
          <ChevronRight className={cn("size-4 transition-transform duration-150", open && "rotate-90")} />
        </button>
        <Icon className="size-4 shrink-0 text-ink-3" aria-hidden />
        <div className="min-w-0 flex-1">
          <p className="truncate text-sm font-medium text-ink">{title}</p>
          <p className="truncate text-xs text-ink-3">
            {s.target_path || "/"} · {formatRelative(s.created_at, i18n.language)}
          </p>
        </div>
        {s.encrypt && (
          <Badge tone="neutral">
            <Lock className="size-3" aria-hidden /> {t("imports.encrypted")}
          </Badge>
        )}
        <SessionBadge state={s.state} />
        {active && (
          <Button size="sm" variant="quiet" loading={cancel.isPending} onClick={() => cancel.mutate()}>
            {t("imports.cancel")}
          </Button>
        )}
      </div>
      <div className="px-3 pb-2.5">
        <ProgressBar value={completed} max={Math.max(total, 1)} tone={failed > 0 ? "warn" : "accent"} label={title} />
        <p className="mt-1 text-xs text-ink-2 tabular">
          {t("imports.progress", { done: completed, total })}
          {failed > 0 && ` · ${t("imports.failedCount", { count: failed })}`}
        </p>
        {s.last_error && <p className="mt-1 text-xs text-danger">{s.last_error}</p>}
      </div>
      {open && (
        <div className="border-t border-line px-3 py-1">
          <ImportItemList items={detail.data?.items ?? []} loading={detail.isPending} />
        </div>
      )}
    </li>
  );
}
