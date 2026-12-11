import { useQuery } from "@tanstack/react-query";
import { Plus, RefreshCw } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { admin, adminAccounts } from "@/api/endpoints";
import type { AdminAccount } from "@/api/types";
import { useUser } from "@/app/session";
import { Button, Notice } from "@/components/ui/controls";
import { useNow } from "@/features/transfers/parts";
import { AccountCard } from "@/features/telegram/AccountCard";
import { AddAccountDialog, EditAccountDialog, RemoveAccountDialog } from "@/features/telegram/AccountDialogs";
import { useAccessCheck } from "@/features/telegram/useAccessCheck";
import { QueryState, SectionHeader } from "./common";

export function AccountsSection() {
  const { t } = useTranslation();
  const user = useUser();
  const q = useQuery({ queryKey: ["admin", "accounts"], queryFn: adminAccounts.list, refetchInterval: 10_000 });
  // The administrator's own accounts first, then everyone else's by owner.
  const rank = (a: AdminAccount) => (a.owner_user_id === user.id ? "" : (a.owner_username ?? ""));
  const list = [...(q.data?.accounts ?? [])].sort((a, b) => rank(a).localeCompare(rank(b)));
  const serverApiConfigured = q.data?.server_api_configured;
  const now = useNow(list.some((a) => a.paused_until));
  const access = useAccessCheck(admin.checkChannelAccess);
  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState<AdminAccount | null>(null);
  const [deleting, setDeleting] = useState<AdminAccount | null>(null);
  return (
    <>
      <SectionHeader
        title={t("admin.accounts")}
        lead={t("accounts.adminLead")}
        action={
          <div className="flex flex-wrap items-center gap-2">
            {list.length > 0 && (
              <Button variant="ghost" icon={<RefreshCw className="size-4" />} loading={access.checking === "all"} onClick={() => void access.run()}>
                {t("accounts.checkChannels")}
              </Button>
            )}
            <Button variant="primary" icon={<Plus className="size-4" />} onClick={() => setAdding(true)}>
              {t("accounts.add")}
            </Button>
          </div>
        }
      />
      <QueryState q={q}>
        {list.length === 0 ? (
          <Notice tone="warn">{t("accounts.none")}</Notice>
        ) : (
          <ul className="grid gap-3 lg:grid-cols-2">
            {list.map((a) => (
              <AccountCard
                key={a.id}
                api={adminAccounts}
                a={a}
                now={now}
                showOwner
                currentUserId={user.id}
                onEdit={() => setEditing(a)}
                onDelete={() => setDeleting(a)}
              />
            ))}
          </ul>
        )}
      </QueryState>
      <AddAccountDialog api={adminAccounts} serverApiConfigured={serverApiConfigured} open={adding} onOpenChange={setAdding} />
      {editing && <EditAccountDialog api={adminAccounts} account={editing} serverApiConfigured={serverApiConfigured} onClose={() => setEditing(null)} />}
      <RemoveAccountDialog api={adminAccounts} account={deleting} onClose={() => setDeleting(null)} />
    </>
  );
}
