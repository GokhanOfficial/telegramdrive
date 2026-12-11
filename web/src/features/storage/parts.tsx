import type { ReactNode } from "react";
import { cn } from "@/lib/cn";

export function Card({ title, lead, action, children, className }: { title: ReactNode; lead?: ReactNode; action?: ReactNode; children: ReactNode; className?: string }) {
  return (
    <section className={cn("rounded-2xl border border-line bg-raised p-4 md:p-5", className)}>
      <div className="mb-4 flex flex-wrap items-start gap-x-4 gap-y-2">
        <div className="min-w-40 flex-1">
          <h2 className="text-base font-semibold">{title}</h2>
          {lead && <p className="mt-0.5 text-xs text-ink-2">{lead}</p>}
        </div>
        {action}
      </div>
      {children}
    </section>
  );
}
