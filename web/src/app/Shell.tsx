import * as DialogPrimitive from "@radix-ui/react-dialog";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Archive,
  ArrowUpDown,
  ChevronRight,
  Clock3,
  ExternalLink,
  EyeOff,
  FolderPlus,
  FolderUp,
  HardDrive,
  KeyRound,
  FilePlus,
  LogOut,
  Menu,
  Monitor,
  Moon,
  Plus,
  Search,
  Send,
  Settings,
  Shield,
  Star,
  Sun,
  Trash2,
  Upload,
  X,
} from "lucide-react";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Link, NavLink, Outlet, useLocation, useMatch, useNavigate, useSearchParams } from "react-router";
import { admin, auth, setup } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import { BrandMark, Wordmark } from "@/components/Brand";
import { Button, IconButton, Notice, PasswordInput, ProgressBar } from "@/components/ui/controls";
import { Dialog, DropdownMenu } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { useFolderDrop } from "@/features/explorer/dnd";
import { TelegramImportHost } from "@/features/imports/TelegramImportHost";
import { StorageSetupBanner } from "@/features/telegram/StorageSetup";
import { TransfersDock } from "@/features/transfers/TransfersDock";
import { ArchiveJobsDock } from "@/features/archive/ArchiveJobsDock";
import { applyLocale } from "@/i18n";
import { cn } from "@/lib/cn";
import { formatBytes } from "@/lib/format";
import { setTheme, useTheme, type ThemePref } from "@/lib/theme";
import { isActive } from "@/upload/manager";
import { entriesFromInput } from "@/upload/collect";
import { UploadProvider, useEnqueueUploads, useUploads } from "@/upload/UploadProvider";
import { commands, currentFolder, dockVisible } from "./commands";
import { FolderTree } from "./FolderTree";
import { meKey, setKeyLocked, signOut, useAuthConfig, useClientConfig, useKeyLocked, useMe, useUser } from "./session";
import { SessionBanner } from "./SessionBanner";
import { broadcastInvalidation } from "./tabSync";

// ---- Sidebar ---------------------------------------------------------------------

function NewMenu({ compact }: { compact?: boolean }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const onFiles = useMatch("/files/*");
  return (
    <DropdownMenu
      trigger={
        <button
          type="button"
          className={cn(
            "inline-flex items-center gap-2.5 rounded-xl border border-line-strong bg-raised font-medium text-ink shadow-[0_1px_2px_rgb(0_0_0/0.06)] transition-colors hover:bg-hover active:bg-press",
            compact ? "size-14 justify-center rounded-2xl" : "h-10 pr-5 pl-3.5 text-sm",
          )}
          aria-label={t("nav.new")}
        >
          <Plus className={cn("text-accent", compact ? "size-6" : "size-[18px]")} strokeWidth={2.4} />
          {!compact && t("nav.new")}
        </button>
      }
      entries={[
        {
          key: "folder",
          label: t("nav.newFolder"),
          icon: <FolderPlus className="size-4" />,
          onSelect: () => {
            if (!onFiles) navigate("/files");
            // Let the explorer mount before it receives the command.
            setTimeout(() => commands.emit("new-folder"), onFiles ? 0 : 50);
          },
        },
        {
          key: "note",
          label: t("nav.newNote"),
          icon: <FilePlus className="size-4" />,
          onSelect: () => {
            if (!onFiles) navigate("/files");
            setTimeout(() => commands.emit("new-note"), onFiles ? 0 : 50);
          },
        },
        "separator",
        { key: "files", label: t("nav.uploadFiles"), icon: <Upload className="size-4" />, onSelect: () => commands.emit("upload-files") },
        { key: "dir", label: t("nav.uploadFolder"), icon: <FolderUp className="size-4" />, onSelect: () => commands.emit("upload-folder") },
        "separator",
        { key: "tgimport", label: t("nav.telegramImport"), icon: <Send className="size-4" />, onSelect: () => commands.emit("telegram-import") },
      ]}
    />
  );
}

function NavItem({
  to,
  icon,
  label,
  badge,
  end,
  onNavigate,
  dropTarget,
}: {
  to: string;
  icon: ReactNode;
  label: string;
  badge?: ReactNode;
  end?: boolean;
  onNavigate?: () => void;
  dropTarget?: boolean;
}) {
  const { t } = useTranslation();
  const drop = useFolderDrop(dropTarget ? { id: "0", name: t("nav.myFiles") } : null);
  return (
    <NavLink
      to={to}
      end={end}
      onClick={onNavigate}
      draggable={false}
      {...drop.props}
      className={({ isActive }) =>
        cn(
          "flex h-9 items-center gap-3 rounded-full pr-3 pl-3.5 text-sm transition-colors",
          isActive ? "bg-accent-soft font-medium text-accent" : "text-ink hover:bg-hover",
          drop.over && "ring-1 ring-accent ring-inset",
        )
      }
    >
      <span className="flex size-[18px] items-center justify-center [&>svg]:size-[18px]">{icon}</span>
      <span className="flex-1 truncate">{label}</span>
      {badge}
    </NavLink>
  );
}

function Quota({ onNavigate }: { onNavigate?: () => void }) {
  const { t, i18n } = useTranslation();
  const user = useUser();
  const used = user.used_bytes;
  const quota = user.quota_bytes;
  const ratio = quota ? used / quota : 0;
  return (
    <NavLink
      to="/storage"
      onClick={onNavigate}
      title={t("usage.open")}
      className={({ isActive }) =>
        cn(
          "group block border-t border-line px-4 pt-3 pb-4 transition-colors",
          isActive ? "bg-accent-soft" : "hover:bg-hover",
        )
      }
    >
      <div className="flex items-center gap-2 text-xs text-ink-2">
        <HardDrive className="size-3.5" />
        <span className="flex-1">{t("quota.storage")}</span>
        <ChevronRight className="size-3.5 opacity-0 transition-opacity group-hover:opacity-100 group-focus-visible:opacity-100" aria-hidden />
      </div>
      {quota !== null && (
        <ProgressBar
          className="mt-2"
          value={used}
          max={quota}
          tone={ratio > 0.95 ? "danger" : ratio > 0.85 ? "warn" : "accent"}
          label={t("quota.storage")}
        />
      )}
      <p className="mt-2 text-xs text-ink-2 tabular">
        {quota === null
          ? t("quota.usedUnlimited", { used: formatBytes(used, i18n.language) })
          : t("quota.usedOf", { used: formatBytes(used, i18n.language), total: formatBytes(quota, i18n.language) })}
      </p>
    </NavLink>
  );
}

function TransfersBadge() {
  const active = useUploads().filter(isActive).length;
  return active > 0 ? (
    <span className="rounded-full bg-accent px-1.5 text-2xs font-semibold text-accent-ink tabular">{active}</span>
  ) : null;
}

export function Sidebar({ onNavigate }: { onNavigate?: () => void }) {
  const { t } = useTranslation();
  const user = useUser();
  const filesMatch = useMatch("/files/:id");
  const filesRoot = useMatch("/files");
  const activeId = filesMatch?.params.id ?? (filesRoot ? "0" : null);
  return (
    <nav className="flex h-full min-h-0 flex-col" aria-label={t("nav.main")}>
      <div className="px-3 pt-3 pb-3">
        <NewMenu />
      </div>
      <div className="scroll-thin min-h-0 flex-1 overflow-y-auto px-2">
        <NavItem to="/files" end icon={<HardDrive />} label={t("nav.myFiles")} onNavigate={onNavigate} dropTarget />
        <FolderTree activeId={activeId} onNavigate={onNavigate} />
        <NavItem to="/recent" icon={<Clock3 />} label={t("nav.recent")} onNavigate={onNavigate} />
        <NavItem to="/starred" icon={<Star />} label={t("nav.starred")} onNavigate={onNavigate} />
        <NavItem
          to="/transfers"
          icon={<ArrowUpDown />}
          label={t("nav.transfers")}
          onNavigate={onNavigate}
          badge={<TransfersBadge />}
        />
        <NavItem to="/archived" icon={<Archive />} label={t("nav.archived")} onNavigate={onNavigate} />
        <NavItem to="/hidden" icon={<EyeOff />} label={t("nav.hidden")} onNavigate={onNavigate} />
        <NavItem to="/trash" icon={<Trash2 />} label={t("nav.trash")} onNavigate={onNavigate} />
        {user.role === "admin" && (
          <>
            <div className="mx-3 my-2 h-px bg-line" />
            <NavItem to="/admin" icon={<Shield />} label={t("nav.admin")} onNavigate={onNavigate} />
          </>
        )}
      </div>
      <Quota onNavigate={onNavigate} />
    </nav>
  );
}

// ---- Top bar -------------------------------------------------------------------------

/** Builds a /search URL for `q`, keeping any active filters from `current`. */
function searchUrl(q: string, current: URLSearchParams | null): string {
  const next = new URLSearchParams(current ?? undefined);
  if (q) next.set("q", q);
  else next.delete("q");
  const qs = next.toString();
  return qs ? `/search?${qs}` : "/search";
}

export function SearchBox({ autoFocus, onDone }: { autoFocus?: boolean; onDone?: () => void }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const [params] = useSearchParams();
  const onSearch = useMatch("/search");
  const urlQ = onSearch ? (params.get("q") ?? "") : "";
  const [value, setValue] = useState(urlQ);
  const [lastUrlQ, setLastUrlQ] = useState(urlQ);
  const ref = useRef<HTMLInputElement>(null);

  if (urlQ !== lastUrlQ) {
    setLastUrlQ(urlQ);
    if (value.trim() !== urlQ.trim()) setValue(urlQ);
  }

  useEffect(() => {
    if (!onSearch) setValue("");
  }, [onSearch]);

  // "/" focuses search from anywhere outside a text field.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const el = e.target as HTMLElement;
      if (e.key === "/" && !e.ctrlKey && !e.metaKey && !el.closest("input,textarea,select,[contenteditable]")) {
        e.preventDefault();
        ref.current?.focus();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  // Live results once the user pauses typing.
  useEffect(() => {
    const q = value.trim();
    const currentQ = (params.get("q") ?? "").trim();
    if (!onSearch && !q) return;
    if (onSearch && q === currentQ) return;
    const id = setTimeout(() => navigate(searchUrl(q, onSearch ? params : null), { replace: !!onSearch }), 350);
    return () => clearTimeout(id);
  }, [value, navigate, onSearch, params]);

  return (
    <form
      role="search"
      className="relative w-full max-w-[640px]"
      onSubmit={(e) => {
        e.preventDefault();
        const q = value.trim();
        if (q) navigate(searchUrl(q, onSearch ? params : null));
        onDone?.();
      }}
    >
      <Search className="pointer-events-none absolute top-1/2 left-3.5 size-4 -translate-y-1/2 text-ink-3" />
      <input
        ref={ref}
        type="search"
        value={value}
        autoFocus={autoFocus}
        onChange={(e) => setValue(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Escape") {
            setValue("");
            ref.current?.blur();
            onDone?.();
          }
        }}
        placeholder={t("search.placeholder")}
        aria-label={t("search.label")}
        className="h-10 w-full rounded-full border border-transparent bg-hover pr-10 pl-10 text-sm text-ink transition-[background-color,border-color] outline-none placeholder:text-ink-3 hover:bg-press focus:border-line-strong focus:bg-raised focus-visible:shadow-none [&::-webkit-search-cancel-button]:hidden"
      />
      <kbd className="pointer-events-none absolute top-1/2 right-3 hidden h-5 -translate-y-1/2 items-center rounded border border-line-strong px-1.5 text-2xs text-ink-3 md:inline-flex">
        /
      </kbd>
    </form>
  );
}

function TransfersButton() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const uploads = useUploads();
  const active = uploads.filter(isActive);
  const waiting = uploads.some((u) => u.state === "needs_file" || u.state === "error");
  let ratio = 0;
  const total = active.reduce((s, u) => s + u.size, 0);
  if (total > 0) ratio = active.reduce((s, u) => s + u.sent, 0) / total;
  return (
    <IconButton
      label={t("nav.transfers")}
      onClick={() => {
        if (window.matchMedia("(min-width: 768px)").matches) dockVisible.set(!dockVisible.get());
        else navigate("/transfers");
      }}
      className="relative"
    >
      <ArrowUpDown className="size-[18px]" />
      {active.length > 0 && (
        <>
          <svg className="pointer-events-none absolute inset-0.5 -rotate-90" viewBox="0 0 32 32" aria-hidden>
            <circle cx="16" cy="16" r="14.5" fill="none" stroke="var(--accent)" strokeWidth="2" strokeDasharray={91.1} strokeDashoffset={91.1 * (1 - ratio)} strokeLinecap="round" />
          </svg>
          <span className="absolute -top-0.5 -right-0.5 min-w-4 rounded-full bg-accent px-1 text-[10px] leading-4 font-semibold text-accent-ink tabular">
            {active.length}
          </span>
        </>
      )}
      {active.length === 0 && waiting && <span className="absolute top-1.5 right-1.5 size-2 rounded-full bg-warn" />}
    </IconButton>
  );
}

export function AccountMenu() {
  const { t, i18n } = useTranslation();
  const config = useAuthConfig().data;
  const portal = config?.portal_settings_url;
  const user = useUser();
  const theme = useTheme();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const themes: { v: ThemePref; icon: ReactNode }[] = [
    { v: "system", icon: <Monitor className="size-4" /> },
    { v: "light", icon: <Sun className="size-4" /> },
    { v: "dark", icon: <Moon className="size-4" /> },
  ];
  const nextTheme = themes[(themes.findIndex((x) => x.v === theme) + 1) % themes.length]!;
  return (
    <DropdownMenu
      align="end"
      trigger={
        <button
          type="button"
          aria-label={t("nav.account")}
          className="ml-1 inline-flex size-9 items-center justify-center rounded-full bg-ink text-sm font-semibold text-paper uppercase hover:opacity-90"
        >
          {user.username.slice(0, 1)}
        </button>
      }
      entries={[
        {
          key: "who",
          label: `${user.username} · ${t(`roles.${user.role}`)}`,
          icon: <KeyRound className="size-4" />,
          disabled: true,
          onSelect: () => undefined,
        },
        "separator",
        { key: "settings", label: t("nav.settings"), icon: <Settings className="size-4" />, onSelect: () => navigate("/settings") },
        ...(portal
          ? [{ key: "portal", label: t("nav.accountPortal"), icon: <ExternalLink className="size-4" />, onSelect: () => void window.open(portal, "_blank", "noopener") }]
          : []),
        {
          key: "theme",
          label: t("settings.themeNext", { theme: t(`settings.themes.${nextTheme.v}`) }),
          icon: nextTheme.icon,
          onSelect: () => setTheme(nextTheme.v),
        },
        {
          key: "lang",
          label: i18n.language === "tr" ? "English" : "Türkçe",
          icon: <span className="text-2xs font-semibold">{i18n.language === "tr" ? "EN" : "TR"}</span>,
          onSelect: async () => {
            const next = i18n.language === "tr" ? "en" : "tr";
            applyLocale(next);
            try {
              const me = await auth.updateMe({ locale: next });
              qc.setQueryData(meKey, me);
            } catch (e) {
              toast.error(errorMessage(e, t));
            }
          },
        },
        "separator",
        {
          key: "logout",
          label: t("nav.signOut"),
          icon: <LogOut className="size-4" />,
          onSelect: async () => {
            if (!config) return;
            try {
              await signOut(config.kratos_public_url);
              qc.clear();
              navigate("/login", { replace: true });
            } catch (e) {
              toast.error(errorMessage(e, t));
            }
          },
        },
      ]}
    />
  );
}

// ---- Banners and dialogs ------------------------------------------------------------

function UnlockDialog() {
  const { t } = useTranslation();
  const user = useUser();
  const locked = useKeyLocked();
  const qc = useQueryClient();
  const [open, setOpen] = useState(false);
  const [pass, setPass] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  if (!locked) return null;
  return (
    <>
      <Notice
        tone="warn"
        icon={<KeyRound className="size-4 text-warn" />}
        className="mx-3 mt-3 md:mx-4"
        action={
          user.role === "admin" ? (
            <Button size="sm" variant="secondary" onClick={() => setOpen(true)}>
              {t("unlock.action")}
            </Button>
          ) : undefined
        }
      >
        {user.role === "admin" ? t("unlock.bannerAdmin") : t("unlock.bannerUser")}
      </Notice>
      <Dialog
        open={open}
        onOpenChange={setOpen}
        title={t("unlock.title")}
        description={t("unlock.body")}
        width="sm"
        onSubmit={async () => {
          setBusy(true);
          setError(null);
          try {
            await admin.unlock(pass);
            setKeyLocked(false);
            setOpen(false);
            setPass("");
            toast.success(t("unlock.done"));
            void qc.invalidateQueries();
            broadcastInvalidation(qc, [["me"], ["children"], ["node"], ["tree"], ["search"], ["recent"], ["storage"]]);
          } catch (e) {
            setError(errorMessage(e, t));
          } finally {
            setBusy(false);
          }
        }}
        footer={
          <>
            <Button variant="ghost" onClick={() => setOpen(false)}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" variant="primary" loading={busy} disabled={!pass}>
              {t("unlock.action")}
            </Button>
          </>
        }
      >
        <PasswordInput
          autoFocus
          value={pass}
          onChange={(e) => setPass(e.target.value)}
          placeholder={t("setup.passphrase")}
          aria-label={t("setup.passphrase")}
          aria-invalid={!!error}
          autoComplete="off"
        />
        {error && <p className="mt-2 text-xs text-danger">{error}</p>}
      </Dialog>
    </>
  );
}

/** Where uploading happens, so a "can't upload yet" hint is useful. */
const UPLOAD_ROUTES = /^\/(files|recent|transfers)(\/|$)/;

/**
 * At most one setup banner: the administrator's unfinished server setup wins,
 * otherwise the user's own storage onboarding.
 */
function SetupBanner() {
  const { t } = useTranslation();
  const user = useUser();
  const me = useMe().data;
  const { pathname } = useLocation();
  const status = useQuery({ queryKey: ["setup"], queryFn: setup.status, staleTime: 30_000, enabled: user.role === "admin" });
  const step = status.data?.step;
  if (user.role !== "admin" || !step || step === "done") {
    // Only an explicit `false`: older answers without the field stay quiet.
    return me?.storage_ready === false && UPLOAD_ROUTES.test(pathname) ? <StorageSetupBanner me={me} /> : null;
  }
  return (
    <Notice
      tone="accent"
      className="mx-3 mt-3 md:mx-4"
      action={
        <Link to="/setup">
          <Button size="sm" variant="primary">
            {t("setup.finish")}
          </Button>
        </Link>
      }
    >
      {step === "accounts" ? t("setup.bannerAccounts") : t("setup.bannerChannel")}
    </Notice>
  );
}

/** Hidden pickers driven by the "New" menu. */
function UploadPickers() {
  const enqueue = useEnqueueUploads();
  const files = useRef<HTMLInputElement>(null);
  const dir = useRef<HTMLInputElement>(null);
  useEffect(
    () =>
      commands.on((c) => {
        if (c === "upload-files") files.current?.click();
        if (c === "upload-folder") dir.current?.click();
      }),
    [],
  );
  const onPick = (input: HTMLInputElement | null) => {
    if (!input?.files?.length) return;
    void enqueue(entriesFromInput(input.files, currentFolder.get()));
    input.value = "";
  };
  return (
    <>
      <input ref={files} type="file" multiple hidden onChange={(e) => onPick(e.currentTarget)} />
      <input
        ref={dir}
        type="file"
        hidden
        onChange={(e) => onPick(e.currentTarget)}
        {...({ webkitdirectory: "", directory: "" } as Record<string, string>)}
      />
    </>
  );
}

// ---- Layout ----------------------------------------------------------------------------

export function Shell() {
  const { t } = useTranslation();
  const user = useUser();
  const config = useClientConfig();
  const location = useLocation();
  const [drawer, setDrawer] = useState(false);
  const [mobileSearch, setMobileSearch] = useState(false);

  useEffect(() => setDrawer(false), [location.pathname]);
  // Outside the explorer, "New" targets the root folder.
  useEffect(() => {
    if (!location.pathname.startsWith("/files")) currentFolder.set("0");
  }, [location.pathname]);

  return (
    <UploadProvider userId={user.id} concurrency={config.upload_concurrency} dedupMinBytes={config.dedup_min_bytes}>
      <div className="flex h-full flex-col bg-paper">
        <header className="flex h-14 shrink-0 items-center gap-2 border-b border-line bg-shelf pr-2 pl-2 md:pr-3 lg:grid lg:grid-cols-[248px_1fr_auto] lg:gap-0 lg:pl-0">
          <div className="flex items-center gap-1 lg:pl-4">
            <IconButton label={t("nav.menu")} className="lg:hidden" onClick={() => setDrawer(true)}>
              <Menu className="size-5" />
            </IconButton>
            <Link to="/files" className="rounded-md px-1 py-1" aria-label="TelegramDrive">
              <Wordmark className="hidden sm:flex" />
              <BrandMark className="size-7 sm:hidden" />
            </Link>
          </div>
          <div className="hidden min-w-0 flex-1 justify-start md:flex lg:pl-2">
            <SearchBox />
          </div>
          <div className="ml-auto flex items-center gap-0.5">
            <IconButton label={t("search.label")} className="md:hidden" onClick={() => setMobileSearch(true)}>
              <Search className="size-[18px]" />
            </IconButton>
            <TransfersButton />
            <Link to="/settings" className="hidden sm:block" tabIndex={-1}>
              <IconButton label={t("nav.settings")}>
                <Settings className="size-[18px]" />
              </IconButton>
            </Link>
            <AccountMenu />
          </div>
          {mobileSearch && (
            <div className="anim-fade absolute inset-x-0 top-0 z-30 flex h-14 items-center gap-2 border-b border-line bg-shelf px-2 md:hidden">
              <SearchBox autoFocus onDone={() => setMobileSearch(false)} />
              <IconButton label={t("common.close")} onClick={() => setMobileSearch(false)}>
                <X className="size-5" />
              </IconButton>
            </div>
          )}
        </header>
        <div className="flex min-h-0 flex-1">
          <aside className="hidden w-[248px] shrink-0 border-r border-line bg-shelf lg:block">
            <Sidebar />
          </aside>
          <main className="flex min-w-0 flex-1 flex-col">
            <SessionBanner />
            <UnlockDialog />
            <SetupBanner />
            <Outlet />
          </main>
        </div>
      </div>

      <DialogPrimitive.Root open={drawer} onOpenChange={setDrawer}>
        <DialogPrimitive.Portal>
          <DialogPrimitive.Overlay className="anim-fade fixed inset-0 z-40 bg-[rgb(20_22_26/0.32)] lg:hidden" />
          <DialogPrimitive.Content className="anim-panel fixed inset-y-0 left-0 z-50 w-[min(300px,85vw)] border-r border-line bg-shelf shadow-pop focus:outline-none lg:hidden">
            <DialogPrimitive.Title className="sr-only">{t("nav.main")}</DialogPrimitive.Title>
            <DialogPrimitive.Description className="sr-only">{t("nav.main")}</DialogPrimitive.Description>
            <div className="flex h-14 items-center border-b border-line px-4">
              <Wordmark />
            </div>
            <div className="h-[calc(100%-3.5rem)]">
              <Sidebar onNavigate={() => setDrawer(false)} />
            </div>
          </DialogPrimitive.Content>
        </DialogPrimitive.Portal>
      </DialogPrimitive.Root>

      <MobileNewButton />
      <UploadPickers />
      <TelegramImportHost />
      {/* Archive jobs sit above the transfers panel; both stack bottom-right. */}
      <div className="pointer-events-none fixed right-4 bottom-20 z-30 flex flex-col items-end gap-3 md:bottom-4 [&>*]:pointer-events-auto">
        <ArchiveJobsDock />
        <TransfersDock />
      </div>
    </UploadProvider>
  );
}

function MobileNewButton() {
  const onFiles = useMatch("/files/*");
  if (!onFiles) return null;
  return (
    <div className="safe-bottom fixed right-4 bottom-4 z-20 lg:hidden">
      <NewMenu compact />
    </div>
  );
}
