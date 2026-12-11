import type { ReactNode } from "react";

export function Section({ title, lead, children, action }: { title: ReactNode; lead?: ReactNode; children: ReactNode; action?: ReactNode }) {
  return (
    <section className="border-b border-line py-7 first:pt-2 last:border-b-0">
      <div className="mb-4 flex flex-wrap items-start gap-x-4 gap-y-3">
        <div className="min-w-48 flex-1">
          <h2 className="text-md font-semibold">{title}</h2>
          {lead && <p className="mt-1 max-w-[62ch] text-sm text-ink-2">{lead}</p>}
        </div>
        {action}
      </div>
      {children}
    </section>
  );
}
