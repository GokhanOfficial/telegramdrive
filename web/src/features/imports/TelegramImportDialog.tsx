import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { imports } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { Id } from "@/api/types";
import { Button, Notice, Spinner } from "@/components/ui/controls";
import { Dialog, Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/overlays";
import { AccountTab } from "./AccountTab";
import { BotTab } from "./BotTab";
import { QueueTab } from "./QueueTab";
import { POLL_MS } from "./hooks";
import { EncryptToggle, FolderPicker, TargetFolder } from "./shared";

export type ImportTab = "bot" | "account" | "queue";

/**
 * Import files from Telegram into the drive: forward them to a bot within a
 * 5-minute window, or pick them from a chat of a connected user account.
 */
export function TelegramImportDialog({
  open,
  onOpenChange,
  folder,
  initialTab = "bot",
  pollMs = POLL_MS,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Folder the files land in until the user picks another. */
  folder: Id;
  initialTab?: ImportTab;
  /** Refresh rate of live import state. */
  pollMs?: number;
}) {
  const { t } = useTranslation();
  const [tab, setTab] = useState<ImportTab>(initialTab);
  const [target, setTarget] = useState<Id>(folder);
  const [picking, setPicking] = useState(false);
  const [encryptChoice, setEncryptChoice] = useState<boolean | null>(null);
  const [botSession, setBotSession] = useState<Id | null>(null);
  const [focusSession, setFocusSession] = useState<Id | null>(null);

  const sources = useQuery({ queryKey: ["imports", "sources"], queryFn: ({ signal }) => imports.sources(signal), enabled: open });
  const src = sources.data;
  const close = () => onOpenChange(false);

  let body;
  if (sources.isPending) {
    body = (
      <div className="flex justify-center py-12">
        <Spinner />
      </div>
    );
  } else if (!src) {
    body = (
      <Notice tone="danger" action={<Button size="sm" onClick={() => void sources.refetch()}>{t("common.retry")}</Button>}>
        {errorMessage(sources.error, t)}
      </Notice>
    );
  } else if (picking) {
    body = (
      <FolderPicker
        start={target}
        onBack={() => setPicking(false)}
        onPick={(id) => {
          setTarget(id);
          setPicking(false);
        }}
      />
    );
  } else {
    // Encryption needs a drive that has it and an unlocked key.
    const available = src.encryption_enabled;
    const encrypt = available && !src.vault_locked && (encryptChoice ?? src.encryption_enabled);
    const options = { target, encrypt };
    // A running bot window keeps the settings it was started with.
    const locked = tab === "bot" && botSession !== null;
    body = (
      <Tabs value={tab} onValueChange={(v) => setTab(v as ImportTab)}>
        <TabsList className="gap-4 overflow-x-auto">
          <TabsTrigger value="bot">{t("imports.tabBot")}</TabsTrigger>
          <TabsTrigger value="account">{t("imports.tabAccount")}</TabsTrigger>
          <TabsTrigger value="queue">{t("imports.tabQueue")}</TabsTrigger>
        </TabsList>
        {tab !== "queue" && (
          <div className="mt-4 space-y-2">
            <TargetFolder target={target} onChange={() => setPicking(true)} disabled={locked} />
            <EncryptToggle
              encrypt={encrypt}
              onChange={setEncryptChoice}
              available={available}
              vaultLocked={src.vault_locked}
              disabled={locked}
            />
          </div>
        )}
        <TabsContent value="bot" className="mt-4 focus-visible:outline-none">
          <BotTab sources={src} options={options} sessionId={botSession} onSession={setBotSession} onClose={close} onNavigate={close} pollMs={pollMs} />
        </TabsContent>
        <TabsContent value="account" className="mt-4 focus-visible:outline-none">
          <AccountTab
            sources={src}
            options={options}
            onNavigate={close}
            onStarted={(id) => {
              setFocusSession(id);
              setTab("queue");
            }}
          />
        </TabsContent>
        <TabsContent value="queue" className="mt-4 focus-visible:outline-none">
          <QueueTab focusId={focusSession} pollMs={pollMs} />
        </TabsContent>
      </Tabs>
    );
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange} width="lg" title={t("imports.title")} description={t("imports.description")}>
      {body}
    </Dialog>
  );
}
