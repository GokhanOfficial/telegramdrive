import { useQuery } from "@tanstack/react-query";
import { Bot, CheckCircle2, Plus, RefreshCw, Waypoints } from "lucide-react";
import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { meAccounts, meChannels } from "@/api/endpoints";
import type { AdminAccount, Channel } from "@/api/types";
import { useMe, useUser } from "@/app/session";
import { Button, Notice } from "@/components/ui/controls";
import { QueryState, Rows } from "@/features/admin/common";
import { AccountCard } from "@/features/telegram/AccountCard";
import { AddAccountDialog, EditAccountDialog, RemoveAccountDialog } from "@/features/telegram/AccountDialogs";
import { ChannelRow, RemoveChannelDialog } from "@/features/telegram/ChannelRow";
import { ConnectChannelDialog } from "@/features/telegram/ConnectChannelDialog";
import { myAccountsKey, myChannelsKey } from "@/features/telegram/invalidate";
import { StorageChecklist } from "@/features/telegram/StorageSetup";
import { checkKey, useAccessCheck } from "@/features/telegram/useAccessCheck";
import { useNow } from "@/features/transfers/parts";
import { Section } from "./Section";

function Empty({ icon, children, action }: { icon: ReactNode; children: ReactNode; action: ReactNode }) {
  return (
    <div className="flex flex-col items-center gap-3 rounded-xl border border-dashed border-line-strong px-4 py-8 text-center">
      <span className="text-ink-3">{icon}</span>
      <p className="max-w-[46ch] text-sm text-ink-2">{children}</p>
      {action}
    </div>
  );
}

function StorageStatus() {
  const { t } = useTranslation();
  const me = useMe().data;
  if (me?.storage_ready === undefined) return null;
  return (
    <div role="status" className="pt-5">
      {me.storage_ready ? (
        <Notice icon={<CheckCircle2 className="size-4 text-ok" />}>
          <span className="font-medium text-ink">{t("storage.readyTitle")}</span> {t("storage.readyBody")}
        </Notice>
      ) : (
        <div className="rounded-xl border border-accent-line bg-accent-soft p-4">
          <p className="mb-3 text-sm font-semibold">{t("storage.bannerTitle")}</p>
          <StorageChecklist me={me} />
        </div>
      )}
    </div>
  );
}

/** The signed-in user's own Telegram accounts and storage channels. */
export function TelegramTab() {
  const { t } = useTranslation();
  const user = useUser();
  const accountsQuery = useQuery({ queryKey: myAccountsKey(user.id), queryFn: meAccounts.list, refetchInterval: 10_000 });
  const channelsQuery = useQuery({ queryKey: myChannelsKey(user.id), queryFn: meChannels.list });
  const accounts = accountsQuery.data?.accounts ?? [];
  const channels = channelsQuery.data?.channels ?? [];
  const serverApiConfigured = accountsQuery.data?.server_api_configured;
  const now = useNow(accounts.some((a) => a.paused_until));
  const access = useAccessCheck(meChannels.check);

  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState<AdminAccount | null>(null);
  const [deleting, setDeleting] = useState<AdminAccount | null>(null);
  const [connecting, setConnecting] = useState(false);
  const [removing, setRemoving] = useState<Channel | null>(null);

  const addAccountButton = (
    <Button size="sm" variant="primary" icon={<Plus className="size-4" />} onClick={() => setAdding(true)}>
      {t("accounts.add")}
    </Button>
  );
  const addChannelButton = (
    <Button size="sm" variant={accounts.length > 0 ? "primary" : "secondary"} icon={<Plus className="size-4" />} onClick={() => setConnecting(true)}>
      {t("channels.add")}
    </Button>
  );

  return (
    <>
      <StorageStatus />
      <Section title={t("myTelegram.accountsTitle")} lead={t("myTelegram.accountsLead")} action={accounts.length > 0 && addAccountButton}>
        <QueryState q={accountsQuery}>
          {accounts.length === 0 ? (
            <Empty icon={<Bot className="size-7" strokeWidth={1.5} />} action={addAccountButton}>
              {t("myTelegram.noAccounts")}
            </Empty>
          ) : (
            <ul className="grid gap-3">
              {accounts.map((a) => (
                <AccountCard
                  key={a.id}
                  api={meAccounts}
                  a={a}
                  now={now}
                  onEdit={() => setEditing(a)}
                  onDelete={() => setDeleting(a)}
                  checking={access.checking === checkKey({ account_id: a.id })}
                  onCheck={() => void access.run({ account_id: a.id })}
                />
              ))}
            </ul>
          )}
        </QueryState>
      </Section>
      <Section
        title={t("myTelegram.channelsTitle")}
        lead={t("myTelegram.channelsLead")}
        action={
          channels.length > 0 && (
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant="ghost" icon={<RefreshCw className="size-4" />} loading={access.checking === "all"} onClick={() => void access.run()}>
                {t("channels.checkAccess")}
              </Button>
              {addChannelButton}
            </div>
          )
        }
      >
        <QueryState q={channelsQuery}>
          {channels.length === 0 ? (
            <Empty icon={<Waypoints className="size-7" strokeWidth={1.5} />} action={addChannelButton}>
              {t("myTelegram.noChannels")}
            </Empty>
          ) : (
            <Rows>
              {channels.map((c) => (
                <ChannelRow
                  key={c.id}
                  c={c}
                  update={meChannels.update}
                  onRemove={() => setRemoving(c)}
                  checking={access.checking === checkKey({ channel_id: c.id })}
                  onCheck={() => void access.run({ channel_id: c.id })}
                />
              ))}
            </Rows>
          )}
        </QueryState>
      </Section>
      <AddAccountDialog api={meAccounts} serverApiConfigured={serverApiConfigured} open={adding} onOpenChange={setAdding} />
      {editing && <EditAccountDialog api={meAccounts} account={editing} serverApiConfigured={serverApiConfigured} onClose={() => setEditing(null)} />}
      <RemoveAccountDialog api={meAccounts} account={deleting} onClose={() => setDeleting(null)} />
      {connecting && <ConnectChannelDialog accounts={accounts} onClose={() => setConnecting(false)} />}
      <RemoveChannelDialog channel={removing} remove={meChannels.remove} onClose={() => setRemoving(null)} />
    </>
  );
}
