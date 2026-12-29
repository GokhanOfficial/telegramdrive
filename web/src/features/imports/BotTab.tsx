import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Bot, Timer } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { imports } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { Id, ImportSources } from "@/api/types";
import { Button, Notice } from "@/components/ui/controls";
import { toast } from "@/components/ui/toast";
import { formatCountdown, isActiveState, noteStartedImport, reconcileImportSessions, useFolderPath, useNow, type ImportOptions } from "./hooks";
import { AccountSelect, ImportItemList, NoAccounts, SessionBadge } from "./shared";

const sessionKey = (id: Id) => ["imports", "session", id] as const;

/** Tab 1: a 5-minute window in which files forwarded to the bot are imported. */
export function BotTab({
  sources,
  options,
  sessionId,
  onSession,
  onClose,
  onNavigate,
  pollMs,
}: {
  sources: ImportSources;
  options: ImportOptions;
  sessionId: Id | null;
  onSession: (id: Id | null) => void;
  onClose: () => void;
  onNavigate: () => void;
  pollMs: number;
}) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const bots = sources.bots;
  const [picked, setPicked] = useState<Id>(bots[0]?.id ?? "");
  const accountId = bots.some((b) => b.id === picked) ? picked : (bots[0]?.id ?? "");
  const targetPath = useFolderPath(options.target);

  const start = useMutation({
    mutationFn: () => imports.startBot({ account_id: accountId, target_parent_id: options.target, encrypt: options.encrypt }),
    onSuccess: (session) => {
      noteStartedImport(qc, session);
      qc.setQueryData(sessionKey(session.id), { session, items: [] });
      void qc.invalidateQueries({ queryKey: ["imports", "list"] });
      onSession(session.id);
    },
  });

  const live = useQuery({
    queryKey: sessionKey(sessionId ?? ""),
    queryFn: ({ signal }) => imports.get(sessionId!, signal),
    enabled: !!sessionId,
    refetchInterval: (q) => (q.state.data && !isActiveState(q.state.data.session.state) ? false : pollMs),
  });
  const session = live.data?.session;
  const items = live.data?.items ?? [];
  useEffect(() => {
    if (session) reconcileImportSessions(qc, [session]);
  }, [session, qc]);

  const listening = session?.state === "listening";
  const now = useNow(listening);
  const msLeft = session?.expires_at ? Date.parse(session.expires_at) - now : 0;

  const stop = useMutation({
    mutationFn: () => imports.cancel(sessionId!),
    onSuccess: (s) => {
      qc.setQueryData(sessionKey(s.id), (old: { items: [] } | undefined) => ({ session: s, items: old?.items ?? [] }));
      void qc.invalidateQueries({ queryKey: sessionKey(s.id) });
      void qc.invalidateQueries({ queryKey: ["imports", "list"] });
    },
    onError: (e) => toast.error(errorMessage(e, t)),
  });

  if (bots.length === 0) return <NoAccounts kind="bot" onNavigate={onNavigate} />;

  if (!sessionId) {
    return (
      <div className="space-y-3">
        <p className="text-sm text-ink-2">{t("imports.botLead")}</p>
        <AccountSelect accounts={bots} value={accountId} onChange={setPicked} prefix="@" />
        {start.isError && (
          <div role="alert">
            <Notice tone="danger">{errorMessage(start.error, t)}</Notice>
          </div>
        )}
        <Button variant="primary" icon={<Timer className="size-4" />} loading={start.isPending} disabled={!accountId} onClick={() => start.mutate()}>
          {t("imports.botStart")}
        </Button>
      </div>
    );
  }

  if (!session) {
    return live.isError ? (
      <Notice tone="danger" action={<Button size="sm" onClick={() => onSession(null)}>{t("common.startOver")}</Button>}>
        {errorMessage(live.error, t)}
      </Notice>
    ) : (
      <ImportItemList items={[]} loading />
    );
  }

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center gap-2">
        <Bot className="size-4 text-ink-3" aria-hidden />
        <span className="text-sm font-medium">{t("imports.botSession", { name: session.bot_username })}</span>
        <SessionBadge state={session.state} />
        <span className="ml-auto truncate text-xs text-ink-3" title={targetPath}>
          {targetPath}
        </span>
      </div>
      {listening ? (
        <div className="rounded-lg border border-accent-line bg-accent-soft px-4 py-3 text-center">
          <p className="text-sm text-ink">{t("imports.botInstruction", { username: session.bot_username })}</p>
          <p className="mt-1 text-3xl font-semibold text-accent tabular" role="timer" aria-label={t("imports.timeLeft")} data-testid="import-countdown">
            {formatCountdown(msLeft)}
          </p>
          <p className="mt-1 text-xs text-ink-2">{t("imports.waiting")}</p>
        </div>
      ) : (
        <>
          {session.last_error && <Notice tone="danger">{session.last_error}</Notice>}
          {session.state === "expired" || session.state === "cancelled" ? <p className="text-xs text-ink-2">{t("imports.windowClosed")}</p> : null}
        </>
      )}
      <div>
        <h3 className="mb-1 text-xs font-medium text-ink-2">
          {t("imports.files")} · {session.counts.completed}/{session.counts.total}
        </h3>
        <ImportItemList items={items} />
      </div>
      <div className="flex flex-wrap justify-end gap-2">
        {listening ? (
          <Button loading={stop.isPending} onClick={() => stop.mutate()}>
            {t("imports.stopListening")}
          </Button>
        ) : (
          <Button onClick={() => onSession(null)}>{t("imports.startOver")}</Button>
        )}
        <Button variant="primary" onClick={onClose}>
          {t("imports.done")}
        </Button>
      </div>
    </div>
  );
}
