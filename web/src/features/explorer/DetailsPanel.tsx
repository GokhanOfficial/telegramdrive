import { useQuery } from "@tanstack/react-query";
import { Archive, ArchiveRestore, Check, CloudCheck, CloudCog, Copy, Eye, EyeOff, ExternalLink, FileText, Lock, LockOpen, Star, StarOff, X } from "lucide-react";
import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { nodes } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { DriveNode, TelegramPart } from "@/api/types";
import { FileIcon } from "@/components/FileIcon";
import { Badge, Button, IconButton, Notice, Spinner } from "@/components/ui/controls";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/overlays";
import { cn } from "@/lib/cn";
import { formatBytes, formatDateTime, formatNumber } from "@/lib/format";
import { fileKind } from "@/lib/fileKind";
import { folderSizeNote, nodeSize, type SelectionSize } from "@/lib/nodeSize";
import { useNodeActions } from "./actions";

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="grid grid-cols-[96px_minmax(0,1fr)] gap-3 py-1.5 text-sm">
      <dt className="text-ink-2">{label}</dt>
      <dd className="min-w-0 text-ink">{children}</dd>
    </div>
  );
}

function CopyText({ value, display, mono = true }: { value: string; display?: string; mono?: boolean }) {
  const { t } = useTranslation();
  const [done, setDone] = useState(false);
  return (
    <button
      type="button"
      onClick={async () => {
        try {
          await navigator.clipboard.writeText(value);
          setDone(true);
          setTimeout(() => setDone(false), 1400);
        } catch {
          // Clipboard blocked (insecure context): nothing to do.
        }
      }}
      title={t("common.copy")}
      className={cn(
        "group inline-flex max-w-full items-center gap-1.5 rounded px-1 -mx-1 text-left hover:bg-hover",
        mono && "font-mono text-xs",
      )}
    >
      <span className="truncate">{display ?? value}</span>
      {done ? <Check className="size-3.5 shrink-0 text-ok" /> : <Copy className="size-3.5 shrink-0 text-ink-3 opacity-0 group-hover:opacity-100" />}
    </button>
  );
}

function StatusLine({ node }: { node: DriveNode }) {
  const { t } = useTranslation();
  if (node.kind === "dir") return <>—</>;
  return node.status === "caption_pending" ? (
    <span className="inline-flex items-center gap-1.5 text-warn">
      <CloudCog className="size-4" /> {t("status.captionPending")}
    </span>
  ) : (
    <span className="inline-flex items-center gap-1.5 text-ok">
      <CloudCheck className="size-4" /> {t("status.stored")}
    </span>
  );
}

function DetailsTab({ node, location, childCount }: { node: DriveNode; location: string; childCount?: number }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const size = nodeSize(node);
  const sizeNote = folderSizeNote(node, t, lang);
  // The virtual root may never get a size, so leave the row out there.
  const showSize = size !== null || node.id !== "0";
  return (
    <dl className="divide-y divide-line">
      <Row label={t("details.type")}>{t(`kinds.${fileKind(node)}`)}</Row>
      {showSize && (
        <Row label={t("details.size")}>
          {size !== null && (
            <>
              <span className="tabular">{formatBytes(size, lang)}</span>
              <span className="ml-1.5 text-xs text-ink-3 tabular">({formatNumber(size, lang)} B)</span>
            </>
          )}
          {sizeNote && <p className={size === null ? "text-ink-2" : "mt-0.5 text-xs text-ink-2"}>{sizeNote}</p>}
        </Row>
      )}
      {node.kind === "dir" && childCount !== undefined && (
        <Row label={t("details.contains")}>{t("browser.itemsCount", { count: childCount, formatted: formatNumber(childCount, lang) })}</Row>
      )}
      <Row label={t("details.location")}>
        <span className="break-words">{location}</span>
      </Row>
      <Row label={t("details.modified")}>{formatDateTime(node.modified_at, lang)}</Row>
      <Row label={t("details.created")}>{formatDateTime(node.created_at, lang)}</Row>
      {node.kind === "file" && (
        <>
          <Row label={t("details.status")}>
            <StatusLine node={node} />
          </Row>
          <Row label={t("details.storage")}>
            <span className="inline-flex items-center gap-1.5">
              {node.encrypted ? <Lock className="size-3.5 text-ink-2" /> : <LockOpen className="size-3.5 text-ink-3" />}
              {node.encrypted ? t("details.encrypted") : t("details.plaintext")}
            </span>
          </Row>
          <Row label={t("details.parts")}>{t("details.partsCount", { count: node.part_count })}</Row>
          {node.content_hash && (
            <Row label={t("details.hash")}>
              <CopyText value={node.content_hash} display={`${node.content_hash.slice(0, 16)}…`} />
            </Row>
          )}
        </>
      )}
    </dl>
  );
}

/** Quick star / archive / hide toggles for one live node. */
function FlagActions({ node }: { node: DriveNode }) {
  const { t } = useTranslation();
  const actions = useNodeActions();
  const starred = Boolean(node.is_starred);
  const archived = Boolean(node.is_archived);
  const hidden = Boolean(node.is_hidden);
  return (
    <div className="flex flex-wrap gap-1.5 px-4 pb-3">
      <Button
        size="sm"
        variant="quiet"
        aria-pressed={starred}
        icon={starred ? <StarOff className="size-3.5" /> : <Star className="size-3.5" />}
        onClick={() => void actions.setFlags([node], { is_starred: !starred })}
      >
        {starred ? t("actions.unstar") : t("actions.star")}
      </Button>
      <Button
        size="sm"
        variant="quiet"
        aria-pressed={archived}
        icon={archived ? <ArchiveRestore className="size-3.5" /> : <Archive className="size-3.5" />}
        onClick={() => void actions.setFlags([node], { is_archived: !archived })}
      >
        {archived ? t("actions.unarchive") : t("actions.archive")}
      </Button>
      <Button
        size="sm"
        variant="quiet"
        aria-pressed={hidden}
        icon={hidden ? <Eye className="size-3.5" /> : <EyeOff className="size-3.5" />}
        onClick={() => void actions.setFlags([node], { is_hidden: !hidden })}
      >
        {hidden ? t("actions.unhide") : t("actions.hide")}
      </Button>
    </div>
  );
}

/** One stored part, drawn as the document message it is in the channel. */
function MessageBubble({ part }: { part: TelegramPart }) {
  const { t, i18n } = useTranslation();
  const link = `https://t.me/c/${part.channel.telegram_id}/${part.message_id}`;
  return (
    <article className="space-y-1.5">
      <header className="flex items-center gap-2 text-xs text-ink-2">
        <span className="truncate font-medium text-ink">{part.channel.title}</span>
        {part.total > 1 && (
          <Badge tone="neutral" className="tabular">
            {t("telegram.partOf", { no: part.no, total: part.total })}
          </Badge>
        )}
        <a
          href={link}
          target="_blank"
          rel="noreferrer"
          className="ml-auto inline-flex items-center gap-1 rounded px-1 text-ink-2 hover:bg-hover hover:text-accent"
          title={t("telegram.open")}
        >
          #{part.message_id}
          <ExternalLink className="size-3" />
        </a>
      </header>
      <div className="rounded-2xl rounded-bl-md bg-bubble px-3 pt-2.5 pb-2 text-bubble-ink">
        <div className="flex items-center gap-2.5">
          <span className="inline-flex size-10 shrink-0 items-center justify-center rounded-full bg-[#4f9fe8] text-white">
            <FileText className="size-5" />
          </span>
          <div className="min-w-0">
            <div className="truncate font-mono text-xs font-medium">{part.file_name || "—"}</div>
            <div className="text-2xs opacity-70 tabular">
              {formatBytes(part.stored_size, i18n.language)}
              {part.stored_size !== part.size && ` · ${t("telegram.plain", { size: formatBytes(part.size, i18n.language) })}`}
            </div>
          </div>
        </div>
        {part.caption && (
          <pre className="mt-2 font-mono text-[11px] leading-[1.55] break-all whitespace-pre-wrap opacity-90">{part.caption}</pre>
        )}
        <div className="mt-1 flex items-center justify-end gap-1.5 text-[10.5px] opacity-60 tabular">
          {part.edited_at && <span>{t("telegram.edited")}</span>}
          <time dateTime={part.posted_at}>{formatDateTime(part.posted_at, i18n.language)}</time>
        </div>
      </div>
      <footer className="flex flex-wrap items-center gap-x-3 gap-y-1 pl-1 text-2xs text-ink-2">
        {part.account && (
          <span>
            {t("telegram.via", { account: part.account.label || part.account.id })}
            {part.account.kind === "bot" ? ` · ${t("accounts.bot")}` : part.account.premium ? ` · ${t("accounts.premium")}` : ""}
          </span>
        )}
        {part.caption_pending && (
          <span className="inline-flex items-center gap-1 text-warn">
            <CloudCog className="size-3" /> {t("status.captionPending")}
          </span>
        )}
      </footer>
    </article>
  );
}

function TelegramTab({ node }: { node: DriveNode }) {
  const { t } = useTranslation();
  const q = useQuery({
    queryKey: ["telegram", node.id, node.modified_at, node.status],
    queryFn: ({ signal }) => nodes.telegram(node.id, signal),
    staleTime: 60_000,
    retry: false,
  });
  if (q.isPending) {
    return (
      <div className="flex items-center gap-2 py-6 text-sm text-ink-2">
        <Spinner /> {t("telegram.loading")}
      </div>
    );
  }
  if (q.isError) return <Notice tone="danger">{errorMessage(q.error, t)}</Notice>;
  if (q.data.parts.length === 0) return <p className="py-4 text-sm text-ink-2">{t("telegram.none")}</p>;
  return (
    <div className="space-y-5">
      <p className="text-xs text-ink-2">{t("telegram.intro")}</p>
      {q.data.parts.map((p) => (
        <MessageBubble key={p.no} part={p} />
      ))}
    </div>
  );
}

export interface DetailsTarget extends SelectionSize {
  node: DriveNode | null;
  location: string;
  childCount?: number;
  selectionCount: number;
}

export function DetailsBody({ target, onClose }: { target: DetailsTarget; onClose?: () => void }) {
  const { t, i18n } = useTranslation();
  const [tab, setTab] = useState("details");
  const { node } = target;
  const selectionTotal = formatBytes(target.selectionBytes, i18n.language);
  return (
    <div className="flex h-full min-h-0 flex-col">
      <div className="flex items-start gap-3 px-4 pt-4 pb-3">
        {node ? <FileIcon node={node} size="lg" /> : <span className="size-10" />}
        <div className="min-w-0 flex-1 pt-0.5">
          <h2 className="text-sm leading-5 font-semibold break-words">
            {target.selectionCount > 1
              ? t("details.selected", { count: target.selectionCount })
              : (node?.name ?? t("nav.myFiles"))}
          </h2>
          {target.selectionCount > 1 && (target.selectionBytes > 0 || !target.selectionPartial) && (
            <p className="mt-0.5 text-xs text-ink-2 tabular">
              {target.selectionPartial ? t("details.atLeast", { size: selectionTotal }) : selectionTotal}
            </p>
          )}
        </div>
        {onClose && (
          <IconButton label={t("details.close")} size="sm" onClick={onClose}>
            <X className="size-4" />
          </IconButton>
        )}
      </div>
      {target.selectionCount <= 1 && node && node.id !== "0" && <FlagActions node={node} />}
      {target.selectionCount <= 1 && node && (
        <Tabs value={node.kind === "file" ? tab : "details"} onValueChange={setTab} className="flex min-h-0 flex-1 flex-col">
          <TabsList className="px-4">
            <TabsTrigger value="details">{t("details.tabDetails")}</TabsTrigger>
            {node.kind === "file" && <TabsTrigger value="telegram">{t("details.tabTelegram")}</TabsTrigger>}
          </TabsList>
          <div className="scroll-thin min-h-0 flex-1 overflow-y-auto px-4 py-3">
            <TabsContent value="details">
              <DetailsTab node={node} location={target.location} childCount={target.childCount} />
            </TabsContent>
            {node.kind === "file" && (
              <TabsContent value="telegram">
                <TelegramTab node={node} />
              </TabsContent>
            )}
          </div>
        </Tabs>
      )}
    </div>
  );
}
