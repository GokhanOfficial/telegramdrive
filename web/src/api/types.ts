// Wire types for the TelegramDrive HTTP API. The Go handlers in internal/api
// are the source of truth; docs/api/http-api.md describes them.

export type Id = string;
/** RFC 3339 timestamp, e.g. "2026-12-02T09:14:00Z". */
export type Timestamp = string;

export interface ErrorBody {
  error: { code: string; message: string; details?: Record<string, unknown> };
}

export interface Page<T> {
  items: T[];
  next_cursor: string | null;
  total: number;
}

// ---- auth ----------------------------------------------------------------

export type Role = "admin" | "user";
export type Locale = "en" | "tr";

export interface User {
  id: Id;
  username: string;
  role: Role;
  locale: string;
  quota_bytes: number | null;
  used_bytes: number;
  uploaded_bytes?: number;
  downloaded_bytes?: number;
  root_id: Id;
  email?: string;
  name?: string;
}

export interface ClientConfig {
  dedup_min_bytes: number;
  upload_concurrency: number;
  trash_retention_days: number;
  max_path_bytes: number;
}

export interface MeResponse {
  user: User;
  config: ClientConfig;
  encryption_enabled?: boolean;
  /** The drive is encrypted and the server doesn't hold the master key yet. */
  key_locked?: boolean;
  /**
   * The user owns an active channel that one of their enabled bots or Premium
   * accounts administers. Only an explicit `false` means setup is incomplete.
   */
  storage_ready?: boolean;
  own_accounts_count?: number;
  own_channels_count?: number;
}

export interface AuthConfig {
  /** Where the browser reaches Ory Kratos: a path on this origin or a URL. */
  kratos_public_url: string;
  /** Central account portal; empty when account security lives in this app. */
  portal_settings_url: string;
  /** Invitation links can create an account here. */
  invite_signup: boolean;
}

export type SetupStep = "admin" | "encryption" | "accounts" | "channel" | "done";

export interface SetupStatus {
  step: SetupStep;
}

export interface DriveCredential {
  id: Id;
  label: string;
  created_at: Timestamp;
}

// ---- nodes ---------------------------------------------------------------

export type NodeKind = "dir" | "file";
export type NodeStatus = "stored" | "caption_pending";

export interface DriveNode {
  id: Id;
  uid: string;
  /** "0" for items in the virtual root. */
  parent_id: Id | null;
  name: string;
  kind: NodeKind;
  /** Always 0 for folders; see `folder_size`. */
  size: number;
  /**
   * Recursive size of a folder, refreshed by a periodic server job. Null for
   * files and folders not calculated yet; absent on older servers.
   */
  folder_size?: number | null;
  /** When `folder_size` was last confirmed. */
  folder_size_at?: Timestamp | null;
  mime: string;
  encrypted: boolean;
  status: NodeStatus;
  part_count: number;
  created_at: Timestamp;
  modified_at: Timestamp;
  /** Whether at least one non-trashed child directory exists. */
  has_subdirs: boolean;
  content_hash?: string | null;
  /** Organisation flags; absent on older servers (treat as false). */
  is_starred?: boolean;
  is_archived?: boolean;
  is_hidden?: boolean;
}

/** One member of a ZIP archive, as listed by `GET /nodes/{id}/archive`. */
export interface ArchiveEntry {
  index: number;
  /** Normalized forward-slash path, e.g. "docs/readme.md". */
  path: string;
  /** Basename, e.g. "readme.md". */
  name: string;
  dir: boolean;
  /** Uncompressed bytes. */
  size: number;
  compressed_size: number;
  modified_at: Timestamp;
  /** "store", "deflate", ... */
  method: string;
  encrypted: boolean;
}

export interface ArchiveListing {
  format: "zip";
  total_entries: number;
  /** The server stopped listing; `entries` holds only the first part. */
  truncated: boolean;
  total_uncompressed: number;
  total_compressed: number;
  entries: ArchiveEntry[];
}

/** Server-side extract/compress job (`/api/archive/jobs`). */
export type ArchiveJobKind = "extract" | "compress";
export type ArchiveJobState = "queued" | "running" | "succeeded" | "failed" | "canceled";

export interface ArchiveJob {
  id: Id;
  kind: ArchiveJobKind;
  state: ArchiveJobState;
  source_name: string;
  /** The extracted folder or the created ZIP, once it exists. */
  target_id: Id | null;
  target_name: string | null;
  parent_id: Id;
  entries_done: number;
  entries_total: number | null;
  /** Symlinks, hardlinks and devices the extraction left out. */
  entries_skipped: number;
  bytes_done: number;
  bytes_total: number | null;
  error: { code: string; message: string } | null;
  created_at: string;
  updated_at: string;
  finished_at: string | null;
}

export type ArchiveFormat = "zip" | "rar" | "7z";

export interface ArchiveInspection {
  format: ArchiveFormat;
  /** Every volume of a multi-volume set, in order; one entry otherwise. */
  volumes: { id: Id; name: string; size: number }[];
  encrypted: boolean;
  /** No password, or a wrong one, was given for an encrypted archive. */
  needs_password: boolean;
  entry_count: number;
  dir_count: number;
  total_uncompressed: number | null;
  limits: { max_entries: number; max_total_bytes: number; max_disk_bytes: number; max_memory_bytes: number };
}

export interface NodeFlagsPatch {
  is_starred?: boolean;
  is_archived?: boolean;
  is_hidden?: boolean;
}

export interface PathEntry {
  id: Id;
  name: string;
}

export interface NodeWithPath extends DriveNode {
  /** Ancestors from the root ({id:"0",name:""}) down to the parent. Empty for the root. */
  path: PathEntry[];
}

export type SearchKind = "photo" | "video" | "audio" | "document" | "archive";
export type SearchSortKey = "modified_at" | "name" | "size";

/** Query parameters accepted by `GET /api/search`. */
export interface SearchParams {
  q?: string;
  kind?: SearchKind;
  /** Extension without the leading dot. */
  ext?: string;
  min_size?: number;
  max_size?: number;
  /** `YYYY-MM-DD` or RFC 3339. */
  after?: string;
  before?: string;
  sort?: SearchSortKey;
  dir?: SortOrder;
  /** Only starred items. */
  starred?: boolean;
  /** Only archived items. */
  archived?: boolean;
  /** Include hidden items, which search omits by default. */
  include_hidden?: boolean;
}

/** Search and recent results. */
export interface LocatedNode extends DriveNode {
  /** Slash-separated path of the parent folder, "/" for the root. */
  parent_path: string;
}

export interface TrashedNode extends DriveNode {
  trashed_at: Timestamp;
  purge_at: Timestamp;
  original_path: string;
}

// ---- storage analytics -----------------------------------------------------

/**
 * Server-side file classification. Mirrors the web's `fileKind()`:
 * photos=image, videos=video, audio=audio, documents=pdf|doc|sheet|slides|text,
 * code=code, archives=archive, other=disk|file (and anything unrecognised).
 */
export type StorageCategoryKind = "photos" | "videos" | "audio" | "documents" | "archives" | "code" | "other";

export const STORAGE_CATEGORY_KINDS: readonly StorageCategoryKind[] = [
  "photos",
  "videos",
  "audio",
  "documents",
  "archives",
  "code",
  "other",
];

export interface StorageCategory {
  kind: StorageCategoryKind;
  /** Logical (plaintext) bytes of live, non-trashed files of this kind. */
  bytes: number;
  count: number;
}

export interface StorageFolder {
  id: Id;
  name: string;
  /** Slash-separated path, e.g. "/Photos/2026". */
  path: string;
  /** Recursive size of live files inside. */
  bytes: number;
  file_count: number;
}

export interface StorageMonth {
  /** Calendar month in UTC, "YYYY-MM". */
  month: string;
  /** Bytes of live files created that month. */
  bytes: number;
  count: number;
}

/** GET /api/me/storage */
export interface StorageSummary {
  generated_at: Timestamp;
  /** Same figure as `user.used_bytes` (what counts against the quota, trash included). */
  used_bytes: number;
  /** null = unlimited. */
  quota_bytes: number | null;
  /** Live (non-trashed) files and folders. */
  file_count: number;
  folder_count: number;
  /** One row per StorageCategoryKind (zero rows included), any order. Live files only. */
  categories: StorageCategory[];
  /** Items in the trash that still occupy storage until purged. */
  trash: { bytes: number; count: number };
  /** Live files stored with encryption. */
  encrypted: { bytes: number; count: number };
  /** Up to 8 folders directly under the drive root by recursive size, largest first. */
  top_folders: StorageFolder[];
  /** Last 12 calendar months ending with the current one, oldest first, zero-filled. */
  monthly: StorageMonth[];
}

export interface BandwidthTotals {
  uploaded_bytes: number;
  downloaded_bytes: number;
}

export interface BandwidthDay extends BandwidthTotals {
  /** UTC calendar day, "YYYY-MM-DD". */
  date: string;
}

/**
 * GET /api/me/storage/bandwidth?days=30
 * The signed-in user's own traffic (web, WebDAV and S3 combined). Uploads
 * count bytes accepted from the client, downloads bytes served to it.
 */
export interface StorageBandwidth {
  generated_at: Timestamp;
  /** Window length actually used (default 30, min 7, max 90). */
  days: number;
  /** Sum over the window. */
  window: BandwidthTotals & { upload_count: number; download_count: number };
  /** Since 00:00 UTC today. */
  today: BandwidthTotals;
  all_time: BandwidthTotals;
  /** Exactly `days` entries ending today (UTC), oldest first, zero-filled. */
  daily: BandwidthDay[];
}

export type SortKey = "name" | "modified" | "size";
export type SortOrder = "asc" | "desc";

export type AccountKind = "bot" | "user";

export interface AccountRef {
  id: Id;
  label: string;
  kind: AccountKind;
  premium: boolean;
}

export interface TelegramPart {
  no: number;
  total: number;
  file_name: string;
  size: number;
  stored_size: number;
  channel: { id: Id; title: string; telegram_id: number };
  message_id: number;
  account: AccountRef | null;
  caption: string;
  caption_pending: boolean;
  posted_at: Timestamp;
  edited_at: Timestamp | null;
}

export interface TelegramInfo {
  node_id: Id;
  parts: TelegramPart[];
}

// ---- uploads ---------------------------------------------------------------

/** Resolution for a name that already exists in the target folder. */
export type ConflictPolicy = "fail" | "replace" | "keep_both" | "skip";
/** Uploads cannot skip server-side: the client simply omits the file. */
export type UploadConflictPolicy = "fail" | "replace" | "keep_both";

export interface ConflictMatch {
  name: string;
  id: Id;
  kind: NodeKind;
  size: number;
  modified_at: string;
}

export interface MoveCopyResult {
  nodes: DriveNode[];
  skipped?: Id[];
}

export interface CreateUploadRequest {
  parent_id: Id;
  name: string;
  size: number;
  /** Unix seconds. */
  mtime: number;
  /** What to do when `name` already exists in the folder (server default: fail). */
  conflict?: UploadConflictPolicy;
  /** Hex BLAKE3 digests of consecutive 8 MiB segments. */
  segment_hashes?: string[];
}

export interface PlannedPart {
  no: number;
  offset: number;
  size: number;
}

export type CreateUploadResponse =
  | { status: "completed"; node: DriveNode | null; deduplicated: boolean }
  | { status: "copy_pending"; upload_id: Id; expires_at: Timestamp; deduplicated: true }
  | { status: "pending"; upload_id: Id; chunk_size: number; parts: PlannedPart[]; expires_at: Timestamp };

export interface UploadPartStatus extends PlannedPart {
  /** Contiguous bytes of this part the server has confirmed, from the part start. */
  confirmed: number;
  account: AccountRef | null;
  error_code?: string;
}

export interface UploadStatus {
  upload_id: Id;
  state: "uploading" | "completed";
  name: string;
  size: number;
  parent_id: Id;
  chunk_size: number;
  parts: UploadPartStatus[];
  deduplicated?: boolean;
  /** "copy_failed" once a deduplicated copy exhausted its retries. */
  error_code?: string;
  node?: DriveNode;
}

export interface ChunkResponse {
  confirmed: number;
  upload_state: "uploading" | "completed";
  account: AccountRef | null;
  node?: DriveNode;
}

// ---- accounts / transfers ------------------------------------------------------

export interface AccountStatus {
  id: Id;
  kind: AccountKind;
  label: string;
  username: string | null;
  premium: boolean;
  enabled: boolean;
  /** Set while Telegram's FLOOD_WAIT (or a local pause) holds this account. */
  paused_until: Timestamp | null;
  used_today: number;
  daily_quota: number;
  active_parts: number;
  channels_accessible: number;
  channels_total: number;
}

// ---- admin -----------------------------------------------------------------

export interface AdminUser {
  id: Id;
  username: string;
  role: Role;
  quota_bytes: number | null;
  used_bytes: number;
  uploaded_bytes?: number;
  downloaded_bytes?: number;
  disabled: boolean;
  created_at: Timestamp;
  last_seen_at: Timestamp | null;
}

export interface Invite {
  id: Id;
  created_at: Timestamp;
  expires_at: Timestamp;
  used_by: string | null;
  /** Only present in the response that created the invite: "/invite/<token>". */
  url?: string;
}

export interface ChannelRef {
  id: Id;
  telegram_id: number;
  title: string;
}

export interface ChannelAccountRef {
  id: Id;
  label: string;
  username: string | null;
  kind: AccountKind;
}

export interface ChannelCheckSummary {
  checked: number;
  granted: number;
  missing: number;
  errors: number;
}

export interface AdminAccount extends AccountStatus {
  telegram_id: number | null;
  rps: number;
  max_concurrent_parts: number;
  last_error: string | null;
  created_at: Timestamp;
  missing_channels: ChannelRef[];
  owner_user_id?: Id;
  owner_username?: string;
  has_custom_api_credentials?: boolean;
  /** The API hash is write-only and never returned. */
  custom_app_id?: number | null;
}

export interface AccountsResponse {
  accounts: AdminAccount[];
  /** False when the server has no default Telegram API ID and hash. */
  server_api_configured?: boolean;
}

/** A per-account Telegram API ID and hash; send both or neither. */
export interface ApiCredentials {
  app_id?: number;
  app_hash?: string;
}

export type AddAccountRequest = ApiCredentials &
  ({ kind: "bot"; token: string; label?: string } | { kind: "user"; session_string: string; label?: string });

export interface AccountPatch extends ApiCredentials {
  /** Return to the server's default API credentials. */
  clear_api_credentials?: boolean;
  label?: string;
  enabled?: boolean;
  daily_quota?: number;
  rps?: number;
  max_concurrent_parts?: number;
}

export interface PhoneStep {
  id: Id;
  step: "code" | "password";
  expires_at?: Timestamp;
}

export type QRStep = "starting" | "scan" | "password" | "verifying" | "ready" | "failed";

export interface QRView {
  id: Id;
  step: QRStep;
  expires_at: Timestamp;
  url?: string;
  token_expires_at?: Timestamp;
  invalid_password?: boolean;
}

export interface Channel {
  id: Id;
  telegram_id: number;
  title: string;
  owner: { id: Id; username: string };
  message_count: number;
  active: boolean;
  vault_published: boolean;
  admin_accounts: number;
  missing_accounts: ChannelAccountRef[];
}

export type SettingType = "bytes" | "int" | "enum";
export type SettingValue = number | string;

/** GET /admin/vault. */
export interface VaultStatus {
  /** The key stays in memory only; the passphrase is needed after a restart. */
  require_unlock: boolean;
  /** An unencrypted key file is on the disk of the server. */
  key_file_present: boolean;
}

export interface Setting {
  key: string;
  group: string;
  type: SettingType;
  value: SettingValue;
  default: SettingValue;
  locked: boolean;
  /** Where a locked value comes from (config file or environment). */
  source: string | null;
  options?: string[];
  /** Omitted when zero. */
  min?: number;
  max?: number;
}

export type JobState = "queued" | "running" | "retrying" | "failed" | "done";

export interface Job {
  id: Id;
  kind: string;
  state: JobState;
  summary: string;
  attempts: number;
  run_at: Timestamp;
  last_error: string | null;
  created_at: Timestamp;
  updated_at: Timestamp;
}

export type TelegramProxyType = "none" | "socks5" | "mtproxy";

/** Outbound proxy used for Telegram traffic. Secrets are never returned. */
export interface TelegramProxyConfig {
  type: TelegramProxyType;
  host: string;
  port: number;
  username: string;
  has_password: boolean;
  has_secret: boolean;
  locked: boolean;
  /** Where a locked value comes from (config file or environment). */
  source: string | null;
}

export interface TelegramProxyUpdate {
  type: TelegramProxyType;
  host?: string;
  port?: number;
  username?: string;
  password?: string;
  clear_password?: boolean;
  secret?: string;
  clear_secret?: boolean;
}

// ---- Telegram imports ---------------------------------------------------------

export interface ImportAccount {
  id: Id;
  label: string;
  username: string;
}

export interface ImportSources {
  encryption_enabled: boolean;
  vault_locked: boolean;
  bots: ImportAccount[];
  accounts: ImportAccount[];
}

export type ImportDialogKind = "saved" | "user" | "group" | "channel";

export interface ImportDialog {
  chat_id: string;
  access_hash: string;
  kind: ImportDialogKind;
  title: string;
  username: string;
}

export interface ImportChatFile {
  message_id: string;
  chat_id: string;
  access_hash: string;
  filename: string;
  mime: string;
  size: number;
  date: Timestamp;
}

export interface ImportCounts {
  total: number;
  queued: number;
  running: number;
  completed: number;
  failed: number;
}

export type ImportSessionState = "listening" | "queued" | "running" | "completed" | "expired" | "cancelled" | "failed";

export interface ImportSession {
  id: Id;
  mode: "bot" | "account";
  account_id: Id;
  bot_username: string;
  target_parent_id: Id;
  target_path: string;
  encrypt: boolean;
  source_chat_title: string;
  state: ImportSessionState;
  expires_at: Timestamp | null;
  last_error: string;
  created_at: Timestamp;
  updated_at: Timestamp;
  counts: ImportCounts;
}

export type ImportItemState = "queued" | "running" | "completed" | "failed" | "skipped";

export interface ImportItem {
  id: Id;
  session_id: Id;
  source_message_id: string;
  filename: string;
  mime: string;
  size: number;
  state: ImportItemState;
  node_id: Id | null;
  error: string;
}

export interface StartBotImportRequest {
  account_id: Id;
  target_parent_id: Id;
  encrypt: boolean;
}

export interface StartAccountImportRequest {
  account_id: Id;
  chat_id: string;
  access_hash: string;
  chat_title: string;
  target_parent_id: Id;
  encrypt: boolean;
  files: { message_id: string; filename: string; mime: string; size: number }[];
}
