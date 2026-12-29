import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Bookmark, ChevronLeft, Megaphone, Search, UserRound, Users } from "lucide-react";
import { useMemo, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { imports } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { Id, ImportChatFile, ImportDialog, ImportDialogKind, ImportSources } from "@/api/types";
import { Button, Checkbox, Input, Notice, Spinner } from "@/components/ui/controls";
import { cn } from "@/lib/cn";
import { formatBytes, formatDate } from "@/lib/format";
import { noteStartedImport, type ImportOptions } from "./hooks";
import { AccountSelect, NoAccounts } from "./shared";

const PAGE = 50;

const KIND_ICON: Record<ImportDialogKind, ReactNode> = {
  saved: <Bookmark className="size-4" />,
  channel: <Megaphone className="size-4" />,
  group: <Users className="size-4" />,
  user: <UserRound className="size-4" />,
};

function KindIcon({ kind }: { kind: ImportDialogKind }) {
  return <span className="inline-flex size-8 shrink-0 items-center justify-center rounded-full bg-hover text-ink-2">{KIND_ICON[kind]}</span>;
}

/** Tab 2: pick a chat of a user account, then the files to import from it. */
export function AccountTab({
  sources,
  options,
  onStarted,
  onNavigate,
}: {
  sources: ImportSources;
  options: ImportOptions;
  onStarted: (sessionId: Id) => void;
  onNavigate: () => void;
}) {
  const accounts = sources.accounts;
  const [picked, setPicked] = useState<Id>(accounts[0]?.id ?? "");
  const accountId = accounts.some((a) => a.id === picked) ? picked : (accounts[0]?.id ?? "");
  const [chat, setChat] = useState<ImportDialog | null>(null);

  if (accounts.length === 0) return <NoAccounts kind="account" onNavigate={onNavigate} />;
  return (
    <div className="space-y-3">
      <AccountSelect
        accounts={accounts}
        value={accountId}
        onChange={(id) => {
          setPicked(id);
          setChat(null);
        }}
        prefix="@"
      />
      {chat ? (
        <ChatFiles key={`${accountId}:${chat.chat_id}`} accountId={accountId} chat={chat} options={options} onBack={() => setChat(null)} onStarted={onStarted} />
      ) : (
        <ChatList accountId={accountId} onPick={setChat} />
      )}
    </div>
  );
}

function ChatList({ accountId, onPick }: { accountId: Id; onPick: (d: ImportDialog) => void }) {
  const { t, i18n } = useTranslation();
  const [query, setQuery] = useState("");
  const dialogs = useQuery({
    queryKey: ["imports", "dialogs", accountId],
    queryFn: ({ signal }) => imports.dialogs(accountId, PAGE, signal),
    staleTime: 60_000,
  });
  const shown = useMemo(() => {
    const needle = query.trim().toLocaleLowerCase(i18n.language);
    const all = dialogs.data?.dialogs ?? [];
    if (!needle) return all;
    return all.filter((d) => `${d.title} ${d.username}`.toLocaleLowerCase(i18n.language).includes(needle));
  }, [dialogs.data, query, i18n.language]);

  return (
    <div>
      <div className="relative">
        <Search className="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-ink-3" aria-hidden />
        <Input value={query} onChange={(e) => setQuery(e.target.value)} placeholder={t("imports.searchChats")} aria-label={t("imports.searchChats")} className="pl-9" autoComplete="off" />
      </div>
      <div className="scroll-thin mt-2 max-h-72 overflow-y-auto rounded-lg border border-line bg-paper p-1">
        {dialogs.isPending && (
          <div className="flex justify-center py-8">
            <Spinner />
          </div>
        )}
        {dialogs.isError && (
          <Notice tone="danger" action={<Button size="sm" onClick={() => void dialogs.refetch()}>{t("common.retry")}</Button>}>
            {t("imports.chatsFailed")} {errorMessage(dialogs.error, t)}
          </Notice>
        )}
        {dialogs.data && shown.length === 0 && <p className="py-8 text-center text-sm text-ink-3">{t("imports.noChats")}</p>}
        {shown.map((d) => (
          <button
            key={`${d.kind}:${d.chat_id}`}
            type="button"
            onClick={() => onPick(d)}
            className="flex h-12 w-full items-center gap-3 rounded-md px-2 text-left hover:bg-hover"
          >
            <KindIcon kind={d.kind} />
            <span className="min-w-0 flex-1">
              <span className="block truncate text-sm text-ink">{d.kind === "saved" ? t("imports.kind.saved") : d.title}</span>
              <span className="block truncate text-xs text-ink-3">{d.username ? `@${d.username} · ` : ""}{t(`imports.kind.${d.kind}`)}</span>
            </span>
          </button>
        ))}
      </div>
    </div>
  );
}

/** Lowest message id of a page: Telegram's `offset_id` continues below it. */
function lowestId(files: ImportChatFile[]): string {
  return files.reduce((min, f) => (BigInt(f.message_id) < BigInt(min) ? f.message_id : min), files[0]!.message_id);
}

function ChatFiles({
  accountId,
  chat,
  options,
  onBack,
  onStarted,
}: {
  accountId: Id;
  chat: ImportDialog;
  options: ImportOptions;
  onBack: () => void;
  onStarted: (sessionId: Id) => void;
}) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const [selected, setSelected] = useState<Set<string>>(() => new Set());

  const pages = useInfiniteQuery({
    queryKey: ["imports", "files", accountId, chat.chat_id],
    initialPageParam: "0",
    queryFn: ({ pageParam, signal }) =>
      imports.chatFiles(accountId, chat.chat_id, { access_hash: chat.access_hash, offset_id: pageParam, limit: PAGE }, signal),
    getNextPageParam: (last) => (last.files.length > 0 ? lowestId(last.files) : undefined),
    staleTime: 30_000,
  });
  const files = useMemo(() => {
    const seen = new Set<string>();
    const out: ImportChatFile[] = [];
    for (const p of pages.data?.pages ?? []) {
      for (const f of p.files) {
        if (!seen.has(f.message_id)) {
          seen.add(f.message_id);
          out.push(f);
        }
      }
    }
    return out;
  }, [pages.data]);

  const chosen = files.filter((f) => selected.has(f.message_id));
  const chosenBytes = chosen.reduce((s, f) => s + f.size, 0);
  const allSelected = files.length > 0 && chosen.length === files.length;
  const title = chat.kind === "saved" ? t("imports.kind.saved") : chat.title;

  const toggle = (id: string) =>
    setSelected((s) => {
      const next = new Set(s);
      if (!next.delete(id)) next.add(id);
      return next;
    });

  const start = useMutation({
    mutationFn: () =>
      imports.startAccount({
        account_id: accountId,
        chat_id: chat.chat_id,
        access_hash: chat.access_hash,
        chat_title: title,
        target_parent_id: options.target,
        encrypt: options.encrypt,
        files: chosen.map((f) => ({ message_id: f.message_id, filename: f.filename, mime: f.mime, size: f.size })),
      }),
    onSuccess: (session) => {
      noteStartedImport(qc, session);
      void qc.invalidateQueries({ queryKey: ["imports", "list"] });
      onStarted(session.id);
    },
  });

  return (
    <div>
      <div className="flex items-center gap-2">
        <Button size="sm" variant="quiet" icon={<ChevronLeft className="size-4" />} onClick={onBack}>
          {t("imports.backToChats")}
        </Button>
        <KindIcon kind={chat.kind} />
        <span className="min-w-0 flex-1 truncate text-sm font-medium">{title}</span>
      </div>
      <div className="scroll-thin mt-2 max-h-64 overflow-y-auto rounded-lg border border-line bg-paper p-1">
        {pages.isPending && (
          <div className="flex justify-center py-8">
            <Spinner />
          </div>
        )}
        {pages.isError && (
          <Notice tone="danger" action={<Button size="sm" onClick={() => void pages.refetch()}>{t("common.retry")}</Button>}>
            {t("imports.filesFailed")} {errorMessage(pages.error, t)}
          </Notice>
        )}
        {pages.data && files.length === 0 && <p className="py-8 text-center text-sm text-ink-3">{t("imports.noFiles")}</p>}
        {files.map((f) => {
          const on = selected.has(f.message_id);
          return (
            <div
              key={f.message_id}
              className={cn("flex min-h-10 items-center gap-3 rounded-md px-2 py-1 hover:bg-hover", on && "bg-accent-soft")}
            >
              <Checkbox checked={on} onCheckedChange={() => toggle(f.message_id)} label={f.filename} />
              <button type="button" onClick={() => toggle(f.message_id)} className="min-w-0 flex-1 text-left" tabIndex={-1}>
                <span className="block truncate text-sm text-ink">{f.filename}</span>
                <span className="block text-xs text-ink-3 tabular">
                  {formatBytes(f.size, i18n.language)} · {formatDate(f.date, i18n.language)}
                </span>
              </button>
            </div>
          );
        })}
        {pages.hasNextPage && (
          <div className="flex justify-center p-2">
            <Button size="sm" loading={pages.isFetchingNextPage} onClick={() => void pages.fetchNextPage()}>
              {t("imports.loadMore")}
            </Button>
          </div>
        )}
      </div>
      {start.isError && (
        <div role="alert" className="mt-2">
          <Notice tone="danger">{errorMessage(start.error, t)}</Notice>
        </div>
      )}
      <div className="mt-3 flex flex-wrap items-center gap-2">
        <Button size="sm" disabled={files.length === 0} onClick={() => setSelected(allSelected ? new Set() : new Set(files.map((f) => f.message_id)))}>
          {allSelected ? t("imports.clearSelection") : t("imports.selectAll")}
        </Button>
        {chosen.length > 0 && (
          <span className="text-xs text-ink-2 tabular">{t("imports.selectedSummary", { count: chosen.length, size: formatBytes(chosenBytes, i18n.language) })}</span>
        )}
        <Button variant="primary" className="ml-auto" loading={start.isPending} disabled={chosen.length === 0} onClick={() => start.mutate()}>
          {t("imports.importSelected", { count: chosen.length })}
        </Button>
      </div>
    </div>
  );
}
