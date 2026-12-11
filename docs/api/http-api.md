# TelegramDrive HTTP API

The API is served under `/api`. Application IDs are decimal strings. The
virtual root is `"0"` for each user. Use RFC 3339 timestamps except
`uploads.mtime`, which is Unix seconds. Requests with JSON bodies use
`Content-Type: application/json`. Send `X-TGD-CSRF: 1` on mutations.

Login and first-run administrator setup set the HttpOnly, SameSite=Lax
`tgd_session` cookie. The server stores its SHA-256 digest. Logout, account
disablement, and password changes revoke the relevant sessions. The cookie
uses Secure when the request arrives over HTTPS or behind a reverse proxy
sending `X-Forwarded-Proto: https`.

JSON failures use `{"error":{"code":"…","message":"…","details":{…}}}`.
`details` is optional. A response can include `Retry-After` when Telegram or
the server throttles a request. A 204 response has an empty body.

## Setup and account management

| Method and path | Input and result |
| --- | --- |
| GET `/setup` | Returns `{step}`. Steps are `admin`, `encryption`, `accounts`, `channel`, and `done`. |
| POST `/setup/admin` | Creates the first administrator from `username` and `password`. Returns `{user,config}`. |
| GET `/setup/oidc-pending` | Returns the pending OIDC identity (`email`, suggested username) stored in the short-lived OIDC setup cookie during initial OIDC bootstrap. |
| POST `/setup/oidc-admin` | Claims the first administrator account via OIDC using `setup_token` (when `setup.token` is configured) and `username`. Returns `{user,config}`. |
| POST `/setup/encryption` | Administrator sets `passphrase` or explicit null to select plaintext storage. |
| GET `/auth/providers` | Returns enabled sign-in methods (`password`, `oidc`, `setup_token_configured`). |
| GET `/auth/oidc/login` | Starts the OIDC authorization code + PKCE flow and redirects to the configured provider. Accepts an optional local `next` redirect path. |
| GET `/auth/oidc/callback` | Completes the OIDC callback, validates `state`/`nonce`/ID token, and either signs the user in, auto-registers (if enabled), or redirects to `/setup?oidc=1` on an empty instance. |
| POST `/auth/login` | Accepts `username`, `password`, and optional `totp_code`. Returns the same fields as GET `/auth/me`. |
| GET, PATCH `/auth/me` | Returns `{user,config,encryption_enabled,key_locked}`. The user includes `root_id` and `has_password`. PATCH accepts `locale` set to `en` or `tr`. |
| POST `/auth/logout` | Revokes the current session. |
| POST `/auth/password` | Changes the signed-in user's password using `current_password`, `new_password`, and `totp_code` (required when TOTP is enabled). Returns 204 and revokes other sessions, WebDAV application passwords, and S3 credentials. |
| POST `/auth/totp` | Sets a base32 `secret` with a current `code` and the drive `password`. Use `secret:null` and `current_code` to remove an existing TOTP secret. Changing an existing secret also requires `current_code`. |
| GET `/invites/{token}` | Returns role and expiry for an available invitation. |
| POST `/invites/{token}/accept` | Consumes the invitation using `username` and `password`. Returns `{user,config}`. |
| GET, POST `/admin/users` | Lists users or creates one with `username`, `password`, `role` and optional `quota_bytes`. |
| PATCH `/admin/users/{id}` | Changes role, disabled status, password, or quota. A null quota is unlimited. |
| DELETE `/admin/users/{id}` | Deletes an empty user and returns 204. Returns 400 `cannot_delete_self` for the caller's account, 409 `last_admin` for the last enabled administrator, or 409 `user_in_use` when the user owns files, folders, channels, or unfinished uploads. |
| GET, POST `/admin/invites` | Lists invitations or issues a single-use invitation with `role` and `expires_in_hours`. The creation response contains the URL. |
| DELETE `/admin/invites/{id}` | Revokes an invitation. |
| GET `/accounts` | Returns Telegram account availability and daily usage. |
| GET, POST `/admin/accounts` | Lists Telegram accounts or registers a bot token (`kind:"bot",token`) or Premium user session (`kind:"user",session_string`). `label` is optional. |
| PATCH, DELETE `/admin/accounts/{id}` | Changes `label`, `enabled`, `daily_quota`, or `rps` (1–100), or removes the account. Give another account access to its channels first to preserve access to documents. |
| POST `/admin/accounts/phone` | Starts a Telegram phone challenge with `phone` and optional `label`. Returns `id`, `step`, and `expires_at`. |
| POST `/admin/accounts/phone/{id}` | Continues the challenge with `code`, then with `password` if the response calls for Telegram two-step verification. A successful login registers a Premium account. |
| POST `/admin/accounts/qr` | Starts a QR attempt with optional `label`. Returns 201 with `id`, `step:"starting"`, and `expires_at`. |
| GET `/admin/accounts/qr/{id}` | Polls for the current step, QR URL, or terminal error. |
| POST `/admin/accounts/qr/{id}` | Submits the Telegram two-step password when requested, or registers the account when ready. |
| DELETE `/admin/accounts/qr/{id}` | Cancels the attempt and closes its Telegram connection. Returns 204. |
| GET, POST `/admin/channels` | Lists channels or connects a channel using `owner_user_id` and its positive bare `telegram_id`. Omit the Telegram ID to create a private channel with a Premium account. Re-registering a channel for the same user refreshes verified access. |
| PATCH `/admin/channels/{id}` | Sets `active` for future writes. Existing files stay readable through configured accounts. |
| DELETE `/admin/channels/{id}` | Removes an empty channel registration and returns 204. Returns 409 `channel_in_use` when files, unfinished uploads, or pending vault publication use the channel. The Telegram channel and its messages stay in Telegram. |
| POST `/admin/channels/check` | Verifies bot/account admin access against configured Telegram channels and refreshes access status. |
| POST `/admin/unlock` | Unlocks the in-memory master key with `passphrase` when restart locking is enabled. |
| PATCH `/admin/vault` | Takes `current_passphrase` and `new_passphrase` to rewrap the same key. Channel vault messages update asynchronously. |
| GET, PATCH `/admin/settings` | Reads runtime settings or changes a `values` map. YAML and environment overrides appear locked. |
| GET `/admin/jobs` | Lists work with `state`, `cursor`, and status/error information. |

`user.has_password` is false for an OIDC-only account. `encryption_enabled`
indicates that a vault is configured. `key_locked` indicates that the configured
vault requires an unlock and the server has yet to load the master key.

Password changes keep the current session active. New passwords must be
12–1024 bytes. The endpoint returns 400 `password_not_set` for an OIDC-only
account, 400 `invalid_password` for an invalid new password, and 403
`password_login_disabled` when the OIDC configuration disables password
sign-in. It returns 403 `invalid_credentials` for an incorrect current
password, 401 `totp_required` for a missing code, and 403 `invalid_totp`
for an invalid or previously used code.

User passwords are at least 12 bytes. Usernames are 1–32 ASCII letters,
digits, underscores, dashes, or dots. Administrative operations require an
active drive administrator.

### Telegram QR login

Poll the attempt about once per second. During `step:"scan"`, render
`url` as a QR code until `token_expires_at`. Telegram may rotate the URL
while the attempt is active. If the token has expired and its replacement
is pending, the response omits both fields.

During `step:"password"`, POST `{"password":"…"}`. A 202 response with
`step:"verifying"` acknowledges receipt. Resume polling. A wrong password
returns the attempt to `password` with `invalid_password:true`. After five
rejections the attempt returns a terminal `invalid_telegram_login` error.

During `step:"ready"`, POST `{}` to register the Premium account and
receive the usual 201 account response. Registering an existing account
returns 409 `account_exists`. Posting before the expected step returns
409 `login_not_ready`. A non-Premium account is rejected. Responses
contain no Telegram session credentials.

The attempt belongs to the initiating administrator's drive session.
Unknown, cancelled, expired, and other sessions' attempt IDs return 404
`login_expired` to authenticated administrators. Attempts last five
minutes and end on logout or server shutdown. Cancelling before
registration discards the drive's attempt. If Telegram already approved
the scan, manage the resulting Telegram authorization in Telegram's
Devices settings.

## Files and folders

| Method and path | Input and result |
| --- | --- |
| GET `/nodes/{id}` | Returns the node and its ancestor `path`. |
| GET `/nodes/{id}/children` | Lists children with `sort=name\|modified\|size`, `order=asc\|desc`, optional `kind`, `limit`, and `cursor`. |
| POST `/nodes` | Creates a directory using `parent_id`, `name`, and optional `exist_ok`. |
| PATCH `/nodes/{id}` | Renames a node using `name`. |
| POST `/nodes/move` | Moves `ids` to the directory `target_id` and returns `{nodes}`. |
| POST `/nodes/copy` | Copies `ids` to the directory `target_id` and returns `{nodes}`. Copied folders populate through background jobs. |
| POST `/nodes/trash` | Trashes `ids` and their descendants. |
| GET `/nodes/{id}/content` | Downloads file content with HTTP Range support. |
| GET `/nodes/{id}/telegram` | Returns actual Telegram document names, captions, and message IDs for a file. |
| GET `/zip?ids=…` | Downloads a streaming ZIP of comma-separated node IDs. |
| GET `/search?q=…` | Finds nodes by name and returns their parent paths. |
| GET `/recent` | Lists recently modified nodes and their parent paths. |
| GET `/trash` | Lists trashed roots, original paths and scheduled purge times. |
| POST `/trash/restore` | Restores `ids` to their original parent and returns `{nodes}`. |
| POST `/trash/delete`, `/trash/empty` | Queues permanent Telegram message deletion. Delete takes `ids`. |

Node listings use `{items,next_cursor,total}`. Follow the returned cursor
until it is null. During caption synchronization, file nodes report
`status:"caption_pending"`. A copy uses a new logical file ID but retains
the original Telegram document filename, as dictated by Telegram's copy
operation.

## Download cache

On Linux, set `download-cache.max-bytes` (or
`TELEGRAMDRIVE_DOWNLOAD_CACHE_MAX_BYTES`) to a positive byte limit to enable
the disk cache for file downloads, Range requests, and streaming ZIPs. Set
`download-cache.min-free-bytes` (or
`TELEGRAMDRIVE_DOWNLOAD_CACHE_MIN_FREE_BYTES`) to reserve available space
on the cache filesystem. Both settings default to zero. Disabling the cache
leaves existing cache files on disk.

The server uses a private `download-cache` directory under `data-dir` and
takes an exclusive lock on it. It caches aligned Telegram windows of up to
1 MiB. Encrypted files leave ciphertext on disk and still require an
unlocked key to download. Unencrypted files leave their stored bytes on
disk. Ownership and access checks apply before the cache is consulted.
Deleting a file blocks further downloads through its node. Its cached
windows can remain on disk until eviction.

The byte cap counts complete and in-progress cache files, including their
integrity checksums, rounded up per file to the filesystem block size.
The cache keeps at most 65,536 windows in its index and evicts the least
recently used windows during service. At startup it cleans up interrupted
writes, accounts for existing files, and trims them to the configured limits. Missing, corrupt, or unavailable cache entries
fall back to Telegram. If a write cannot stay within the limits, the
download continues without storing that window.

## Uploads

1. Create an upload with `POST /uploads` and `parent_id`, `name`, `size`,
   `mtime`, and optionally `segment_hashes`. Each hash is a hex BLAKE3
   digest for one consecutive 8 MiB plaintext segment. A verified
   deduplication hit or empty file returns `status:"completed"` and
   `node` when available immediately. A deduplicated copy queued for
   retry returns HTTP 202 with `status:"copy_pending"`, `upload_id`,
   `expires_at`, and `deduplicated:true`. Poll the upload for its node
   or cancel it using the same upload ID. If the job exhausts its
   retries, polling reports `error_code:"copy_failed"`. Copy sessions
   accept no chunk data. A regular upload response contains `status:"pending"`,
   `upload_id`, `chunk_size`, `expires_at` and a list of
   `{no,offset,size}` parts.
2. Send raw bytes to `PUT /uploads/{id}/parts/{no}?offset=…` with
   Content-Length. The offset is measured from the start of the part.
   Use the next chunk boundary relative to that part, clipped by its
   length. Separate parts may upload concurrently. The reply contains
   `confirmed`, `upload_state`, `account`, and `node` if completed.
3. Resume through `GET /uploads/{id}`. The authoritative `confirmed`
   position reflects a contiguous stored prefix and may require resending
   a plaintext segment. An offset conflict includes
   `error.details.confirmed`. Replayed bytes must match the staged
   segment's digest. A completed part is acknowledged at its full size
   after Telegram returns the message ID.
4. Cancel with `DELETE /uploads/{id}`. A durable cleanup job removes
   documents from abandoned or cancelled uploads.

New byte-upload plans cap each Telegram document at 2,000 MiB of stored data,
including encryption overhead. The Premium path above that size has
yet to be validated. The upload buffer budget must be at least 20 MiB.

Requests default to 16 MiB for both storage modes. The chunk size is
fixed for each upload at creation. For encrypted uploads, the server
keeps any ciphertext suffix shorter than a Telegram piece in the
database along with its acknowledged offset. It combines that suffix
with the next request and clears it when the part is published. No
plaintext or complete HTTP chunks are staged. Confirmed Telegram
pieces and segment digests remain usable across restarts and upgrades.
For an upload started before this change, fetch its current status
before resuming to get the current chunk size and offset. If Telegram
forgets a partial file, the part restarts with a new Telegram upload
ID and an offset of zero. Temporary account pauses preserve this
checkpoint and return `Retry-After`. If the assigned account loses
access permanently, a part within the validated stored size limit can
restart on another account. The client receives the usual
`offset_mismatch` with `confirmed:0` if it tries the old offset.
Previously planned oversized parts can start on an eligible Premium
account or continue on their current Premium account. If that route is
lost, the part status reports
`error_code:"upload_replan_required"` and PUT returns HTTP 409 with
that code. Cancel the session and request a new part plan.

Telegram postings with an uncertain outcome are reconciled against channel
messages before a retry can publish another document. Reconciliation
prefers an eligible bot reader and saves the next unread ID after each
batch. The scan uses an exact upper bound and checks back to the
recorded send floor, or to the start of the channel for older sessions.
If a scan cannot establish the outcome, the send stays pending. PUT
can return HTTP 503 with `upload_outcome_pending` while reconciliation
is in progress. Cleanup retains unresolved posts and proceeds with other
parts and sessions. A channel creation with an uncertain outcome is held
until an administrator checks Telegram and registers the channel ID.

## Channel capacity and account admission

Each new upload or server-side copy reserves a document slot on an active
channel before posting. Each channel's limit includes its prior document
posts and current reservations. New placements rotate among eligible
channels. With an available Premium channel creator, maintenance keeps
two usable channels per user and provisions replacements when capacity
runs out. A bot-only installation uses channels supplied by the admin.
Existing reservations can finish on a channel taken out of rotation.

The admin account response includes `max_concurrent_parts`. Set it with
`PATCH /admin/accounts/{id}` to an integer from 1 to 8. It defaults to 2
and limits active chunks and document posts per account, including
server-side copies and worker retries. An idle resumable part keeps its
channel reservation and releases the account slot. If the account is
busy, the response includes `Retry-After`. Assigned uploads charge
stored bytes against the account's daily quota before sending pieces.
A revoked Telegram authorization disables the account. Account health
retains the Telegram RPC type for `FLOOD_WAIT` and `FLOOD_PREMIUM_WAIT`.

## Local commands

`telegramdrive serve -c config.yaml` opens and migrates the configured
database and starts the API and maintenance workers. `GET /healthz`
checks the database connection.

`telegramdrive recover --db recovered.db --channel CHANNEL -c config.yaml
--bot-token TOKEN_FILE --passphrase PASSPHRASE_FILE` rebuilds a new SQLite
database. `--session` selects a session file instead of a bot token.
`--top CHANNEL=MESSAGE_ID` supplies an exact scan bound and avoids posting
a probe. `--key-file` changes the master key destination. Recovery verifies
stored part hashes and imports unknown users disabled. Bootstrap can adopt
a recovered username as the first administrator. Register Telegram
credentials and reconnect each recovered channel to restore access. Empty
folders and zero-byte files require a database backup.

`telegramdrive admin reset-password USER --password-file FILE -c
config.yaml` changes a drive password and revokes existing sessions.

## WebDAV

Connect to `/webdav/` on the regular TelegramDrive HTTP listener. Configure
rclone with backend `webdav`, vendor `other`, the full URL including
`/webdav/`, your drive username, and an application password. Use HTTPS
outside loopback. WebDAV uses HTTP Basic authentication. Browser session
cookies, account passwords and Telegram credentials do not authenticate
WebDAV requests.

### Application passwords

Manage passwords through the authenticated JSON API using the session cookie
and the usual `X-TGD-CSRF: 1` header on mutations.

| Method and path | Input and result |
| --- | --- |
| GET `/api/auth/app-passwords` | Lists the caller's credentials as `{items:[{id,label,created_at}]}`. |
| POST `/api/auth/app-passwords` | Takes `label`, the drive account's `password`, and `totp_code` if TOTP is enabled. Returns 201 with `{id,label,created_at,password}`. |
| DELETE `/api/auth/app-passwords/{id}` | Revokes the caller's credential. Returns 204, or 404 for an unknown ID or one belonging to another user. |

Save the generated password when created. The DB stores only its digest.
Each user can have up to 32 active credentials. Issuance consumes an unused
TOTP code when configured. A password reset, disabling the account, or
changing TOTP revokes its application passwords. Revocation takes effect for
subsequent requests. Logging out of the web API leaves application passwords
active.

### Client behavior and limits

- Each user sees their own virtual root. `OPTIONS`, `PROPFIND` with
  `Depth: 0` or `1`, `MKCOL`, `PUT`, `GET`, `HEAD`, `MOVE`, `COPY` and
  `DELETE` support rclone's ordinary file and directory operations.
  Downloads support byte ranges. Paths use the same name and caption length
  rules as the JSON API.
- `MOVE` and `COPY` require a same-host or absolute-path `Destination`
  under `/webdav/`. They honor `Overwrite: F`. Parent directories must
  exist. `COPY` supports depth 0 or infinity. Recursive copies use the
  normal durable copy jobs: a transient Telegram failure can leave a
  collection visible while its pending files are retried.
- Uploads, copies and moves return 201 for newly created destinations or
  204 on replacement. An existing upload or copy target remains readable
  during file transfer and goes to trash when its replacement is published.
  Deleting a directory also trashes its contents. Trashed files and pending
  deliveries count toward the user's normal quota.
- Known-size PUTs stream through the shared upload pipeline. An
  unknown-length PUT requires `spool.enabled: true` and an existing
  writable `spool.dir`. The spool is off by default. Temporary files are
  unlinked before writing and encrypted with an in-memory key. At most two
  requests can spool at once across all users in the server process. The
  aggregate payload cap is `spool.max-bytes` (5 GiB by default), and the
  server checks for at least 256 MiB of free filesystem space before
  writing each buffer. A disabled spool returns 411. Capacity exhaustion
  returns 507, and saturated concurrency returns 429 with `Retry-After`.
- Retry a failed WebDAV PUT with the whole body. Telegram parts use the
  same durable checkpoints as the JSON API, which also exposes explicit
  client-side resume. The server accepts create-only PUT with
  `If-None-Match: *` and Unix-second modification times via `X-OC-Mtime`.
  WebDAV write locks, dead properties, and partial PUTs are outside the
  supported client operations.

## S3

The same server exposes a path-style S3 endpoint at `/s3`. Use region
`us-east-1` and bucket `drive`. Each signing credential maps that bucket
to its owner's existing drive tree, including for administrators. Use HTTPS
outside localhost. Preserve the original Host, escaped path, query, and
signed headers through any reverse proxy.

### Signing credentials

These JSON routes require the drive session cookie and the usual CSRF header
for writes. S3 requests use SigV4 with the separate credential.

| Method and path | Input and result |
| --- | --- |
| GET `/api/auth/s3-credentials` | Lists the caller's credentials as `{items:[{id,label,created_at}]}`. |
| POST `/api/auth/s3-credentials` | Takes `label`, the drive account's `password`, and an unused `totp_code` when TOTP is enabled. Returns 201 with `{id,label,created_at,secret_access_key}`. Copy the secret from this response. |
| DELETE `/api/auth/s3-credentials/{id}` | Revokes the caller's credential. Returns 204, or 404 if the credential is unknown or belongs to another user. |

Use `id` as the access key ID. Each user can have up to 32 S3 credentials.
Disabling the account, resetting its password, or changing TOTP revokes its
S3 credentials. Requests already authenticated can finish. Signing secrets
are encrypted in the database using the local `DataDir/s3.key` file. Retain
this file with server key backups to preserve credentials across a database
restore. The key is independent of the drive content encryption key.

### rclone

Add a remote like this to rclone's config. Replace the endpoint and both
credential values.

```ini
[tgd-s3]
type = s3
provider = Other
env_auth = false
access_key_id = <credential id>
secret_access_key = <secret_access_key>
region = us-east-1
endpoint = https://drive.example.com/s3
force_path_style = true
list_version = 2
upload_cutoff = 64Mi
chunk_size = 16Mi
upload_concurrency = 2
```

Run `rclone lsf tgd-s3:drive` or
`rclone copyto ./file.bin tgd-s3:drive/folder/file.bin`. For concurrent
transfers, keep the total number of simultaneous PUTs near two to avoid
staging throttles. For large files, choose a chunk size that keeps the
upload under the part cap and fits the configured aggregate spool budget.

### Operations and limits

- Bucket discovery, location, and HEAD are supported. Creating the fixed
  `drive` bucket is idempotent. The bucket itself cannot be deleted.
- ListObjects V1 and V2 use bytewise key order, a maximum of 1,000 results
  per page, a prefix, an optional `/` delimiter, and optional URL encoding.
  V1 uses a marker and V2 uses an opaque continuation token. Pages reflect
  the current tree as it changes.
- Keys follow the drive's path and caption limits. PUT and same-bucket
  CopyObject create missing parent directories. Trailing-slash objects
  represent directories and accept only an empty PUT. Deleting a directory
  marker requires an empty directory. Deleting a file is idempotent and
  sends it to the drive trash. Bulk delete accepts up to 1,000 keys.
- Objects support HEAD and GET with a single byte range. Single PUTs return
  MD5 ETags and multipart objects return multipart ETags. Older drive
  objects use opaque validators where an MD5 is unavailable. rclone's
  modification time metadata is supported. PUT supports
  `If-None-Match: *`. CopyObject preserves the source's drive metadata.
- The server accepts header and query SigV4, including
  `UNSIGNED-PAYLOAD` for S3 clients that rely on TLS. It verifies declared
  SHA-256, Content-MD5, and supported S3 checksum headers before committing
  changes. Supported additional algorithms are CRC32, CRC32C, CRC64NVME,
  SHA-1, and SHA-256. AWS streaming signatures and trailer checksums,
  versioning, ACLs, object tagging, and UploadPartCopy are outside this
  endpoint's scope.
- Nonempty PUT, unknown-length PUT, and multipart require
  `spool.enabled: true` and an existing writable `spool.dir`. S3 and
  WebDAV share the aggregate `spool.max-bytes` limit (5 GiB by default),
  a 256 MiB free-space floor, and two concurrent staging slots. Temporary
  files are unlinked immediately and encrypted with per-file ephemeral keys.
  The server admits up to 16 concurrent S3 requests per process. Control
  XML is capped at 1 MiB. A full spool returns 507 and temporary concurrency
  or multipart metadata exhaustion returns 503.
- Multipart supports initiation, upload and replacement of parts, paginated
  part listing, completion, and abort. Part numbers range from 1 to 10,000
  with at most 256 retained parts and 32 open multipart uploads across the
  process. Parts are at most 5 GiB, and all completed parts except the last
  must be at least 5 MiB. The total staged object must fit the shared spool.
  Replacing a part needs room for the new part while the old one remains
  available. Completion verifies the ordered part list and ETags before
  sending to Telegram. The existing object remains readable until the
  replacement publishes. Verified objects use the drive's normal encryption,
  captions, and upload checkpoints.
- Incomplete multipart uploads expire 24 hours after initiation and are
  swept every minute. Abort, successful completion, shutdown, and process
  restart release staged parts. After restart, clients start a new multipart
  upload. An upload ID stops working after completion, abort, expiry, or
  restart. Route all requests for an upload to the same process.
