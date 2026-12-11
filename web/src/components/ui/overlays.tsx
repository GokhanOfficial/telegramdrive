import * as ContextMenuPrimitive from "@radix-ui/react-context-menu";
import * as DialogPrimitive from "@radix-ui/react-dialog";
import * as DropdownPrimitive from "@radix-ui/react-dropdown-menu";
import * as TabsPrimitive from "@radix-ui/react-tabs";
import { X } from "lucide-react";
import { useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { errorMessage } from "@/api/errors";
import { cn } from "@/lib/cn";
import { Button, Notice } from "./controls";

// ---- Dialog ----------------------------------------------------------------------

export function Dialog({
  open,
  onOpenChange,
  title,
  description,
  children,
  footer,
  width = "md",
  onSubmit,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  description?: ReactNode;
  children?: ReactNode;
  footer?: ReactNode;
  width?: "sm" | "md" | "lg";
  /** Wraps the body in a form; Enter submits. */
  onSubmit?: () => void;
}) {
  const { t } = useTranslation();
  const opener = useRef<HTMLElement | null>(null);
  const w = { sm: "max-w-sm", md: "max-w-md", lg: "max-w-xl" }[width];
  const body = (
    <>
      <div className="flex items-start gap-3 px-5 pt-5">
        <div className="min-w-0 flex-1">
          <DialogPrimitive.Title className="text-base font-semibold text-ink">{title}</DialogPrimitive.Title>
          {description ? (
            <DialogPrimitive.Description className="mt-1 text-sm text-ink-2">{description}</DialogPrimitive.Description>
          ) : (
            <DialogPrimitive.Description className="sr-only">{title}</DialogPrimitive.Description>
          )}
        </div>
        <DialogPrimitive.Close
          aria-label={t("common.close")}
          className="-mt-1 -mr-1.5 inline-flex size-8 items-center justify-center rounded-md text-ink-3 hover:bg-hover hover:text-ink"
        >
          <X className="size-4" />
        </DialogPrimitive.Close>
      </div>
      {children && <div className="scroll-thin max-h-[min(70vh,640px)] overflow-y-auto px-5 pt-4 pb-1">{children}</div>}
      {footer && <div className="flex flex-wrap items-center justify-end gap-2 px-5 pt-4 pb-5">{footer}</div>}
      {!footer && <div className="h-5" />}
    </>
  );
  return (
    <DialogPrimitive.Root open={open} onOpenChange={onOpenChange}>
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="anim-fade fixed inset-0 z-40 bg-[rgb(20_22_26/0.32)]" />
        <DialogPrimitive.Content
          onOpenAutoFocus={() => {
            opener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
          }}
          onCloseAutoFocus={(e) => {
            // The opener may have re-rendered away (e.g. a list row); fall back
            // to the active list so keyboard shortcuts keep working.
            e.preventDefault();
            const back = opener.current?.isConnected ? opener.current : document.querySelector<HTMLElement>("main [role=listbox]");
            back?.focus({ preventScroll: true });
          }}
          className={cn(
            "anim-dialog fixed top-1/2 left-1/2 z-50 w-[calc(100vw-24px)] -translate-x-1/2 -translate-y-1/2 rounded-xl border border-line bg-raised shadow-pop focus:outline-none",
            w,
          )}
        >
          {onSubmit ? (
            <form
              onSubmit={(e: FormEvent) => {
                e.preventDefault();
                onSubmit();
              }}
            >
              {body}
            </form>
          ) : (
            body
          )}
        </DialogPrimitive.Content>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}

export function ConfirmDialog({
  open,
  onOpenChange,
  title,
  body,
  confirmLabel,
  danger,
  onConfirm,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  body?: ReactNode;
  confirmLabel: string;
  danger?: boolean;
  /** A rejection keeps the dialog open and shows the reason inside it. */
  onConfirm: () => Promise<unknown> | void;
}) {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    if (!open) setError(null);
  }, [open]);
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={title}
      description={body}
      width="sm"
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          <Button
            variant={danger ? "danger" : "primary"}
            loading={busy}
            autoFocus
            onClick={async () => {
              setBusy(true);
              setError(null);
              try {
                await onConfirm();
                onOpenChange(false);
              } catch (e) {
                setError(errorMessage(e, t));
              } finally {
                setBusy(false);
              }
            }}
          >
            {confirmLabel}
          </Button>
        </>
      }
    >
      {error && (
        <div role="alert">
          <Notice tone="danger">{error}</Notice>
        </div>
      )}
    </Dialog>
  );
}

/** Mobile bottom sheet (Radix dialog anchored to the bottom edge). */
export function Sheet({
  open,
  onOpenChange,
  title,
  children,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  children: ReactNode;
}) {
  return (
    <DialogPrimitive.Root open={open} onOpenChange={onOpenChange}>
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="anim-fade fixed inset-0 z-40 bg-[rgb(20_22_26/0.32)]" />
        <DialogPrimitive.Content className="anim-sheet safe-bottom fixed inset-x-0 bottom-0 z-50 flex max-h-[85vh] flex-col rounded-t-2xl border-t border-line bg-raised shadow-sheet focus:outline-none">
          <div className="mx-auto mt-2 h-1 w-10 shrink-0 rounded-full bg-line-strong" aria-hidden />
          <DialogPrimitive.Title className="sr-only">{title}</DialogPrimitive.Title>
          <DialogPrimitive.Description className="sr-only">{title}</DialogPrimitive.Description>
          <div className="scroll-thin min-h-0 flex-1 overflow-y-auto">{children}</div>
        </DialogPrimitive.Content>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}

// ---- Menus ------------------------------------------------------------------------

export const menuContentClass =
  "anim-pop z-50 min-w-52 rounded-xl border border-line bg-raised p-1 shadow-pop focus:outline-none";
const itemClass =
  "group relative flex h-8 items-center gap-2.5 rounded-md px-2.5 text-sm text-ink outline-none select-none data-[disabled]:opacity-40 data-[highlighted]:bg-hover";

export interface MenuAction {
  key: string;
  label: string;
  icon?: ReactNode;
  shortcut?: string;
  danger?: boolean;
  disabled?: boolean;
  onSelect: () => void;
}
export type MenuEntry = MenuAction | "separator";

function ItemBody({ a }: { a: MenuAction }) {
  return (
    <>
      <span className={cn("flex size-4 items-center justify-center text-ink-2", a.danger && "text-danger")}>{a.icon}</span>
      <span className={cn("flex-1 truncate", a.danger && "text-danger")}>{a.label}</span>
      {a.shortcut && <span className="pl-4 text-2xs text-ink-3 tabular">{a.shortcut}</span>}
    </>
  );
}

export function DropdownMenu({
  trigger,
  entries,
  align = "start",
  side = "bottom",
}: {
  trigger: ReactNode;
  entries: MenuEntry[];
  align?: "start" | "end" | "center";
  side?: "bottom" | "top" | "right";
}) {
  return (
    <DropdownPrimitive.Root modal={false}>
      <DropdownPrimitive.Trigger asChild>{trigger}</DropdownPrimitive.Trigger>
      <DropdownPrimitive.Portal>
        <DropdownPrimitive.Content align={align} side={side} sideOffset={6} className={menuContentClass}>
          {entries.map((e, i) =>
            e === "separator" ? (
              <DropdownPrimitive.Separator key={`s${i}`} className="mx-2 my-1 h-px bg-line" />
            ) : (
              <DropdownPrimitive.Item key={e.key} disabled={e.disabled} onSelect={e.onSelect} className={itemClass}>
                <ItemBody a={e} />
              </DropdownPrimitive.Item>
            ),
          )}
        </DropdownPrimitive.Content>
      </DropdownPrimitive.Portal>
    </DropdownPrimitive.Root>
  );
}

export function ContextMenu({
  children,
  entries,
  onOpenChange,
}: {
  children: ReactNode;
  entries: MenuEntry[];
  onOpenChange?: (open: boolean) => void;
}) {
  return (
    <ContextMenuPrimitive.Root onOpenChange={onOpenChange} modal={false}>
      <ContextMenuPrimitive.Trigger asChild>{children}</ContextMenuPrimitive.Trigger>
      <ContextMenuPrimitive.Portal>
        <ContextMenuPrimitive.Content className={menuContentClass} collisionPadding={8}>
          {entries.map((e, i) =>
            e === "separator" ? (
              <ContextMenuPrimitive.Separator key={`s${i}`} className="mx-2 my-1 h-px bg-line" />
            ) : (
              <ContextMenuPrimitive.Item key={e.key} disabled={e.disabled} onSelect={e.onSelect} className={itemClass}>
                <ItemBody a={e} />
              </ContextMenuPrimitive.Item>
            ),
          )}
        </ContextMenuPrimitive.Content>
      </ContextMenuPrimitive.Portal>
    </ContextMenuPrimitive.Root>
  );
}

// ---- Tabs -------------------------------------------------------------------------

export const Tabs = TabsPrimitive.Root;
export const TabsContent = TabsPrimitive.Content;

export function TabsList({ children, className }: { children: ReactNode; className?: string }) {
  return <TabsPrimitive.List className={cn("flex gap-5 border-b border-line", className)}>{children}</TabsPrimitive.List>;
}

export function TabsTrigger({ value, children }: { value: string; children: ReactNode }) {
  return (
    <TabsPrimitive.Trigger
      value={value}
      className="-mb-px border-b-2 border-transparent pt-1 pb-2 text-sm text-ink-2 transition-colors hover:text-ink focus-visible:rounded-sm data-[state=active]:border-accent data-[state=active]:font-medium data-[state=active]:text-ink"
    >
      {children}
    </TabsPrimitive.Trigger>
  );
}
