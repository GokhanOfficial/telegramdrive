import { AlertTriangle, ArrowRight, Check, HardDriveUpload } from "lucide-react";
import { useId } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router";
import type { MeResponse } from "@/api/types";
import { Button } from "@/components/ui/controls";
import { cn } from "@/lib/cn";
import { storageSteps, type StepState } from "./storageSteps";

function Marker({ state, n }: { state: StepState; n: number }) {
  const { t } = useTranslation();
  return (
    <span
      className={cn(
        "mt-px inline-flex size-5 shrink-0 items-center justify-center rounded-full text-2xs font-semibold tabular",
        state === "done" && "bg-ok text-raised",
        state === "attention" && "bg-warn text-raised",
        state === "todo" && "border border-line-strong bg-raised text-ink-2",
      )}
    >
      {state === "done" ? (
        <Check className="size-3" strokeWidth={3} aria-hidden />
      ) : state === "attention" ? (
        <AlertTriangle className="size-3" strokeWidth={2.5} aria-hidden />
      ) : (
        <span aria-hidden>{n}</span>
      )}
      <span className="sr-only">{t(`storage.state.${state}`)}</span>
    </span>
  );
}

/** The two-step "what's left before you can upload" list. */
export function StorageChecklist({ me, className }: { me: MeResponse; className?: string }) {
  const { t } = useTranslation();
  const steps = storageSteps(me);
  const items = [
    { key: "account", state: steps.account, title: t("storage.accountStep"), hint: t("storage.accountHint") },
    {
      key: "channel",
      state: steps.channel,
      title: t("storage.channelStep"),
      hint: steps.channel === "attention" ? t("storage.accessHint") : t("storage.channelHint"),
    },
  ];
  return (
    <ol className={cn("grid gap-3", className)}>
      {items.map((s, i) => (
        <li key={s.key} data-state={s.state} className="flex min-w-0 items-start gap-2.5">
          <Marker state={s.state} n={i + 1} />
          <div className="min-w-0">
            <p className={cn("text-sm font-medium", s.state === "done" && "text-ink-2")}>{s.title}</p>
            {s.state !== "done" && <p className="mt-0.5 text-xs text-ink-2">{s.hint}</p>}
          </div>
        </li>
      ))}
    </ol>
  );
}

/** Onboarding banner over the drive while the user can't upload yet. */
export function StorageSetupBanner({ me }: { me: MeResponse }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const heading = useId();
  return (
    <section aria-labelledby={heading} className="anim-fade mx-3 mt-3 shrink-0 rounded-xl border border-accent-line bg-accent-soft p-4 md:mx-4">
      <div className="flex flex-wrap items-center gap-x-4 gap-y-3">
        <div className="flex min-w-60 flex-1 items-center gap-3">
          <HardDriveUpload className="size-5 shrink-0 text-accent" aria-hidden />
          <div className="min-w-0">
            <h2 id={heading} className="text-sm font-semibold">
              {t("storage.bannerTitle")}
            </h2>
            <p className="text-xs text-ink-2">{t("storage.bannerBody")}</p>
          </div>
        </div>
        <Button size="sm" variant="primary" onClick={() => navigate("/settings/telegram")}>
          {t("storage.action")}
          <ArrowRight className="size-3.5" aria-hidden />
        </Button>
      </div>
      <StorageChecklist me={me} className="mt-3 sm:grid-cols-2 sm:gap-4" />
    </section>
  );
}
