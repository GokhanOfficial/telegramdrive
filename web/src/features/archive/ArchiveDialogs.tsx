import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { archiveJobs } from "@/api/endpoints";
import { ApiError } from "@/api/client";
import { errorMessage } from "@/api/errors";
import type { ArchiveInspection, DriveNode, Id } from "@/api/types";
import { archiveDockVisible } from "@/app/commands";
import { Button, Field, Notice, PasswordInput, Spinner } from "@/components/ui/controls";
import { Dialog } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { formatBytes, formatNumber } from "@/lib/format";
import { defaultZipName, withZipExtension } from "@/lib/archiveName";
import { NameDialog } from "@/features/explorer/dialogs";
import { ARCHIVE_JOBS_KEY } from "./keys";

function useJobStarted() {
  const qc = useQueryClient();
  return () => {
    archiveDockVisible.set(true);
    void qc.invalidateQueries({ queryKey: ARCHIVE_JOBS_KEY });
  };
}

/**
 * "Extract here": inspects the archive first (format, size, entry count,
 * whether it needs a password), then queues the server-side job. The
 * password is only sent with these two requests and never stored here.
 */
export function ExtractDialog({ node, onOpenChange }: { node: DriveNode | null; onOpenChange: (o: boolean) => void }) {
  const { t, i18n } = useTranslation();
  const started = useJobStarted();
  const [password, setPassword] = useState("");
  const [checked, setChecked] = useState<ArchiveInspection | null>(null);
  const [passwordError, setPasswordError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const open = !!node;

  useEffect(() => {
    setPassword("");
    setChecked(null);
    setPasswordError(null);
    setBusy(false);
  }, [node?.id]);

  const inspection = useQuery({
    queryKey: ["archive-inspect", node?.id],
    queryFn: () => archiveJobs.inspect(node!.id),
    enabled: open,
    retry: false,
    staleTime: 0,
    gcTime: 0,
  });
  const info = checked ?? inspection.data ?? null;
  const needsPassword = !!info?.needs_password;
  const lang = i18n.language;

  const submit = async () => {
    if (!node || !info) return;
    setBusy(true);
    setPasswordError(null);
    try {
      const pw = info.encrypted ? password : undefined;
      if (needsPassword) {
        if (!password) {
          setPasswordError(t("archiveJobs.passwordRequired"));
          return;
        }
        const verified = await archiveJobs.inspect(node.id, password);
        if (verified.needs_password) {
          setPasswordError(t("errors.wrong_password"));
          return;
        }
        setChecked(verified);
      }
      await archiveJobs.extract(node.id, pw);
      toast.success(t("archiveJobs.extractStarted", { name: node.name }));
      started();
      onOpenChange(false);
    } catch (e) {
      if (e instanceof ApiError && (e.code === "wrong_password" || e.code === "password_required")) {
        setPasswordError(errorMessage(e, t));
      } else {
        toast.error(errorMessage(e, t));
      }
    } finally {
      setBusy(false);
    }
  };

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={t("archiveJobs.extractTitle")}
      description={node?.name}
      width="sm"
      onSubmit={info ? () => void submit() : undefined}
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          {info && (
            <Button type="submit" variant="primary" loading={busy}>
              {t("archiveJobs.extract")}
            </Button>
          )}
        </>
      }
    >
      {inspection.isPending && open ? (
        <div className="flex items-center gap-2 py-4 text-sm text-ink-2">
          <Spinner /> {t("archiveJobs.inspecting")}
        </div>
      ) : inspection.isError ? (
        <Notice tone="danger">{errorMessage(inspection.error, t)}</Notice>
      ) : info ? (
        <div className="space-y-4">
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 text-sm">
            <dt className="text-ink-2">{t("archiveJobs.format")}</dt>
            <dd className="font-medium">
              {info.format.toUpperCase()}
              {info.volumes.length > 1 && ` · ${t("archiveJobs.volumes", { count: info.volumes.length })}`}
            </dd>
            {!needsPassword && (
              <>
                <dt className="text-ink-2">{t("archiveJobs.contents")}</dt>
                <dd className="tabular">
                  {t("archiveJobs.files", { count: info.entry_count, n: formatNumber(info.entry_count, lang) })}
                  {info.dir_count > 0 && ` · ${t("archiveJobs.folders", { count: info.dir_count, n: formatNumber(info.dir_count, lang) })}`}
                </dd>
                {info.total_uncompressed !== null && (
                  <>
                    <dt className="text-ink-2">{t("archiveJobs.unpackedSize")}</dt>
                    <dd className="tabular">{formatBytes(info.total_uncompressed, lang)}</dd>
                  </>
                )}
              </>
            )}
          </dl>
          {info.encrypted && (
            <Field label={t("archiveJobs.password")} error={passwordError} hint={needsPassword ? t("archiveJobs.passwordHint") : undefined}>
              {(id, describedBy) => (
                <PasswordInput
                  id={id}
                  aria-describedby={describedBy}
                  value={password}
                  onChange={(e) => {
                    setPassword(e.target.value);
                    setPasswordError(null);
                  }}
                  autoComplete="off"
                  autoFocus
                />
              )}
            </Field>
          )}
          <p className="text-xs text-ink-2">{t("archiveJobs.extractNote")}</p>
        </div>
      ) : null}
    </Dialog>
  );
}

/** "Compress to ZIP": asks for the file name, then queues the job. */
export function CompressDialog({
  items,
  parentId,
  folderName,
  onOpenChange,
}: {
  items: DriveNode[] | null;
  parentId: Id;
  folderName?: string;
  onOpenChange: (o: boolean) => void;
}) {
  const { t } = useTranslation();
  const started = useJobStarted();
  return (
    <NameDialog
      open={!!items}
      onOpenChange={onOpenChange}
      title={t("archiveJobs.compressTitle", { count: items?.length ?? 0 })}
      submitLabel={t("archiveJobs.compress")}
      initial={items ? defaultZipName(items, folderName) : ""}
      selectStem
      allowInitial
      onSubmit={async (name) => {
        if (!items) return false;
        try {
          const zipName = withZipExtension(name);
          await archiveJobs.compress(
            items.map((n) => n.id),
            parentId,
            zipName,
          );
          toast.success(t("archiveJobs.compressStarted", { name: zipName }));
          started();
          return true;
        } catch (e) {
          toast.error(errorMessage(e, t));
          return false;
        }
      }}
    />
  );
}
