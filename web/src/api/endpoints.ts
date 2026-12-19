import { del, get, patch, post, put, putText, withQuery } from "./client";
import type {
  AccountPatch,
  AccountStatus,
  AccountsResponse,
  AddAccountRequest,
  AdminAccount,
  ApiCredentials,
  AdminUser,
  ArchiveInspection,
  ArchiveJob,
  ArchiveListing,
  AuthProviders,
  Channel,
  TelegramProxyConfig,
  TelegramProxyUpdate,
  ChannelCheckSummary,
  ConflictMatch,
  ConflictPolicy,
  CreateUploadRequest,
  MoveCopyResult,
  CreateUploadResponse,
  DriveCredential,
  DriveNode,
  Id,
  ImportChatFile,
  ImportDialog,
  ImportItem,
  ImportSession,
  ImportSources,
  Invite,
  Job,
  JobState,
  Locale,
  LocatedNode,
  LoginRequest,
  MeResponse,
  NodeFlagsPatch,
  NodeKind,
  NodeWithPath,
  OIDCPendingSetup,
  Page,
  PhoneStep,
  QRView,
  Role,
  SearchParams,
  SetupStatus,
  Setting,
  StartAccountImportRequest,
  StartBotImportRequest,
  SettingValue,
  SortKey,
  SortOrder,
  StorageBandwidth,
  StorageCategoryKind,
  StorageSummary,
  TelegramInfo,
  TrashedNode,
  UploadStatus,
} from "./types";

export const auth = {
  providers: () => get<AuthProviders>("/auth/providers"),
  me: (signal?: AbortSignal) => get<MeResponse>("/auth/me", undefined, signal),
  login: (body: LoginRequest) => post<MeResponse>("/auth/login", body),
  logout: () => post<void>("/auth/logout"),
  updateMe: (body: { locale: Locale }) => patch<MeResponse>("/auth/me", body),
  /** Enrol (secret + code), replace (also current_code) or remove (secret:null + current_code). */
  totp: (body: { password: string; secret: string | null; code?: string; current_code?: string }) =>
    post<void>("/auth/totp", body),
  /** Keeps this session; revokes other sessions, app passwords and S3 keys. */
  changePassword: (body: { current_password: string; new_password: string; totp_code?: string }) =>
    post<void>("/auth/password", body),
};

export type CredentialKind = "app-passwords" | "s3-credentials";

export const credentials = {
  list: (kind: CredentialKind) => get<{ items: DriveCredential[] }>(`/auth/${kind}`),
  create: (kind: CredentialKind, body: { label: string; password: string; totp_code?: string }) =>
    post<DriveCredential & { password?: string; secret_access_key?: string }>(`/auth/${kind}`, body),
  revoke: (kind: CredentialKind, id: Id) => del(`/auth/${kind}/${encodeURIComponent(id)}`),
};

export const setup = {
  status: () => get<SetupStatus>("/setup"),
  admin: (body: { username: string; password: string }) => post<MeResponse>("/setup/admin", body),
  oidcPending: () => get<OIDCPendingSetup>("/setup/oidc-pending"),
  oidcAdmin: (body: { setup_token: string; username: string }) => post<MeResponse>("/setup/oidc-admin", body),
  encryption: (body: { passphrase: string | null }) => post<SetupStatus>("/setup/encryption", body),
};

export const invites = {
  get: (token: string) => get<{ role: Role; expires_at: string }>(`/invites/${encodeURIComponent(token)}`),
  accept: (token: string, body: { username: string; password: string }) =>
    post<MeResponse>(`/invites/${encodeURIComponent(token)}/accept`, body),
};

export interface ChildrenQuery {
  sort: SortKey;
  order: SortOrder;
  kind?: NodeKind;
  cursor?: string | null;
  limit?: number;
}

export const nodes = {
  get: (id: Id, signal?: AbortSignal) => get<NodeWithPath>(`/nodes/${id}`, undefined, signal),
  children: (id: Id, q: ChildrenQuery, signal?: AbortSignal) =>
    get<Page<DriveNode>>(`/nodes/${id}/children`, { ...q }, signal),
  mkdir: (body: { parent_id: Id; name: string; exist_ok?: boolean }) => post<DriveNode>("/nodes", body),
  rename: (id: Id, name: string) => patch<DriveNode>(`/nodes/${id}`, { name }),
  move: (ids: Id[], target_id: Id, conflict?: ConflictPolicy) =>
    post<MoveCopyResult>("/nodes/move", { ids, target_id, ...(conflict ? { conflict } : {}) }),
  copy: (ids: Id[], target_id: Id, conflict?: ConflictPolicy) =>
    post<MoveCopyResult>("/nodes/copy", { ids, target_id, ...(conflict ? { conflict } : {}) }),
  checkConflicts: (parent_id: Id, names: string[]) =>
    post<{ conflicts: ConflictMatch[] }>("/nodes/check-conflicts", { parent_id, names }),
  trash: (ids: Id[]) => post<void>("/nodes/trash", { ids }),
  setFlags: (ids: Id[], flags: NodeFlagsPatch) => post<{ nodes: DriveNode[] }>("/nodes/flags", { ids, ...flags }),
  /**
   * Overwrites a text file (up to 2 MiB). `expectedModified` makes the server
   * refuse with `edit_conflict` when the file changed since it was read.
   */
  saveContent: (id: Id, text: string, opts: { expectedModified?: string; mime?: string } = {}) =>
    putText<DriveNode>(`/nodes/${id}/content`, text, {
      "Content-Type": `${opts.mime ?? "text/plain"}; charset=utf-8`,
      ...(opts.expectedModified ? { "X-TGD-Expected-Modified": opts.expectedModified } : {}),
    }),
  /** Central directory of a ZIP file, read with Range requests (no full download). */
  archive: (id: Id, signal?: AbortSignal) => get<ArchiveListing>(`/nodes/${id}/archive`, undefined, signal),
  telegram: (id: Id, signal?: AbortSignal) => get<TelegramInfo>(`/nodes/${id}/telegram`, undefined, signal),
  search: (params: SearchParams, cursor?: string | null, signal?: AbortSignal) =>
    get<Page<LocatedNode>>("/search", { ...params, cursor, limit: 200 }, signal),
  recent: (cursor?: string | null, signal?: AbortSignal) =>
    get<Page<LocatedNode>>("/recent", { cursor, limit: 100 }, signal),
  starred: (cursor?: string | null, signal?: AbortSignal) =>
    get<Page<LocatedNode>>("/starred", { cursor, limit: 100 }, signal),
  archived: (cursor?: string | null, signal?: AbortSignal) =>
    get<Page<LocatedNode>>("/archived", { cursor, limit: 100 }, signal),
  hidden: (cursor?: string | null, signal?: AbortSignal) =>
    get<Page<LocatedNode>>("/hidden", { cursor, limit: 100 }, signal),
};

export const storage = {
  summary: (signal?: AbortSignal) => get<StorageSummary>("/me/storage", undefined, signal),
  bandwidth: (days?: number, signal?: AbortSignal) =>
    get<StorageBandwidth>("/me/storage/bandwidth", { days }, signal),
  /** Live files, largest first. Omit `category` for every kind. */
  files: (q: { category?: StorageCategoryKind; cursor?: string | null; limit?: number }, signal?: AbortSignal) =>
    get<Page<LocatedNode>>("/me/storage/files", { ...q }, signal),
};

export const downloads = {
  fileUrl: (id: Id) => `/api/nodes/${id}/content`,
  /** One archive member; `inline` is the safe, size-capped variant for in-page previews. */
  archiveEntryUrl: (id: Id, index: number, inline = false) =>
    withQuery(`/api/nodes/${id}/archive/entry`, { index, inline: inline ? 1 : undefined }),
  zipUrl: (ids: Id[]) => withQuery("/api/zip", { ids: ids.join(",") }),
};

export const trash = {
  list: (cursor?: string | null, signal?: AbortSignal) =>
    get<Page<TrashedNode>>("/trash", { cursor, limit: 500 }, signal),
  restore: (ids: Id[]) => post<{ nodes: DriveNode[] }>("/trash/restore", { ids }),
  deleteForever: (ids: Id[]) => post<void>("/trash/delete", { ids }),
  empty: () => post<void>("/trash/empty"),
};

export const uploads = {
  create: (body: CreateUploadRequest) => post<CreateUploadResponse>("/uploads", body),
  status: (id: Id) => get<UploadStatus>(`/uploads/${id}`),
  cancel: (id: Id) => del(`/uploads/${id}`),
};

/** Importing files into the drive from Telegram (bot forward window or a chat of a user account). */
/** Server-side archive extraction and ZIP creation jobs. */
export const archiveJobs = {
  inspect: (nodeId: Id, password?: string) =>
    post<ArchiveInspection>("/archive/inspect", { node_id: nodeId, ...(password ? { password } : {}) }),
  extract: (nodeId: Id, password?: string) =>
    post<{ job: ArchiveJob }>("/archive/extract", { node_id: nodeId, ...(password ? { password } : {}) }),
  compress: (ids: Id[], parentId: Id, name: string) =>
    post<{ job: ArchiveJob }>("/archive/compress", { ids, parent_id: parentId, name }),
  list: (signal?: AbortSignal) => get<{ jobs: ArchiveJob[] }>("/archive/jobs", undefined, signal),
  cancel: (id: Id) => post<{ job: ArchiveJob }>(`/archive/jobs/${encodeURIComponent(id)}/cancel`),
  remove: (id: Id) => del<void>(`/archive/jobs/${encodeURIComponent(id)}`),
};

export const imports = {
  sources: (signal?: AbortSignal) => get<ImportSources>("/imports/sources", undefined, signal),
  dialogs: (accountId: Id, limit = 50, signal?: AbortSignal) =>
    get<{ dialogs: ImportDialog[] }>(`/imports/accounts/${encodeURIComponent(accountId)}/dialogs`, { limit }, signal),
  chatFiles: (
    accountId: Id,
    chatId: string,
    q: { access_hash: string; offset_id?: string | number; limit?: number },
    signal?: AbortSignal,
  ) =>
    get<{ files: ImportChatFile[] }>(
      `/imports/accounts/${encodeURIComponent(accountId)}/chats/${encodeURIComponent(chatId)}/files`,
      { access_hash: q.access_hash, offset_id: q.offset_id ?? 0, limit: q.limit ?? 50 },
      signal,
    ),
  startBot: (body: StartBotImportRequest) => post<ImportSession>("/imports/bot", body),
  startAccount: (body: StartAccountImportRequest) => post<ImportSession>("/imports/account", body),
  list: (signal?: AbortSignal) => get<{ sessions: ImportSession[] }>("/imports", undefined, signal),
  get: (id: Id, signal?: AbortSignal) =>
    get<{ session: ImportSession; items: ImportItem[] }>(`/imports/${encodeURIComponent(id)}`, undefined, signal),
  cancel: (id: Id) => post<ImportSession>(`/imports/${encodeURIComponent(id)}/cancel`),
};

export const accounts = {
  status: (signal?: AbortSignal) => get<{ accounts: AccountStatus[] }>("/accounts", undefined, signal),
};

/**
 * Telegram account management. The same shape serves every user's own accounts
 * (`/me/accounts`) and the administrator's view (`/admin/accounts`).
 */
function accountsApi(base: "/me/accounts" | "/admin/accounts") {
  const at = (kind: "" | "/phone" | "/qr", id: Id) => `${base}${kind}/${encodeURIComponent(id)}`;
  return {
    list: () => get<AccountsResponse>(base),
    add: (body: AddAccountRequest) => post<AdminAccount>(base, body),
    update: (id: Id, body: AccountPatch) => patch<AdminAccount>(at("", id), body),
    remove: (id: Id) => del(at("", id)),
    phoneStart: (body: ApiCredentials & { phone: string; label?: string }) => post<PhoneStep>(`${base}/phone`, body),
    /** Returns the next step (202) or the registered account (201). */
    phoneContinue: (id: Id, body: { code?: string; password?: string }) =>
      post<PhoneStep | AdminAccount>(at("/phone", id), body),
    qrStart: (body: ApiCredentials & { label?: string }) => post<QRView>(`${base}/qr`, body),
    qrStatus: (id: Id, signal?: AbortSignal) => get<QRView>(at("/qr", id), undefined, signal),
    /** `{password}` during step "password"; `{}` during step "ready" registers the account. */
    qrSubmit: (id: Id, body: { password?: string }) => post<QRView | AdminAccount>(at("/qr", id), body),
    qrCancel: (id: Id) => del(at("/qr", id)),
  };
}
export type AccountsApi = ReturnType<typeof accountsApi>;

export const meAccounts = accountsApi("/me/accounts");
export const adminAccounts = accountsApi("/admin/accounts");

/** The signed-in user's own storage channels. */
export const meChannels = {
  list: () => get<{ channels: Channel[] }>("/me/channels"),
  /** Omit `telegram_id` to have the user's Premium account create the channel. */
  add: (body: { telegram_id?: number }) => post<Channel>("/me/channels", body),
  check: (body?: { account_id?: Id; channel_id?: Id }) => post<ChannelCheckSummary>("/me/channels/check", body ?? {}),
  update: (id: Id, body: { active: boolean }) => patch<Channel>(`/me/channels/${encodeURIComponent(id)}`, body),
  /** Detaches an empty channel from TelegramDrive; the Telegram channel is untouched. */
  remove: (id: Id) => del(`/me/channels/${encodeURIComponent(id)}`),
};

export const admin = {
  users: () => get<{ users: AdminUser[] }>("/admin/users"),
  createUser: (body: { username: string; password: string; role: Role; quota_bytes: number | null }) =>
    post<AdminUser>("/admin/users", body),
  updateUser: (
    id: Id,
    body: Partial<{ role: Role; quota_bytes: number | null; disabled: boolean; password: string }>,
  ) => patch<AdminUser>(`/admin/users/${id}`, body),
  deleteUser: (id: Id) => del(`/admin/users/${id}`),
  invites: () => get<{ invites: Invite[] }>("/admin/invites"),
  createInvite: (body: { role: Role; expires_in_hours: number }) => post<Invite>("/admin/invites", body),
  deleteInvite: (id: Id) => del(`/admin/invites/${id}`),
  channels: () => get<{ channels: Channel[] }>("/admin/channels"),
  addChannel: (body: { owner_user_id: Id; telegram_id?: number }) => post<Channel>("/admin/channels", body),
  checkChannelAccess: (body?: { account_id?: Id; channel_id?: Id }) =>
    post<ChannelCheckSummary>("/admin/channels/check", body ?? {}),
  updateChannel: (id: Id, body: { active: boolean }) => patch<Channel>(`/admin/channels/${id}`, body),
  /** Detaches the channel from TelegramDrive; the Telegram channel is untouched. */
  deleteChannel: (id: Id) => del(`/admin/channels/${id}`),
  settings: () => get<{ settings: Setting[] }>("/admin/settings"),
  updateSettings: (values: Record<string, SettingValue>) =>
    patch<{ settings: Setting[] }>("/admin/settings", { values }),
  telegramProxy: (signal?: AbortSignal) => get<TelegramProxyConfig>("/admin/telegram/proxy", undefined, signal),
  updateTelegramProxy: (body: TelegramProxyUpdate) => put<TelegramProxyConfig>("/admin/telegram/proxy", body),
  jobs: (state?: JobState, cursor?: string | null) => get<Page<Job>>("/admin/jobs", { state, cursor, limit: 100 }),
  unlock: (passphrase: string) => post<void>("/admin/unlock", { passphrase }),
  rewrapVault: (body: { current_passphrase: string; new_passphrase: string }) => patch<void>("/admin/vault", body),
};
