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
  root_id: Id;
  totp_enabled: boolean;
  /** False for SSO-only accounts that never set a local password. */
  has_password?: boolean;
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

export interface LoginRequest {
  username: string;
  password: string;
  totp_code?: string;
}

export interface AuthProviders {
  password: boolean;
  oidc: {
    enabled: boolean;
    display_name?: string;
    login_url?: string;
  };
  setup_token_configured: boolean;
}

export interface OIDCPendingSetup {
  pending: boolean;
  email?: string;
  suggested_username?: string;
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
  size: number;
  mime: string;
  encrypted: boolean;
  status: NodeStatus;
  part_count: number;
  created_at: Timestamp;
  modified_at: Timestamp;
  /** Whether at least one non-trashed child directory exists. */
  has_subdirs: boolean;
  content_hash?: string | null;
}

export interface PathEntry {
  id: Id;
  name: string;
}

export interface NodeWithPath extends DriveNode {
  /** Ancestors from the root ({id:"0",name:""}) down to the parent. Empty for the root. */
  path: PathEntry[];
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

export interface CreateUploadRequest {
  parent_id: Id;
  name: string;
  size: number;
  /** Unix seconds. */
  mtime: number;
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
  disabled: boolean;
  totp_enabled: boolean;
  created_at: Timestamp;
  last_seen_at: Timestamp | null;
}

export interface Invite {
  id: Id;
  role: Role;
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
