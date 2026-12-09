import { cn } from "@/lib/cn";

/** TelegramDrive mark: a folder whose flap folds into a paper plane. */
export function BrandMark({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 32 32" className={cn("shrink-0", className)} aria-hidden>
      <rect width="32" height="32" rx="8" fill="var(--accent)" />
      <path
        d="M8 11.5c0-1.4 1.1-2.5 2.5-2.5h4l2 2h5c1.4 0 2.5 1.1 2.5 2.5v7c0 1.4-1.1 2.5-2.5 2.5h-11C9.1 23 8 21.9 8 20.5z"
        fill="var(--accent-ink)"
        opacity=".95"
      />
      <path d="m12.5 17 6.8-3-1.4 6.2-1.9-1.7-1.3 1.1.2-1.9z" fill="var(--accent)" />
    </svg>
  );
}

export function Wordmark({ className }: { className?: string }) {
  return (
    <span className={cn("flex items-center gap-2.5 font-semibold tracking-[-0.01em] text-ink", className)}>
      <BrandMark className="size-7" />
      <span className="text-[15px]">TelegramDrive</span>
    </span>
  );
}
