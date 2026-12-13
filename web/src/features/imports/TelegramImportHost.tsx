import { useEffect, useState } from "react";
import type { Id } from "@/api/types";
import { commands, currentFolder } from "@/app/commands";
import { TelegramImportDialog } from "./TelegramImportDialog";

/** Mounted once in the shell; opens the import dialog on the "telegram-import" command. */
export function TelegramImportHost() {
  // `null` while closed; the folder is the explorer's current one at open time.
  const [folder, setFolder] = useState<Id | null>(null);
  useEffect(
    () =>
      commands.on((c) => {
        if (c === "telegram-import") setFolder(currentFolder.get());
      }),
    [],
  );
  if (folder === null) return null;
  return <TelegramImportDialog open onOpenChange={(o) => !o && setFolder(null)} folder={folder} />;
}
