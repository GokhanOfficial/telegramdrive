import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowDown, ArrowUp, Ban, KeyRound, Link2, MoreHorizontal, Pencil, Plus, ShieldCheck, Trash2, UserPlus, UserRound } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { admin } from "@/api/endpoints";
import { errorMessage } from "@/api/errors";
import type { AdminUser, Invite, Role } from "@/api/types";
import { useUser } from "@/app/session";
import { Badge, Button, Field, IconButton, Input, Notice, ProgressBar, Select, Switch } from "@/components/ui/controls";
import { ConfirmDialog, Dialog, DropdownMenu } from "@/components/ui/overlays";
import { toast } from "@/components/ui/toast";
import { NewPasswordFields, passwordOk } from "@/features/auth/passwords";
import { CopyField } from "@/components/ui/CopyField";
import { formatBytes, formatDate, formatRelative } from "@/lib/format";
import { BytesInput, QueryState, Rows, SectionHeader } from "./common";

const GiB = 1024 ** 3;

function QuotaField({ quota, onChange }: { quota: number | null; onChange: (q: number | null) => void }) {
  const { t } = useTranslation();
  return (
    <Field label={t("users.quota")}>
      {(id) => (
        <div className="flex flex-col gap-2">
          <Switch checked={quota === null} onCheckedChange={(v) => onChange(v ? null : 100 * GiB)} label={t("users.unlimited")} />
          {quota !== null && <BytesInput id={id} value={quota} onChange={onChange} label={t("users.quota")} />}
        </div>
      )}
    </Field>
  );
}

function RoleField({ role, onChange }: { role: Role; onChange: (r: Role) => void }) {
  const { t } = useTranslation();
  return (
    <Field label={t("users.role")}>
      {(id) => (
        <Select<Role>
          id={id}
          label={t("users.role")}
          value={role}
          onValueChange={onChange}
          options={[
            { value: "user", label: t("roles.user") },
            { value: "admin", label: t("roles.admin") },
          ]}
        />
      )}
    </Field>
  );
}

function NewUserDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (o: boolean) => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [role, setRole] = useState<Role>("user");
  const [quota, setQuota] = useState<number | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    if (!open) {
      setUsername("");
      setPassword("");
      setConfirm("");
      setRole("user");
      setQuota(null);
      setError(null);
    }
  }, [open]);
  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title={t("users.newTitle")}
      onSubmit={async () => {
        setBusy(true);
        setError(null);
        try {
          await admin.createUser({ username: username.trim(), password, role, quota_bytes: quota });
          toast.success(t("users.created", { name: username.trim() }));
          void qc.invalidateQueries({ queryKey: ["admin", "users"] });
          onOpenChange(false);
        } catch (e) {
          setError(errorMessage(e, t));
        } finally {
          setBusy(false);
        }
      }}
      footer={
        <>
          <Button variant="ghost" onClick={() => onOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={!username.trim() || !passwordOk(password, confirm)}>
            {t("users.create")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <Field label={t("auth.username")} hint={t("auth.usernameHint")}>
          {(id, d) => <Input id={id} aria-describedby={d} autoFocus autoCapitalize="none" spellCheck={false} autoComplete="off" value={username} onChange={(e) => setUsername(e.target.value)} required />}
        </Field>
        <NewPasswordFields password={password} confirm={confirm} onPassword={setPassword} onConfirm={setConfirm} />
        <RoleField role={role} onChange={setRole} />
        <QuotaField quota={quota} onChange={setQuota} />
        <p className="text-xs text-ink-2">{t("users.channelNote")}</p>
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

function EditUserDialog({ user, onClose }: { user: AdminUser; onClose: () => void }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [role, setRole] = useState<Role>(user.role);
  const [quota, setQuota] = useState<number | null>(user.quota_bytes);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={t("users.editTitle", { name: user.username })}
      onSubmit={async () => {
        setBusy(true);
        setError(null);
        try {
          await admin.updateUser(user.id, { role, quota_bytes: quota });
          toast.success(t("common.saved"));
          void qc.invalidateQueries({ queryKey: ["admin", "users"] });
          void qc.invalidateQueries({ queryKey: ["me"] });
          onClose();
        } catch (e) {
          setError(errorMessage(e, t));
        } finally {
          setBusy(false);
        }
      }}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy}>
            {t("common.save")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <RoleField role={role} onChange={setRole} />
        <QuotaField quota={quota} onChange={setQuota} />
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

function ResetPasswordDialog({ user, onClose }: { user: AdminUser; onClose: () => void }) {
  const { t } = useTranslation();
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const self = useUser();
  return (
    <Dialog
      open
      onOpenChange={(o) => !o && onClose()}
      title={t("users.resetTitle", { name: user.username })}
      description={self.id === user.id ? t("users.resetSelf") : t("users.resetLead")}
      onSubmit={async () => {
        setBusy(true);
        setError(null);
        try {
          await admin.updateUser(user.id, { password });
          toast.success(t("users.passwordReset"));
          onClose();
        } catch (e) {
          setError(errorMessage(e, t));
        } finally {
          setBusy(false);
        }
      }}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>
            {t("common.cancel")}
          </Button>
          <Button type="submit" variant="primary" loading={busy} disabled={!passwordOk(password, confirm)}>
            {t("users.resetAction")}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-4">
        <NewPasswordFields password={password} confirm={confirm} onPassword={setPassword} onConfirm={setConfirm} label={t("users.newPassword")} />
        {error && <Notice tone="danger">{error}</Notice>}
      </div>
    </Dialog>
  );
}

function UserRow({
  u,
  onEdit,
  onReset,
  onToggle,
  onDelete,
}: {
  u: AdminUser;
  onEdit: () => void;
  onReset: () => void;
  onToggle: () => void;
  onDelete: () => void;
}) {
  const { t, i18n } = useTranslation();
  const lang = i18n.language;
  const self = useUser();
  const uploaded = u.uploaded_bytes ?? 0;
  const downloaded = u.downloaded_bytes ?? 0;
  const bandwidthLabel = `${t("usage.uploaded")}: ${formatBytes(uploaded, lang)} · ${t("usage.downloaded")}: ${formatBytes(downloaded, lang)}`;
  return (
    <li className="grid grid-cols-[32px_minmax(0,1fr)_auto] items-center gap-3 px-4 py-3 md:grid-cols-[32px_minmax(0,1.2fr)_minmax(0,1fr)_120px_auto] lg:grid-cols-[32px_minmax(0,1.1fr)_minmax(0,1fr)_minmax(0,0.9fr)_110px_auto]">
      <span className="inline-flex size-8 items-center justify-center rounded-full bg-hover text-sm font-medium text-ink-2 uppercase">{u.username.slice(0, 1)}</span>
      <div className="min-w-0">
        <div className="flex min-w-0 items-center gap-2">
          <span className={u.disabled ? "truncate text-sm text-ink-3 line-through" : "truncate text-sm font-medium"}>{u.username}</span>
          {u.role === "admin" && <Badge tone="accent">{t("roles.admin")}</Badge>}
          {u.disabled && <Badge tone="danger">{t("users.disabled")}</Badge>}
          {u.totp_enabled && <ShieldCheck className="size-3.5 shrink-0 text-ok" aria-label={t("totp.on")} />}
          {self.id === u.id && <span className="text-2xs text-ink-3">{t("users.you")}</span>}
        </div>
        <div className="truncate text-xs text-ink-2 tabular md:hidden">
          {formatBytes(u.used_bytes, lang)}
          {u.quota_bytes !== null && ` / ${formatBytes(u.quota_bytes, lang)}`}
          {` · ↑ ${formatBytes(uploaded, lang)} · ↓ ${formatBytes(downloaded, lang)}`}
        </div>
      </div>
      <div className="hidden min-w-0 md:block">
        <div className="text-xs text-ink-2 tabular">
          {u.quota_bytes === null
            ? t("quota.usedUnlimited", { used: formatBytes(u.used_bytes, lang) })
            : t("quota.usedOf", { used: formatBytes(u.used_bytes, lang), total: formatBytes(u.quota_bytes, lang) })}
        </div>
        {u.quota_bytes !== null && <ProgressBar className="mt-1 max-w-48" value={u.used_bytes} max={u.quota_bytes} tone={u.used_bytes / u.quota_bytes > 0.9 ? "danger" : "accent"} label={u.username} />}
        <div className="mt-1 flex items-center gap-2.5 text-2xs text-ink-3 tabular lg:hidden" title={bandwidthLabel}>
          <span className="inline-flex items-center gap-0.5">
            <ArrowUp className="size-3" aria-hidden />
            {formatBytes(uploaded, lang)}
          </span>
          <span className="inline-flex items-center gap-0.5">
            <ArrowDown className="size-3" aria-hidden />
            {formatBytes(downloaded, lang)}
          </span>
        </div>
      </div>
      <div className="hidden min-w-0 flex-col gap-0.5 text-xs text-ink-2 tabular lg:flex" title={bandwidthLabel} aria-label={bandwidthLabel}>
        <span className="inline-flex items-center gap-1 truncate">
          <ArrowUp className="size-3 shrink-0 text-accent" aria-hidden />
          <span className="truncate">{formatBytes(uploaded, lang)}</span>
        </span>
        <span className="inline-flex items-center gap-1 truncate">
          <ArrowDown className="size-3 shrink-0 text-ok" aria-hidden />
          <span className="truncate">{formatBytes(downloaded, lang)}</span>
        </span>
      </div>
      <div className="hidden text-xs text-ink-2 tabular md:block" title={u.last_seen_at ?? undefined}>
        {u.last_seen_at ? formatRelative(u.last_seen_at, lang) : t("users.never")}
      </div>
      <DropdownMenu
        align="end"
        trigger={
          <IconButton label={t("browser.moreActions")} size="sm">
            <MoreHorizontal className="size-4" />
          </IconButton>
        }
        entries={[
          { key: "edit", label: t("users.edit"), icon: <Pencil className="size-4" />, onSelect: onEdit },
          { key: "reset", label: t("users.resetPassword"), icon: <KeyRound className="size-4" />, onSelect: onReset },
          "separator",
          {
            key: "toggle",
            label: u.disabled ? t("users.enable") : t("users.disable"),
            icon: u.disabled ? <UserRound className="size-4" /> : <Ban className="size-4" />,
            danger: !u.disabled,
            disabled: self.id === u.id,
            onSelect: onToggle,
          },
          { key: "delete", label: t("users.delete"), icon: <Trash2 className="size-4" />, danger: true, disabled: self.id === u.id, onSelect: onDelete },
        ]}
      />
    </li>
  );
}

export function UsersSection() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["admin", "users"], queryFn: admin.users });
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<AdminUser | null>(null);
  const [resetting, setResetting] = useState<AdminUser | null>(null);
  const [toggling, setToggling] = useState<AdminUser | null>(null);
  const [deleting, setDeleting] = useState<AdminUser | null>(null);
  const users = q.data?.users ?? [];
  return (
    <>
      <SectionHeader
        title={t("admin.users")}
        lead={t("users.lead")}
        action={
          <Button variant="primary" icon={<UserPlus className="size-4" />} onClick={() => setCreating(true)}>
            {t("users.new")}
          </Button>
        }
      />
      <QueryState q={q}>
        <Rows>
          {users.map((u) => (
            <UserRow
              key={u.id}
              u={u}
              onEdit={() => setEditing(u)}
              onReset={() => setResetting(u)}
              onToggle={() => setToggling(u)}
              onDelete={() => setDeleting(u)}
            />
          ))}
        </Rows>
      </QueryState>
      <div className="mt-10">
        <InvitesBlock />
      </div>
      <NewUserDialog open={creating} onOpenChange={setCreating} />
      {editing && <EditUserDialog user={editing} onClose={() => setEditing(null)} />}
      {resetting && <ResetPasswordDialog user={resetting} onClose={() => setResetting(null)} />}
      <ConfirmDialog
        open={!!toggling}
        onOpenChange={(o) => !o && setToggling(null)}
        title={toggling?.disabled ? t("users.enableTitle", { name: toggling?.username ?? "" }) : t("users.disableTitle", { name: toggling?.username ?? "" })}
        body={toggling?.disabled ? t("users.enableBody") : t("users.disableBody")}
        confirmLabel={toggling?.disabled ? t("users.enable") : t("users.disable")}
        danger={!toggling?.disabled}
        onConfirm={async () => {
          if (!toggling) return;
          try {
            await admin.updateUser(toggling.id, { disabled: !toggling.disabled });
          } catch (e) {
            toast.error(errorMessage(e, t));
          } finally {
            void qc.invalidateQueries({ queryKey: ["admin", "users"] });
          }
        }}
      />
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={t("users.deleteTitle", { name: deleting?.username ?? "" })}
        body={t("users.deleteBody")}
        confirmLabel={t("users.delete")}
        danger
        onConfirm={async () => {
          if (!deleting) return;
          try {
            await admin.deleteUser(deleting.id);
            toast.success(t("users.deleted", { name: deleting.username }));
          } finally {
            // Refresh on failure too: "not found" means the list is stale.
            void qc.invalidateQueries({ queryKey: ["admin", "users"] });
            void qc.invalidateQueries({ queryKey: ["admin", "invites"] });
          }
        }}
      />
    </>
  );
}

function InvitesBlock() {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const q = useQuery({ queryKey: ["admin", "invites"], queryFn: admin.invites });
  const [open, setOpen] = useState(false);
  const [role, setRole] = useState<Role>("user");
  const [hours, setHours] = useState("72");
  const [busy, setBusy] = useState(false);
  const [created, setCreated] = useState<Invite | null>(null);
  const [error, setError] = useState<string | null>(null);
  const now = Date.now();
  const invites = q.data?.invites ?? [];
  return (
    <>
      <SectionHeader
        title={t("invites.title")}
        lead={t("invites.lead")}
        action={
          <Button variant="secondary" icon={<Plus className="size-4" />} onClick={() => setOpen(true)}>
            {t("invites.new")}
          </Button>
        }
      />
      <QueryState q={q}>
        {invites.length === 0 ? (
          <p className="rounded-xl border border-dashed border-line px-4 py-5 text-sm text-ink-2">{t("invites.none")}</p>
        ) : (
          <Rows>
            {invites.map((inv) => {
              const expired = new Date(inv.expires_at).getTime() < now;
              return (
                <li key={inv.id} className="flex items-center gap-3 px-4 py-3">
                  <Link2 className="size-4 shrink-0 text-ink-3" />
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-2 text-sm">
                      {t(`roles.${inv.role}`)}
                      {inv.used_by ? <Badge tone="ok">{t("invites.usedBy", { name: inv.used_by })}</Badge> : expired ? <Badge>{t("invites.expired")}</Badge> : <Badge tone="accent">{t("invites.open")}</Badge>}
                    </div>
                    <div className="truncate text-xs text-ink-2">
                      {t("invites.meta", { created: formatDate(inv.created_at, i18n.language), expires: formatRelative(inv.expires_at, i18n.language) })}
                    </div>
                  </div>
                  {!inv.used_by && (
                    <IconButton
                      label={t("invites.revoke")}
                      size="sm"
                      onClick={async () => {
                        try {
                          await admin.deleteInvite(inv.id);
                          toast.success(t("invites.revoked"));
                        } catch (e) {
                          toast.error(errorMessage(e, t));
                        } finally {
                          void qc.invalidateQueries({ queryKey: ["admin", "invites"] });
                        }
                      }}
                    >
                      <Trash2 className="size-4" />
                    </IconButton>
                  )}
                </li>
              );
            })}
          </Rows>
        )}
      </QueryState>
      <Dialog
        open={open}
        onOpenChange={(o) => {
          setOpen(o);
          if (!o) {
            setCreated(null);
            setError(null);
          }
        }}
        title={created ? t("invites.createdTitle") : t("invites.new")}
        description={created ? t("invites.createdLead") : undefined}
        onSubmit={
          created
            ? undefined
            : async () => {
                setBusy(true);
                setError(null);
                try {
                  setCreated(await admin.createInvite({ role, expires_in_hours: Number(hours) }));
                  void qc.invalidateQueries({ queryKey: ["admin", "invites"] });
                } catch (e) {
                  setError(errorMessage(e, t));
                } finally {
                  setBusy(false);
                }
              }
        }
        footer={
          created ? (
            <Button variant="primary" onClick={() => setOpen(false)}>
              {t("creds.done")}
            </Button>
          ) : (
            <>
              <Button variant="ghost" onClick={() => setOpen(false)}>
                {t("common.cancel")}
              </Button>
              <Button type="submit" variant="primary" loading={busy}>
                {t("invites.create")}
              </Button>
            </>
          )
        }
      >
        {created ? (
          <CopyField value={`${location.origin}${created.url ?? ""}`} label={t("invites.link")} />
        ) : (
          <div className="flex flex-col gap-4">
            <RoleField role={role} onChange={setRole} />
            <Field label={t("invites.expiresIn")}>
              {(id) => (
                <Select
                  id={id}
                  label={t("invites.expiresIn")}
                  value={hours}
                  onValueChange={setHours}
                  options={[
                    { value: "24", label: t("invites.hours", { count: 24 }) },
                    { value: "72", label: t("invites.days", { count: 3 }) },
                    { value: "168", label: t("invites.days", { count: 7 }) },
                    { value: "720", label: t("invites.days", { count: 30 }) },
                  ]}
                />
              )}
            </Field>
            {error && <Notice tone="danger">{error}</Notice>}
          </div>
        )}
      </Dialog>
    </>
  );
}
