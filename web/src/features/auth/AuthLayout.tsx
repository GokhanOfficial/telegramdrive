import { Monitor, Moon, Sun } from "lucide-react";
import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Wordmark } from "@/components/Brand";
import { applyLocale } from "@/i18n";
import { cn } from "@/lib/cn";
import { setTheme, useTheme, type ThemePref } from "@/lib/theme";

export function Preferences({ className }: { className?: string }) {
  const { t, i18n } = useTranslation();
  const theme = useTheme();
  const opts: { v: ThemePref; icon: ReactNode }[] = [
    { v: "system", icon: <Monitor className="size-3.5" /> },
    { v: "light", icon: <Sun className="size-3.5" /> },
    { v: "dark", icon: <Moon className="size-3.5" /> },
  ];
  return (
    <div className={cn("flex items-center gap-3 text-xs text-ink-2", className)}>
      <div className="flex rounded-full border border-line p-0.5" role="group" aria-label={t("settings.theme")}>
        {opts.map((o) => (
          <button
            key={o.v}
            type="button"
            onClick={() => setTheme(o.v)}
            aria-pressed={theme === o.v}
            aria-label={t(`settings.themes.${o.v}`)}
            className={cn("inline-flex size-7 items-center justify-center rounded-full", theme === o.v ? "bg-hover text-ink" : "hover:text-ink")}
          >
            {o.icon}
          </button>
        ))}
      </div>
      <div className="flex rounded-full border border-line p-0.5" role="group" aria-label={t("settings.language")}>
        {(["en", "tr"] as const).map((l) => (
          <button
            key={l}
            type="button"
            onClick={() => applyLocale(l)}
            aria-pressed={i18n.language === l}
            className={cn("h-7 rounded-full px-2.5 font-medium uppercase", i18n.language === l ? "bg-hover text-ink" : "hover:text-ink")}
          >
            {l}
          </button>
        ))}
      </div>
    </div>
  );
}

/** Centered single-column layout for sign-in, invitations and setup. */
export function AuthLayout({ children, wide }: { children: ReactNode; wide?: boolean }) {
  return (
    <div className="flex min-h-full flex-col bg-shelf">
      <header className="flex h-16 items-center justify-between px-5 md:px-8">
        <Wordmark />
        <Preferences />
      </header>
      <main className="flex flex-1 items-start justify-center px-4 pt-[6vh] pb-16">
        <div className={cn("w-full", wide ? "max-w-xl" : "max-w-[400px]")}>{children}</div>
      </main>
    </div>
  );
}

export function AuthCard({ title, lead, children }: { title: ReactNode; lead?: ReactNode; children: ReactNode }) {
  return (
    <div className="rounded-2xl border border-line bg-raised px-6 pt-7 pb-6 shadow-[0_1px_2px_rgb(0_0_0/0.04)] md:px-8">
      <h1 className="text-xl font-semibold tracking-[-0.01em]">{title}</h1>
      {lead && <p className="mt-1.5 text-sm text-ink-2">{lead}</p>}
      <div className="mt-6">{children}</div>
    </div>
  );
}
