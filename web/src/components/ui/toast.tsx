import { CircleAlert, CircleCheck, Info, X } from "lucide-react";
import { useEffect, useSyncExternalStore, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { cn } from "@/lib/cn";

type Tone = "info" | "success" | "error";

export interface ToastItem {
  id: number;
  tone: Tone;
  message: ReactNode;
  action?: { label: string; onClick: () => void };
  duration: number;
}

let items: ToastItem[] = [];
let seq = 1;
const listeners = new Set<() => void>();
const emit = () => listeners.forEach((l) => l());

function push(tone: Tone, message: ReactNode, opts: { action?: ToastItem["action"]; duration?: number } = {}) {
  const id = seq++;
  items = [...items.slice(-3), { id, tone, message, action: opts.action, duration: opts.duration ?? (tone === "error" ? 7000 : 4000) }];
  emit();
  return id;
}

export const toast = {
  info: (m: ReactNode, o?: { action?: ToastItem["action"]; duration?: number }) => push("info", m, o),
  success: (m: ReactNode, o?: { action?: ToastItem["action"]; duration?: number }) => push("success", m, o),
  error: (m: ReactNode, o?: { action?: ToastItem["action"]; duration?: number }) => push("error", m, o),
  dismiss: (id: number) => {
    items = items.filter((t) => t.id !== id);
    emit();
  },
};

function ToastView({ item }: { item: ToastItem }) {
  const { t } = useTranslation();
  useEffect(() => {
    const timer = setTimeout(() => toast.dismiss(item.id), item.duration);
    return () => clearTimeout(timer);
  }, [item.id, item.duration]);
  const Icon = item.tone === "error" ? CircleAlert : item.tone === "success" ? CircleCheck : Info;
  return (
    <div
      role={item.tone === "error" ? "alert" : "status"}
      className="anim-pop pointer-events-auto flex w-full max-w-sm items-start gap-2.5 rounded-xl border border-line bg-raised py-2.5 pr-2 pl-3 text-sm text-ink shadow-pop"
    >
      <Icon
        className={cn(
          "mt-0.5 size-4 shrink-0",
          item.tone === "error" ? "text-danger" : item.tone === "success" ? "text-ok" : "text-ink-2",
        )}
      />
      <div className="min-w-0 flex-1 py-px">{item.message}</div>
      {item.action && (
        <button
          className="shrink-0 rounded-md px-2 py-0.5 text-sm font-medium text-accent hover:bg-accent-soft"
          onClick={() => {
            item.action!.onClick();
            toast.dismiss(item.id);
          }}
        >
          {item.action.label}
        </button>
      )}
      <button
        aria-label={t("common.close")}
        onClick={() => toast.dismiss(item.id)}
        className="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-ink-3 hover:bg-hover hover:text-ink"
      >
        <X className="size-3.5" />
      </button>
    </div>
  );
}

export function Toaster() {
  const list = useSyncExternalStore(
    (fn) => {
      listeners.add(fn);
      return () => listeners.delete(fn);
    },
    () => items,
  );
  return (
    <div
      aria-live="polite"
      className="pointer-events-none fixed inset-x-0 bottom-4 z-[60] flex flex-col items-center gap-2 px-3 sm:right-auto sm:left-4 sm:items-start"
    >
      {list.map((item) => (
        <ToastView key={item.id} item={item} />
      ))}
    </div>
  );
}
