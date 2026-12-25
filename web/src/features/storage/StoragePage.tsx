import { useInfiniteQuery, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Archive,
  ArrowDown,
  ArrowUp,
  File as FileGlyph,
  FileCode2,
  FileText,
  Film,
  FolderOpen,
  Image as ImageGlyph,
  Lock,
  Music,
  RefreshCw,
  Trash2,
  type LucideIcon,
} from "lucide-react";
import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Link, useNavigate } from "react-router";
import { storage, trash } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { LocatedNode, StorageCategory, StorageCategoryKind, StorageSummary } from "@/api/types";
import { FileIcon, FolderGlyph } from "@/components/FileIcon";
import { Button, EmptyState, IconButton, Notice, Spinner } from "@/components/ui/controls";
import { ConfirmDialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { downloadNodes, useInvalidateTree, useNodeActions } from "@/features/explorer/actions";
import { cn } from "@/lib/cn";
import { formatBytes, formatDate, formatNumber, formatRelative } from "@/lib/format";
import { BandwidthCard } from "./Bandwidth";
import { Card } from "./parts";
import { barFraction, breakdown, CATEGORY_HUE, monthDate, normalizeCategories, percent, shares, type Segment } from "./stats";

const CATEGORY_ICON: Record<StorageCategoryKind, LucideIcon> = {
  photos: ImageGlyph,
  videos: Film,
  audio: Music,
  documents: FileText,
  archives: Archive,
  code: FileCode2,
  other: FileGlyph,
};

function CategoryTile({ kind, size = 36 }: { kind: StorageCategoryKind; size?: number }) {
  const Icon = CATEGORY_ICON[kind];
  const hue = CATEGORY_HUE[kind];
  return (
    <span
      className="inline-flex shrink-0 items-center justify-center rounded-xl"
      style={{ width: size, height: size, background: `color-mix(in srgb, ${hue} 15%, transparent)`, color: hue }}
      aria-hidden
    >
      <Icon style={{ width: size * 0.5, height: size * 0.5 }} strokeWidth={1.8} />
    </span>
  );
}

// ---- Hero: headline number + stacked bar -------------------------------------------

function Hero({ data, onPick }: { data: StorageSummary; onPick: (k: StorageCategoryKind) => void }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const b = useMemo(() => breakdown(data), [data]);
  const unlimited = data.quota_bytes === null;
  const pct = b.ratio === null ? null : data.quota_bytes === 0 ? 100 : percent(data.used_bytes, data.quota_bytes ?? 0);
  const tone = b.ratio === null ? "accent" : b.ratio >= 0.95 ? "danger" : b.ratio >= 0.85 ? "warn" : "accent";
  const label = (k: Segment["key"]) => (k === "trash" ? t("usage.trashSegment") : t(`usage.cat.${k}`));
  const used = formatBytes(data.used_bytes, lang, data.used_bytes >= 1024 ** 3 ? 2 : undefined);

  return (
    <section className="rounded-2xl border border-line bg-raised p-5 md:p-6" aria-labelledby="usage-hero">
      <div className="flex flex-wrap items-end gap-x-6 gap-y-2">
        <div className="min-w-0">
          <p id="usage-hero" className="text-xs font-medium tracking-wide text-ink-2 uppercase">
            {t("quota.storage")}
          </p>
          <p className="mt-1 flex flex-wrap items-baseline gap-x-2 tabular">
            <span className="text-3xl leading-tight font-semibold md:text-4xl">{used}</span>
            <span className="text-sm text-ink-2">
              {unlimited ? t("usage.unlimited") : t("usage.ofTotal", { total: formatBytes(data.quota_bytes ?? 0, lang) })}
            </span>
          </p>
        </div>
        {pct !== null && b.free !== null && (
          <div className="ml-auto text-right text-sm tabular">
            <p className="font-medium">{t("usage.percentUsed", { percent: pct })}</p>
            <p className="text-ink-2">{t("usage.free", { free: formatBytes(b.free, lang) })}</p>
          </div>
        )}
      </div>

      <div
        role="img"
        aria-label={t("usage.breakdownLabel")}
        className="mt-5 flex h-3 w-full gap-px overflow-hidden rounded-full bg-line"
      >
        {b.segments.map((s) => (
          <div
            key={s.key}
            title={`${label(s.key)} · ${formatBytes(s.bytes, lang)}`}
            className="h-full min-w-[3px] transition-[width] duration-500 ease-out first:rounded-l-full last:rounded-r-full"
            style={{
              width: `${s.width}%`,
              background:
                s.key === "trash"
                  ? "repeating-linear-gradient(135deg, var(--danger) 0 3px, color-mix(in srgb, var(--danger) 45%, var(--raised)) 3px 6px)"
                  : CATEGORY_HUE[s.key],
            }}
          />
        ))}
      </div>

      {b.segments.length > 0 && (
        <ul className="mt-4 flex flex-wrap gap-x-1 gap-y-1">
          {b.segments.map((s) => {
            const body = (
              <>
                <span
                  className="size-2.5 shrink-0 rounded-full"
                  style={{ background: s.key === "trash" ? "var(--danger)" : CATEGORY_HUE[s.key] }}
                  aria-hidden
                />
                <span>{label(s.key)}</span>
                <span className="text-ink-2 tabular">{formatBytes(s.bytes, lang)}</span>
              </>
            );
            const cls = "inline-flex items-center gap-2 rounded-full px-2.5 py-1 text-xs";
            return (
              <li key={s.key}>
                {s.key === "trash" ? (
                  <span className={cls}>{body}</span>
                ) : (
                  <button type="button" onClick={() => onPick(s.key as StorageCategoryKind)} className={cn(cls, "transition-colors hover:bg-hover")}>
                    {body}
                  </button>
                )}
              </li>
            );
          })}
        </ul>
      )}

      {unlimited && data.used_bytes > 0 && <p className="mt-3 text-xs text-ink-3">{t("usage.unlimitedHint")}</p>}
      {b.ratio !== null && b.ratio >= 0.85 && (
        <Notice
          className="mt-4"
          tone={tone === "danger" ? "danger" : "warn"}
          action={
            data.trash.bytes > 0 ? (
              <Link to="/trash" className="text-sm font-medium text-accent hover:underline">
                {t("usage.viewTrash")}
              </Link>
            ) : undefined
          }
        >
          <p>{b.ratio >= 1 ? t("usage.full") : t("usage.nearlyFull", { percent: pct ?? 0 })}</p>
          {data.trash.bytes > 0 && <p className="mt-0.5 text-ink-2">{t("usage.trashHint", { size: formatBytes(data.trash.bytes, lang) })}</p>}
        </Notice>
      )}
    </section>
  );
}

// ---- Tiles --------------------------------------------------------------------------

function StatTile({ icon, label, value, sub, children }: { icon: ReactNode; label: string; value: ReactNode; sub?: ReactNode; children?: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col rounded-2xl border border-line bg-raised p-4">
      <div className="flex items-center gap-2 text-xs text-ink-2 [&>svg]:size-3.5">
        {icon}
        <span className="truncate">{label}</span>
      </div>
      <p className="mt-2 text-xl font-semibold tabular">{value}</p>
      {sub && <p className="mt-0.5 text-xs text-ink-2 tabular">{sub}</p>}
      {children}
    </div>
  );
}

function Tiles({ data }: { data: StorageSummary }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const qc = useQueryClient();
  const invalidate = useInvalidateTree();
  const [confirm, setConfirm] = useState(false);
  const live = data.categories.reduce((n, c) => n + c.bytes, 0);
  return (
    <>
      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <StatTile icon={<FileText />} label={t("usage.stats.files")} value={formatNumber(data.file_count, lang)} sub={formatBytes(live, lang)} />
        <StatTile icon={<FolderOpen />} label={t("usage.stats.folders")} value={formatNumber(data.folder_count, lang)} />
        <StatTile
          icon={<Lock />}
          label={t("usage.stats.encrypted")}
          value={formatBytes(data.encrypted.bytes, lang)}
          sub={
            data.file_count > 0
              ? t("usage.stats.encryptedShare", { percent: percent(data.encrypted.count, data.file_count) })
              : undefined
          }
        />
        <StatTile
          icon={<Trash2 />}
          label={t("usage.stats.trash")}
          value={formatBytes(data.trash.bytes, lang)}
          sub={t("usage.items", { count: data.trash.count, formatted: formatNumber(data.trash.count, lang) })}
        >
          <div className="mt-2 flex flex-wrap gap-1">
            {data.trash.count > 0 && (
              <Button size="sm" variant="secondary" onClick={() => setConfirm(true)}>
                {t("usage.emptyTrash")}
              </Button>
            )}
            <Link
              to="/trash"
              className="inline-flex h-7 items-center rounded-md px-2.5 text-xs font-medium text-ink-2 transition-colors hover:bg-hover hover:text-ink"
            >
              {t("usage.viewTrash")}
            </Link>
          </div>
        </StatTile>
      </div>
      <ConfirmDialog
        open={confirm}
        onOpenChange={setConfirm}
        danger
        title={t("usage.emptyTrashTitle")}
        body={t("usage.emptyTrashBody", { count: data.trash.count, size: formatBytes(data.trash.bytes, lang) })}
        confirmLabel={t("usage.emptyTrash")}
        onConfirm={async () => {
          await trash.empty();
          toast.success(t("usage.trashEmptied"));
          invalidate();
          void qc.invalidateQueries({ queryKey: ["storage"] });
        }}
      />
    </>
  );
}

// ---- By type --------------------------------------------------------------------------

function Categories({ data, active, onPick }: { data: StorageSummary; active: StorageCategoryKind | null; onPick: (k: StorageCategoryKind) => void }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const rows = useMemo(() => normalizeCategories(data.categories), [data.categories]);
  const pct = shares(rows.map((r) => r.bytes));
  const max = rows[0]?.bytes ?? 0;
  return (
    <Card title={t("usage.breakdown")}>
      <ul className="grid grid-cols-1 gap-2 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
        {rows.map((r: StorageCategory, i) => {
          const name = t(`usage.cat.${r.kind}`);
          const empty = r.count === 0 && r.bytes === 0;
          return (
            <li key={r.kind}>
              <button
                type="button"
                disabled={empty}
                aria-pressed={active === r.kind}
                aria-label={t("usage.showCategory", { name })}
                onClick={() => onPick(r.kind)}
                className={cn(
                  "group flex w-full flex-col gap-3 rounded-xl border p-3 text-left transition-colors",
                  active === r.kind ? "border-accent-line bg-accent-soft" : "border-line hover:bg-hover",
                  empty && "opacity-50",
                )}
              >
                <span className="flex items-center gap-3">
                  <CategoryTile kind={r.kind} />
                  <span className="min-w-0 flex-1">
                    <span className="block truncate text-sm font-medium">{name}</span>
                    <span className="block truncate text-xs text-ink-2 tabular">
                      {t("usage.files", { count: r.count, formatted: formatNumber(r.count, lang) })}
                      {r.bytes > 0 ? ` · ${pct[i] === null ? t("usage.shareTiny") : t("usage.share", { percent: pct[i] })}` : ""}
                    </span>
                  </span>
                  <span className="text-sm font-semibold tabular">{formatBytes(r.bytes, lang)}</span>
                </span>
                <span className="h-1 w-full overflow-hidden rounded-full bg-line" aria-hidden>
                  <span
                    className="block h-full rounded-full transition-[width] duration-500 ease-out"
                    style={{ width: `${barFraction(r.bytes, max) * 100}%`, background: CATEGORY_HUE[r.kind] }}
                  />
                </span>
              </button>
            </li>
          );
        })}
      </ul>
    </Card>
  );
}

// ---- Largest folders + monthly growth -----------------------------------------------------

function TopFolders({ data }: { data: StorageSummary }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const navigate = useNavigate();
  const max = data.top_folders[0]?.bytes ?? 0;
  return (
    <Card title={t("usage.folders")} lead={t("usage.foldersLead")}>
      {data.top_folders.length === 0 ? (
        <p className="py-6 text-center text-sm text-ink-2">{t("usage.noFolders")}</p>
      ) : (
        <ul className="-mx-2 flex flex-col">
          {data.top_folders.map((f) => (
            <li key={f.id}>
              <button
                type="button"
                onClick={() => navigate(`/files/${f.id}`)}
                className="flex w-full items-center gap-3 rounded-lg px-2 py-2 text-left transition-colors hover:bg-hover"
              >
                <FolderGlyph size={24} />
                <span className="min-w-0 flex-1">
                  <span className="flex items-baseline gap-2">
                    <span className="min-w-0 flex-1 truncate text-sm font-medium">{f.name}</span>
                    <span className="text-sm tabular">{formatBytes(f.bytes, lang)}</span>
                  </span>
                  <span className="mt-1.5 block h-1 overflow-hidden rounded-full bg-line" aria-hidden>
                    <span className="block h-full rounded-full bg-folder" style={{ width: `${barFraction(f.bytes, max) * 100}%` }} />
                  </span>
                  <span className="mt-1 block text-2xs text-ink-2 tabular">
                    {t("usage.files", { count: f.file_count, formatted: formatNumber(f.file_count, lang) })}
                  </span>
                </span>
              </button>
            </li>
          ))}
        </ul>
      )}
    </Card>
  );
}

function Growth({ data }: { data: StorageSummary }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const short = useMemo(() => new Intl.DateTimeFormat(lang, { month: "short", timeZone: "UTC" }), [lang]);
  const long = useMemo(() => new Intl.DateTimeFormat(lang, { month: "long", year: "numeric", timeZone: "UTC" }), [lang]);
  const max = data.monthly.reduce((m, x) => Math.max(m, x.bytes), 0);
  const peak = data.monthly.find((m) => m.bytes === max);
  return (
    <Card title={t("usage.growth")} lead={t("usage.growthLead")}>
      {max === 0 ? (
        <p className="py-6 text-center text-sm text-ink-2">{t("usage.growthNone")}</p>
      ) : (
        <>
          <ul className="flex h-36 items-end gap-1.5 border-b border-line" role="list">
            {data.monthly.map((m) => {
              const d = monthDate(m);
              const tip = t("usage.growthTip", {
                month: long.format(d),
                size: formatBytes(m.bytes, lang),
                files: t("usage.files", { count: m.count, formatted: formatNumber(m.count, lang) }),
              });
              const isPeak = m === peak;
              return (
                <li key={m.month} className="flex h-full min-w-0 flex-1 flex-col justify-end" title={tip} aria-label={tip}>
                  {isPeak && <span className="mb-1 self-center whitespace-nowrap text-2xs text-ink-2 tabular">{formatBytes(m.bytes, lang)}</span>}
                  <div
                    className="w-full rounded-t-md bg-accent transition-[height] duration-500 ease-out"
                    style={{ height: `${barFraction(m.bytes, max) * 100}%`, maxHeight: isPeak ? "calc(100% - 1.25rem)" : "100%" }}
                  />
                </li>
              );
            })}
          </ul>
          <ul className="mt-1.5 flex gap-1.5" aria-hidden>
            {data.monthly.map((m, i) => (
              <li key={m.month} className="min-w-0 flex-1 text-center text-2xs text-ink-3">
                <span className={cn(i % 2 === 1 && "max-sm:hidden")}>{short.format(monthDate(m))}</span>
              </li>
            ))}
          </ul>
        </>
      )}
    </Card>
  );
}

// ---- Largest files ---------------------------------------------------------------------------

function FileRow({ node, max, onTrash }: { node: LocatedNode; max: number; onTrash: (n: LocatedNode) => void }) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const navigate = useNavigate();
  const open = () => navigate(node.parent_id && node.parent_id !== "0" ? `/files/${node.parent_id}` : "/files");
  return (
    <li className="group flex items-center gap-3 rounded-lg px-2 py-2 transition-colors hover:bg-hover">
      <FileIcon node={node} />
      <div className="min-w-0 flex-1">
        <p className="truncate text-sm font-medium" title={node.name}>
          {node.name}
        </p>
        <p className="truncate text-xs text-ink-2">
          {node.parent_path || "/"} · {formatDate(node.modified_at, lang)}
        </p>
        <div className="mt-1.5 h-0.5 w-full overflow-hidden rounded-full bg-line" aria-hidden>
          <div className="h-full rounded-full bg-accent/70" style={{ width: `${barFraction(node.size, max) * 100}%` }} />
        </div>
      </div>
      <span className="w-20 shrink-0 text-right text-sm font-medium tabular">{formatBytes(node.size, lang)}</span>
      <div className="flex shrink-0 items-center">
        <IconButton size="sm" label={t("usage.openFolder")} onClick={open}>
          <FolderOpen className="size-4" />
        </IconButton>
        <IconButton size="sm" label={t("usage.download")} onClick={() => downloadNodes([node])}>
          <ArrowDown className="size-4" />
        </IconButton>
        <IconButton size="sm" label={t("usage.moveToTrash")} onClick={() => onTrash(node)} className="hover:text-danger">
          <Trash2 className="size-4" />
        </IconButton>
      </div>
    </li>
  );
}

const PAGE = 25;

const LargestFiles = ({ category, onCategory, sectionRef }: { category: StorageCategoryKind | null; onCategory: (k: StorageCategoryKind | null) => void; sectionRef: React.RefObject<HTMLDivElement | null> }) => {
  const { t } = useTranslation();
  const actions = useNodeActions();
  const query = useInfiniteQuery({
    queryKey: ["storage", "files", category ?? "all"],
    initialPageParam: null as string | null,
    queryFn: ({ pageParam, signal }) => storage.files({ category: category ?? undefined, cursor: pageParam, limit: PAGE }, signal),
    getNextPageParam: (last) => last.next_cursor ?? undefined,
  });
  const items = useMemo(() => query.data?.pages.flatMap((p) => p.items) ?? [], [query.data]);
  const max = items[0]?.size ?? 0;
  const kinds: (StorageCategoryKind | null)[] = [null, "photos", "videos", "audio", "documents", "archives", "code", "other"];

  return (
    <div ref={sectionRef} className="scroll-mt-4">
      <Card title={t("usage.largest")} lead={t("usage.largestLead")}>
        <div role="group" aria-label={t("usage.filterLabel")} className="-mt-1 mb-3 flex flex-wrap gap-1.5">
          {kinds.map((k) => (
            <button
              key={k ?? "all"}
              type="button"
              aria-pressed={category === k}
              onClick={() => onCategory(k)}
              className={cn(
                "h-7 rounded-full border px-3 text-xs font-medium transition-colors",
                category === k ? "border-accent-line bg-accent-soft text-accent" : "border-line text-ink-2 hover:bg-hover hover:text-ink",
              )}
            >
              {k === null ? t("usage.all") : t(`usage.cat.${k}`)}
            </button>
          ))}
        </div>
        {query.isPending ? (
          <div className="flex justify-center py-10">
            <Spinner />
          </div>
        ) : query.isError ? (
          <Notice tone="danger" action={<Button size="sm" onClick={() => void query.refetch()}>{t("common.retry")}</Button>}>
            {errorMessage(query.error, t)}
          </Notice>
        ) : items.length === 0 ? (
          <p className="py-8 text-center text-sm text-ink-2">{t("usage.noFiles")}</p>
        ) : (
          <>
            <ul className="-mx-2 flex flex-col">
              {items.map((n) => (
                <FileRow key={n.id} node={n} max={max} onTrash={(x) => void actions.moveToTrash([x])} />
              ))}
            </ul>
            {query.hasNextPage && (
              <div className="mt-3 flex justify-center">
                <Button size="sm" loading={query.isFetchingNextPage} onClick={() => void query.fetchNextPage()}>
                  {t("usage.showMore")}
                </Button>
              </div>
            )}
          </>
        )}
      </Card>
    </div>
  );
};

// ---- Page --------------------------------------------------------------------------------------

export default function StoragePage() {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const [category, setCategory] = useState<StorageCategoryKind | null>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const pendingScroll = useRef(false);
  const query = useQuery({
    queryKey: ["storage", "summary"],
    queryFn: ({ signal }) => storage.summary(signal),
    staleTime: 5_000,
  });
  const data = query.data;

  useEffect(() => {
    document.title = `${t("usage.title")} · TelegramDrive`;
  }, [t]);
  useEffect(() => {
    if (pendingScroll.current) {
      pendingScroll.current = false;
      listRef.current?.scrollIntoView?.({ behavior: "smooth", block: "start" });
    }
  }, [category]);

  const pick = (k: StorageCategoryKind | null) => {
    pendingScroll.current = k !== null;
    setCategory((cur) => (cur === k ? null : k));
  };

  const empty = data && data.used_bytes === 0 && data.file_count === 0 && data.folder_count === 0 && data.trash.count === 0;

  return (
    <div className="scroll-thin min-h-0 flex-1 overflow-y-auto">
      <div className="mx-auto flex w-full max-w-5xl flex-col gap-4 px-4 py-4 md:px-6 md:py-6">
        <header className="flex items-center gap-3">
          <h1 className="min-w-0 flex-1 text-lg font-semibold">{t("usage.title")}</h1>
          {data && (
            <span className="hidden text-xs text-ink-3 sm:inline">{t("usage.updated", { time: formatRelative(data.generated_at, lang) })}</span>
          )}
          <IconButton
            label={t("usage.refresh")}
            disabled={query.isFetching}
            onClick={() => {
              void query.refetch();
            }}
          >
            <RefreshCw className={cn("size-4", query.isFetching && "animate-spin")} />
          </IconButton>
        </header>

        {query.isPending ? (
          <div className="flex justify-center py-24">
            <Spinner />
          </div>
        ) : query.isError || !data ? (
          <Notice tone="danger" action={<Button size="sm" onClick={() => void query.refetch()}>{t("common.retry")}</Button>}>
            {errorMessage(query.error, t)}
          </Notice>
        ) : (
          <>
            <Hero data={data} onPick={pick} />
            {empty ? (
              <EmptyState
                icon={<ArrowUp className="size-10" strokeWidth={1.4} />}
                title={t("usage.emptyTitle")}
                body={t("usage.emptyBody")}
              />
            ) : (
              <>
                <Tiles data={data} />
                <Categories data={data} active={category} onPick={pick} />
                <div className="grid gap-4 lg:grid-cols-2">
                  <TopFolders data={data} />
                  <Growth data={data} />
                </div>
              </>
            )}
            <BandwidthCard />
            {!empty && <LargestFiles category={category} onCategory={pick} sectionRef={listRef} />}
          </>
        )}
      </div>
    </div>
  );
}
