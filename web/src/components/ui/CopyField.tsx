import { Check, Copy } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { copyText } from "@/lib/clipboard";
import { cn } from "@/lib/cn";
import { IconButton } from "./controls";
import { toast } from "./toast";

/** A read-only value with a copy button. */
export function CopyField({ value, label, mono = true, secret }: { value: string; label: string; mono?: boolean; secret?: boolean }) {
  const { t } = useTranslation();
  const [done, setDone] = useState(false);
  return (
    <div className="flex min-w-0 items-center gap-1 rounded-lg border border-line bg-shelf pl-3">
      <span className={cn("min-w-0 flex-1 truncate py-2 text-sm select-all", mono && "font-mono text-xs", secret && "text-ink")} aria-label={label}>
        {value}
      </span>
      <IconButton
        label={done ? t("common.copied") : t("common.copy")}
        size="sm"
        onClick={async () => {
          if (await copyText(value)) {
            setDone(true);
            setTimeout(() => setDone(false), 1500);
          } else toast.error(t("common.copyFailed"));
        }}
      >
        {done ? <Check className="size-4 text-ok" /> : <Copy className="size-4" />}
      </IconButton>
    </div>
  );
}
