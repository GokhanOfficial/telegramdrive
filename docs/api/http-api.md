# TelegramDrive HTTP API

The API is served under `/api`. Application IDs are decimal strings. The
virtual root is `"0"` for each user. Use RFC 3339 timestamps except
`uploads.mtime`, which is Unix seconds. Requests with JSON bodies use
`Content-Type: application/json`. Send `X-TGD-CSRF: 1` on mutations.

Browser requests are authenticated by the `ory_kratos_session` cookie. The
server asks Ory Kratos about it and accepts only active sessions, with a cache
of 20 seconds that logout clears at once. Signing in, passwords, passkeys and
second factors are Kratos self-service flows; TelegramDrive has no login
endpoint of its own.

Requests fail with 401 `unauthenticated` without an active session, 401
`second_factor_required` while a second factor is outstanding, 403
`account_disabled` for a disabled drive user, 409 `account_link_ambiguous`
when an identity matches several existing users, and 503 `auth_unavailable`
when Kratos does not answer.

JSON failures use `{"error":{"code":"…","message":"…","details":{…}}}`.
`details` is optional. A response can include `Retry-After` when Telegram or
the server throttles a request. A 204 response has an empty body.

## Setup and account management

| Method and path | Input and result |
| --- | --- |
| GET `/setup` | Returns `{step}`. Steps are `admin` (no administrator has signed in yet), `encryption`, `accounts`, `channel`, and `done`. |
| POST `/setup/encryption` | Administrator sets `passphrase` or explicit null to select plaintext storage. |
| GET `/auth/config` | Public. Returns `{kratos_public_url,portal_settings_url,invite_signup}`. `invite_signup` is true with the bundled Kratos, where an invitation creates the account. |
| GET, PATCH `/auth/me` | Returns `{user,config,encryption_enabled,key_locked,storage_ready,own_accounts_count,own_channels_count}`. The user includes `root_id` and the `email` and `name` of the identity. PATCH accepts `locale` set to `en` or `tr`. |
| POST `/auth/logout` | Drops the cached session and returns 204. The browser then ends the Kratos session through `/self-service/logout/browser`. |
| GET `/invites/{token}` | Returns `expires_at` for an available invitation. |
| POST `/invites/{token}/accept` | Uses up the invitation. A signed-in caller accepts it as they are (204). With the bundled Kratos, anyone else sends `email`, `username` and `password` to create an account (201) and then signs in. |
| GET `/admin/users` | Lists users. |
| PATCH `/admin/users/{id}` | Changes `disabled` or `quota_bytes`. A null quota is unlimited. The role follows the Kratos identity. |
| DELETE `/admin/users/{id}` | Deletes an empty user and returns 204. Returns 400 `cannot_delete_self` for the caller's account, 409 `last_admin` for the last enabled administrator, or 409 `user_in_use` when the user owns files, folders, Telegram accounts, channels, or unfinished uploads. The Kratos identity stays, and signing in again creates an empty user; disable a user to block access. |
| GET, POST `/admin/invites` | Lists invitations or issues a single-use invitation with `expires_in_hours`. Invitations never grant administrator rights. The creation response contains the URL. |
| DELETE `/admin/invites/{id}` | Revokes an invitation. |
| GET `/accounts` | Returns the signed-in user's Telegram accounts, availability, daily usage, and access to their own active channels. |
| GET, POST `/me/accounts`, `/admin/accounts` | Lists accounts or registers a bot (`kind:"bot",token`) or Premium user session (`kind:"user",session_string`). Accepts optional `label` and Telegram API credentials. |
| PATCH, DELETE `/me/accounts/{id}`, `/admin/accounts/{id}` | Updates `label`, `enabled`, `daily_quota`, `rps` (1–100), `max_concurrent_parts` (1–8), or API credentials, or removes the account. Give a same-owner replacement access to its channels before removing an account that they depend on. Keep a bot for file reads. |
| POST `/me/accounts/phone`, `/admin/accounts/phone` | Starts a Telegram phone challenge with `phone`, optional `label`, and optional Telegram API credentials. Returns `id`, `step`, and `expires_at`. |
| POST `/me/accounts/phone/{id}`, `/admin/accounts/phone/{id}` | Continues the challenge with `code`, then with `password` if Telegram asks for two-step verification. A successful login registers a Premium account. |
| POST `/me/accounts/qr`, `/admin/accounts/qr` | Starts a QR attempt with optional `label` and Telegram API credentials. Returns 201 with `id`, `step:"starting"`, and `expires_at`. |
| GET, POST, DELETE `/me/accounts/qr/{id}`, `/admin/accounts/qr/{id}` | Polls the attempt, submits the two-step password or registers the account once ready, or cancels the attempt and returns 204. |
| GET, POST `/me/channels`, `/admin/channels` | Lists channels or registers a positive bare `telegram_id`. Omit the Telegram ID to create a private channel with a Premium account belonging to the owner. Re-registering a channel refreshes verified access. |
| PATCH `/me/channels/{id}`, `/admin/channels/{id}` | Sets `active` for future writes. Existing files stay readable through the owner's configured bots. |
| DELETE `/me/channels/{id}`, `/admin/channels/{id}` | Removes an empty channel registration and returns 204. Returns 409 `channel_in_use` when files or unfinished uploads use the channel. The Telegram channel and its messages stay in Telegram. |
| POST `/me/channels/check`, `/admin/channels/check` | Verifies same-owner Telegram admin grants and returns `checked`, `granted`, `missing`, and `errors` counts. Accepts optional `account_id` and `channel_id`. |
| POST `/admin/unlock` | Unlocks the in-memory master key with `passphrase` when restart locking is enabled. |
| GET `/admin/vault` | Returns `{require_unlock,key_file_present}`: whether the server needs the passphrase after a restart, and whether an unencrypted master key file exists on its disk. |
| PATCH `/admin/vault` | Takes `current_passphrase` and `new_passphrase` to rewrap the same key. Channel vault messages update asynchronously. |
| GET, PATCH `/admin/settings` | Reads runtime settings or changes a `values` map. YAML and environment overrides appear locked except for `folder-size-minutes`, where they set the editable default. |
| GET, PUT `/admin/telegram/proxy` | Read or replace the Telegram proxy. See below for credential handling. |
| GET `/admin/jobs` | Lists work with `state`, `cursor`, and status/error information. Finished jobs are kept for a day, failed ones for 30 days. |

`encryption_enabled`
indicates that a vault is configured. `key_locked` indicates that the configured
vault requires an unlock and the server has yet to load the master key.

Usernames are 1–32 ASCII letters,
digits, underscores, dashes, or dots. Administrative operations require an
active drive administrator.

### Transfer totals

The `user` object returned by `/auth/me` and each user returned by
`/admin/users` include integer `uploaded_bytes` and `downloaded_bytes`
fields. Admin create and update responses include the same fields. Totals
start at zero for existing and new users and accumulate across requests.

Uploads count file payload bytes consumed by web chunks, WebDAV PUT, S3
PUT and S3 multipart UploadPart, including bytes read before an error.
Downloads count content response body bytes accepted by the HTTP writer,
including Range and ZIP responses and bytes written before an interrupted
stream. ZIP headers and multipart range framing are part of those response
bodies. HEAD, revalidation responses, metadata operations, and server-side
copies add no bytes. The counters exclude HTTP transport overhead and may
include bytes buffered by the server before a connection closes.

Archive inspection and individual entry downloads are an exception. Both
`/archive` endpoints count the stored bytes fetched from Telegram, including
encryption overhead and any read windows needed to open the ZIP. Cache hits
add no bytes. The JSON listing and decompressed output are not counted again.

### Storage analytics

These read-only endpoints require a signed-in session and report the current
user's own storage and transfers.

- `GET /me/storage` returns the generation time, quota (null for unlimited),
  and quota usage including trash. Live file and folder counts exclude the
  virtual root. File categories always include `photos`, `videos`, `audio`,
  `documents`, `archives`, `code`, and `other`. The filename extension takes
  precedence over the stored MIME type, including `.ts` as `code` to match
  the web classifier. Trash bytes include all trashed files,
  and the trash count matches the entries shown in Trash. Encryption totals
  cover live encrypted files. The response includes up to eight root folders
  ranked by recursive live bytes (ascending ID breaks ties), plus 12 UTC
  calendar months of live files grouped by creation date, oldest first with
  empty months included.
- `GET /me/storage/files?category=<kind>&cursor=<cursor>&limit=25` lists live
  files by descending size and descending ID. The optional category filters the
  results and the total. The limit accepts integers from 1 through 200.
  The response includes `items`, `total`, and `next_cursor` (null on the final
  page). Each item includes `parent_path`, with `/` for root-level files.
  Invalid category, limit, or cursor values return 400.
- `GET /me/storage/bandwidth?days=30` returns upload and download bytes and
  transfer counts for the requested window, plus byte totals for today and all
  time. The daily series lists every UTC date in the window, oldest first, and
  includes zeroes for days without traffic. The window ends today and is clamped
  to 7–90 days. Non-integer values return 400. Each recorded transfer delta
  adds one count per direction with positive bytes. Transfers recorded before
  daily tracking began appear in the all-time totals.

### Telegram storage ownership

Signed-in users manage their own Telegram accounts and channels under
`/me`. A self-service request for another user's account or channel ID
returns 404. Administrator lists cover all users. For administrator account
registration, including phone and QR sign-in, `owner_user_id` defaults to
the signed-in administrator. Administrator channel registration requires an
`owner_user_id`. Account management responses include `owner_user_id` and
`owner_username`.

`storage_ready` becomes true once an enabled bot or Premium account has a
verified admin grant on an active channel belonging to the same user.
`own_accounts_count` counts the user's enabled bots and Premium accounts.
`own_channels_count` counts the user's active channels. Nonempty uploads
require storage for the uploader and otherwise return 409
`storage_required`. Downloads and reconciliation scans use the channel
owner's bots. Server-side copies and deduplication use only the uploader's
files and same-owner routes.

On upgrade, existing Telegram accounts go to the earliest active
administrator, or to the earliest user if no active administrator exists.
Channel ownership stays with the current owner. Users whose channels
previously used a shared account must connect their own Telegram accounts
and grant them admin access to those channels.

### Per-account Telegram API credentials

Send a positive `app_id` (up to 2,147,483,647) and nonblank `app_hash`
together on account registration, including the first phone or QR request.
Omit both to use the server's Telegram API credentials. If the Telegram
backend has no server credentials, supply an override when registering the
account. An incomplete or invalid pair returns 400 `invalid_api_credentials`.

Use PATCH with both fields to replace the override, or send
`{"clear_api_credentials":true}` by itself or with non-credential fields
to restore the server defaults. Updates invalidate the account's cached
Telegram connection. Credentials are stored in the encrypted account
session. Account list responses include `server_api_configured`, and each
account includes `has_custom_api_credentials` and, when set,
`custom_app_id`. The API hash remains write-only.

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

The attempt belongs to the initiating drive session and route
(`/me` or `/admin`). Unknown, cancelled, expired, and other sessions'
attempt IDs return 404 `login_expired`. Attempts last five
minutes and end on logout or server shutdown. Cancelling before
registration discards the drive's attempt. If Telegram already approved
the scan, manage the resulting Telegram authorization in Telegram's
Devices settings.

## Files and folders

| Method and path | Input and result |
| --- | --- |
| GET `/nodes/{id}` | Returns the node and its ancestor `path`. |
| GET `/nodes/{id}/children` | Lists visible children with `sort=name\|modified\|size`, `order=asc\|desc`, optional `kind`, `limit`, and `cursor`. |
| POST `/nodes` | Creates a directory using `parent_id`, `name`, and optional `exist_ok`. |
| PATCH `/nodes/{id}` | Updates any combination of `name`, `is_starred`, `is_archived`, and `is_hidden`. Returns the updated node. |
| POST `/nodes/flags` | Sets one or more flags on `ids` atomically and returns `{nodes}` in request order. |
| POST `/nodes/check-conflicts` | Checks `names` in `parent_id` and returns `{conflicts}`. |
| POST `/nodes/move` | Moves `ids` to `target_id` with optional `conflict` and returns `{nodes, skipped?}`. |
| POST `/nodes/copy` | Copies `ids` to `target_id` with optional `conflict` and returns `{nodes, skipped?}`. Copied folders populate through background jobs. |
| POST `/nodes/trash` | Trashes `ids` and their descendants. |
| GET, HEAD `/nodes/{id}/content` | Serves file content with HTTP Range support and optional `?inline=1` for preview. |
| PUT `/nodes/{id}/content` | Replaces file content with 0–2 MiB of raw bytes and returns the new node. |
| GET `/nodes/{id}/archive` | Lists ZIP or ZIP64 entries and size totals. |
| GET `/nodes/{id}/archive/entry` | Streams one ZIP entry selected by `index` or `path`, with optional `inline=1`. |
| GET `/nodes/{id}/telegram` | Returns actual Telegram document names, captions, and message IDs for a file. |
| GET `/zip?ids=…` | Downloads a streaming ZIP of comma-separated node IDs. |
| GET `/search?q=…` | Matches names and extensions case-insensitively using Unicode lowercase, treating Turkish İ, I, ı and i alike. Optional filters include `kind=photo\|video\|audio\|document\|archive`, `ext`, `min_size`, `max_size`, `after`, `before`, `starred`, `archived`, `include_hidden`, `sort=modified_at\|name\|size`, `dir=asc\|desc`, `limit`, `cursor`. At least `q` or one filter is required. Date-only `after`/`before` (`YYYY-MM-DD`) are interpreted in UTC (`before` inclusive of the whole day); RFC 3339 timestamps are inclusive in UTC. Validation errors return `400` (`invalid_search`, `invalid_kind`, `invalid_ext`, `invalid_size`, `invalid_date`, `invalid_sort`, `invalid_dir`, `invalid_query`). |
| GET `/recent` | Lists recently modified visible nodes and their parent paths. |
| GET `/starred` | Lists visible starred nodes and their parent paths. |
| GET `/archived` | Lists visible archived nodes and their parent paths. |
| GET `/hidden` | Lists hidden nodes and their parent paths. |
| GET `/trash` | Lists trashed roots, original paths and scheduled purge times. |
| POST `/trash/restore` | Restores `ids` to their original parent and returns `{nodes}`. Returns 409 `purging` once permanent deletion of an item has been queued or its retention has ended. |
| POST `/trash/delete`, `/trash/empty` | Queues permanent Telegram message deletion. Delete takes `ids`. |

Node listings use `{items,next_cursor,total}`. Follow the returned cursor
until it is null. During caption synchronization, file nodes report
`status:"caption_pending"`. A copy uses a new logical file ID but retains
the original Telegram document filename, as dictated by Telegram's copy
operation.

Every node includes `folder_size` (bytes) and `folder_size_at` (the RFC 3339
time of the last confirmation). Both are null for files, the virtual root,
and folders awaiting their first calculation. A computed empty folder has
`folder_size: 0`. Folder `size` remains zero.

The background job sums all descendant files, including hidden and archived
files and excluding trash. Trashed folders retain their last snapshot.
Changes may take until the next run to appear. Child listings with
`sort=size` use the cached total for folders (zero if missing), file size
for files, and node ID to break ties. The storage setting
`folder-size-minutes` defaults to 60 and accepts 0–10080. Zero disables
refreshes and retains existing values.

### Name conflicts

Send `POST /api/nodes/check-conflicts` with a session, `X-TGD-CSRF: 1` and
a JSON body such as `{"parent_id":"0","names":["report.pdf","notes.md"]}`.
Use a nonnegative decimal ID string (`"0"` for root) and 1–500 valid names.
Invalid IDs return `400 invalid_id`, invalid lists return `400 invalid_request`,
and a missing or inactive directory returns `404 not_found`.

A successful check returns HTTP 200 with one entry per matching active child.

```json
{"conflicts":[{"name":"report.pdf","id":"42","kind":"file","size":1234,"modified_at":"2026-12-01T00:00:00Z"}]}
```

No matches returns `{"conflicts":[]}`. The check is advisory. Upload, move
and copy recheck exact names under the tree lock, including reservations
held by unexpired uploads. The optional JSON field `conflict` applies to
each top-level item.

| Value | Behavior |
| --- | --- |
| Omitted, `""` or `"fail"` | Reject collisions with `409 name_conflict`. Moving an item to its current parent remains a no-op. |
| `"keep_both"` | Try numbered names through 1000, e.g. `report (1).pdf`, `.env (1)` or `folder (1)`. Excessive paths return `400 path_too_long`. |
| `"replace"` | Replace a different file with a file. Moving an item to its current parent remains a no-op. Directories and active reservations return `409 name_conflict`, as does copying a file onto itself. Publication queues permanent deletion of the old file. A pending upload or copy keeps the old file until publication. |
| `"skip"` | Move and copy only. Omit conflicting items from `nodes` and return their source IDs in `skipped`, e.g. `{"nodes":[],"skipped":["42"]}`. Empty `skipped` is omitted. |

Unsupported policies return `400 invalid_request` for move and copy or
`400 invalid_upload` for uploads.

### Node flags and visibility

Each node has three independent booleans, `is_starred`, `is_archived` and
`is_hidden`, all initially false. Both mutation endpoints require
`X-TGD-CSRF: 1`. Omitted fields keep their values. For example,
`PATCH /api/nodes/42` accepts `{"name":"notes.md","is_starred":true}`.
To unhide multiple items, send `{"ids":["42","43"],"is_hidden":false}`
to `POST /api/nodes/flags`. An empty patch or a batch without flags returns
`400 invalid_request`. A batch requires 1–500 distinct positive node IDs
(`400 invalid_selection` for the count, `400 invalid_id` for a bad or repeated
ID). A missing, trashed or other user's node returns `404 not_found` and
rolls back the entire change.

`GET /api/starred`, `GET /api/archived` and `GET /api/hidden` accept
`limit` and `cursor` and sort by modification time, then ID, newest first.
All three exclude trash. Archiving leaves items in their original folders.
Hiding removes the flagged node from folder listings, `has_subdirs`,
recent, starred, archived and default search results. Flags apply to each
node individually. Hiding does not change access permissions and affects
web/API listings only; WebDAV, S3 and ZIP always expose the full tree. The owner
can still use `GET /api/nodes/{id}` and access content directly. Copies start
unflagged; moves, trash/restore and editor saves preserve existing flags.

`GET /api/search` accepts `starred`, `archived` and `include_hidden` as
`true`, `false`, `1` or `0`. Invalid values return `400 invalid_query`.
A true `starred` or `archived` filter can replace `q`. Both together require
both flags. False leaves that filter off. `include_hidden=true` expands
another search to include hidden matches and cannot be used alone.

## Saving editor changes

Send the raw file body to `PUT /api/nodes/{id}/content` with the session
cookie and `X-TGD-CSRF: 1`. An empty body truncates the file. To prevent
stale edits, send the original `modified_at` as `X-TGD-Expected-Modified`
(RFC 3339 with optional nanoseconds). A different instant returns
`409 edit_conflict`. Invalid timestamps and directories return
`400 invalid_request`, invalid IDs return `400 invalid_id`, and missing,
trashed or other users' nodes return `404 not_found`.

A successful save returns `200 OK` with the node object directly. Use its
**new ID** and `modified_at` for subsequent requests. The parent, name,
MIME type and all three flags stay the same. Publication atomically replaces
the old node and queues permanent deletion of its Telegram messages. Both versions count
toward quota until cleanup. The body is buffered in memory and uses the
normal upload encryption and hash pipeline. Bodies over 2 MiB return
`413 payload_too_large`, insufficient quota returns `413 quota_exceeded`,
and a locked encryption key returns `423 key_locked`.

## File content and preview

`GET /api/nodes/{id}/content` sends `Content-Disposition: attachment` with
the file name by default. With `?inline=1`, it sends `inline` only for these
media types, ignoring MIME parameters when checking the allow-list.

| Category | Inline media types |
| --- | --- |
| Raster image | `image/jpeg`, `image/png`, `image/gif`, `image/webp`, `image/avif`, `image/bmp` |
| Video | `video/mp4`, `video/webm`, `video/quicktime`, `video/ogg`, `video/x-matroska` |
| Audio | `audio/mpeg`, `audio/mp4`, `audio/aac`, `audio/ogg`, `audio/wav`, `audio/flac`, `audio/opus` |
| Document | `application/pdf` |
| Text and data | `text/plain`, `text/markdown`, `text/csv`, `text/tab-separated-values`, `application/json` |
| Text track | `text/vtt` |

All other types, including HTML, XHTML, JavaScript, XML, SVG, and generic binary
data, are served as attachments. The `.html`, `.htm`, `.svg`, `.js`, and `.xml`
extensions also require attachment disposition regardless of the resolved media
type. `.srt` files served as `text/plain` remain attachments. Responses carry
`Content-Security-Policy: sandbox` and `X-Content-Type-Options: nosniff`.

When the stored MIME type is missing or `application/octet-stream`, the server
looks up the file extension case-insensitively in its built-in table.

| Files | Recognized extensions |
| --- | --- |
| Video | `.mp4`, `.m4v`, `.webm`, `.mov`, `.ogv`, `.mkv` |
| Raster image | `.jpg`, `.jpeg`, `.png`, `.gif`, `.webp`, `.avif`, `.bmp`, `.ico` |
| Audio | `.mp3`, `.m4a`, `.aac` as `audio/aac`, `.ogg`, `.oga`, `.wav`, `.flac`, `.opus` |
| PDF | `.pdf` as `application/pdf` |
| Plain text and code | `.txt`, `.log`, `.ini`, `.toml`, `.conf`, `.cfg`, `.yaml`, `.yml`, `.nfo`, `.sql`, `.sh`, `.bash`, `.py`, `.go`, `.ts`, `.tsx`, `.js`, `.jsx`, `.css`, `.rs`, `.c`, `.h`, `.cpp`, `.java`, `.kt` as `text/plain; charset=utf-8` |
| Markdown | `.md`, `.markdown` as `text/markdown; charset=utf-8` |
| Structured data | `.json` as `application/json; charset=utf-8`, `.csv` as `text/csv; charset=utf-8`, `.tsv` as `text/tab-separated-values; charset=utf-8` |
| Text track | `.vtt` as `text/vtt; charset=utf-8`, `.srt` as `text/plain; charset=utf-8` |
| SVG | `.svg` as `image/svg+xml` |

Unrecognized extensions fall back to `application/octet-stream`.

Full downloads and eligible byte ranges use the configured download prefetch.
Eligible ranges are open-ended or transfer more than one 1 MiB Telegram read
window. Small bounded probes and `HEAD` skip prefetch. `HEAD` returns
`Accept-Ranges: bytes`, `Content-Length`, `Content-Type`, and `ETag` without
reading file bytes. On files large enough to cover the requested bounds,
`Range: bytes=0-262143` and `Range: bytes=0-2097151` return `206 Partial Content`
with `Content-Range` and exactly 256 KiB and 2 MiB of file data, respectively.
Unsatisfiable ranges return `416`.

Content responses carry a strong `ETag`. Clients can revalidate using
`If-None-Match` and resume a matching representation using `If-Range`.
`Cache-Control: private, no-cache` (or `no-store` for encrypted files) ensures
session and vault-lock checks run on every reuse, and `Vary: Cookie` scopes
revalidation to the session cookie while `ETag` / `304 Not Modified` avoids
re-reading Telegram storage.
`X-Accel-Buffering: no` requests unbuffered delivery from proxies that honor it.

## ZIP inspection and entry downloads

Both endpoints require the owner's session and an active file. They read the
ZIP end records and central directory through the same seekable reader as
file downloads, including multipart and TGDE-encrypted files. Only the
selected entry is decompressed. Telegram reads use aligned windows of up to
1 MiB, so a small archive may fit in a single read.

`GET /api/nodes/{id}/archive` returns the first 10,000 entries in directory
order. Counts and byte totals include all entries, even when `truncated` is
true. Paths use forward slashes with no leading or trailing slash. The
`encrypted` flag describes ZIP entry encryption, independent of TGDE.
Compression methods are `store`, `deflate`, or `method_<number>`.

```json
{
  "format": "zip",
  "total_entries": 1,
  "truncated": false,
  "total_uncompressed": 1234,
  "total_compressed": 512,
  "entries": [
    {
      "index": 0, "path": "docs/readme.md", "name": "readme.md", "dir": false,
      "size": 1234, "compressed_size": 512, "modified_at": "2026-12-01T10:00:00Z",
      "method": "deflate", "encrypted": false
    }
  ]
}
```

`GET /api/nodes/{id}/archive/entry?index=0` streams a Store or Deflate entry.
The zero-based index takes precedence over `?path=docs%2Freadme.md` and can
select entries beyond the listing limit. A path selects the first exact
match for the normalized path. The default is an attachment with a sanitized
basename. `&inline=1` uses the file preview allow-list above with MIME type
inferred from the entry extension. Responses use `Cache-Control: private, no-store`,
`X-Content-Type-Options: nosniff` and `Content-Security-Policy: sandbox`.

| Status | Error and cause |
| --- | --- |
| 400 | `invalid_id` for an invalid node ID, `invalid_query` for a missing selector or non-integer index, `invalid_request` for a directory node or entry. |
| 404 | `not_found` for an inaccessible file, missing path or out-of-range index. |
| 422 | `invalid_archive` for an empty file, unreadable ZIP or unsupported entry compression method. |
| 422 | `encrypted_archive_entry` for a ZIP-encrypted entry. |
| 423 | `key_locked` when the TGDE master key is locked. |
| 503 | `storage_unavailable` when the required Telegram storage cannot be read. |

Read or checksum failures after streaming begins abort the response.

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

## Telegram imports

All routes require a session. Send `X-TGD-CSRF: 1` on POST. Only enabled
accounts owned by the caller can be selected. Keep Telegram chat IDs and
access hashes as signed decimal strings and use them with the same account.
Both listing endpoints default to 50 entries and accept limits from 1 to 100.

| Method and path | Input and result |
| --- | --- |
| GET `/api/imports/sources` | Returns `{"encryption_enabled":true,"vault_locked":false,"bots":[{"id":"1","label":"Drive","username":"drive_bot"}],"accounts":[{"id":"2","label":"Personal","username":"alice"}]}`. |
| GET `/api/imports/accounts/{id}/dialogs?limit=50` | User account only. Returns `{"dialogs":[{"chat_id":"123","access_hash":"456","kind":"saved","title":"Saved Messages","username":"alice"}]}`. The other kinds are `user`, `group` and `channel`. |
| GET `/api/imports/accounts/{id}/chats/{chatId}/files?access_hash=456&offset_id=0&limit=50` | User account only. Returns `{"files":[{"message_id":"101","chat_id":"123","access_hash":"456","filename":"doc.pdf","mime":"application/pdf","size":1024,"date":"2026-12-13T10:00:00Z"}]}`. For older files, pass the last message ID as the exclusive offset. |
| POST `/api/imports/bot` | Send `{"account_id":"1","target_parent_id":"0","encrypt":true}`. Returns HTTP 201 and a listening session. Forward files in a private message to the selected bot within five minutes. |
| POST `/api/imports/account` | Send `{"account_id":"2","chat_id":"123","access_hash":"456","chat_title":"Docs","target_parent_id":"0","encrypt":true,"files":[{"message_id":"101","filename":"doc.pdf","mime":"application/pdf","size":1024}]}`. Select 1–200 files from one chat. Returns HTTP 201 and a queued session. |
| GET `/api/imports` | Returns `{"sessions":[ImportSession]}` with the caller's 50 newest sessions first. |
| GET `/api/imports/{id}` | Refreshes a listening bot immediately and returns `{"session":ImportSession,"items":[ImportItem]}` in queue order. The server also polls every 15 seconds. |
| POST `/api/imports/{id}/cancel` | No body required. Returns the updated session. Only listening or queued sessions can be cancelled (otherwise HTTP 409). Queued items become skipped. An in-flight transfer can finish. |

Creation and cancellation return an `ImportSession` directly.

```json
{
  "id": "7", "mode": "account", "account_id": "2", "bot_username": "",
  "target_parent_id": "0", "target_path": "/", "encrypt": true,
  "source_chat_title": "Docs", "state": "queued", "expires_at": null,
  "last_error": "", "created_at": "2026-12-13T10:01:00Z",
  "updated_at": "2026-12-13T10:01:00Z",
  "counts": {"total": 1, "queued": 1, "running": 0, "completed": 0, "failed": 0}
}
```

Each `ImportItem` has the following fields. A completed item's `node_id` is a
decimal string while the file exists.

```json
{
  "id": "8", "session_id": "7", "source_message_id": "101",
  "filename": "doc.pdf", "mime": "application/pdf", "size": 1024,
  "state": "queued", "node_id": null, "error": ""
}
```

A bot session has an RFC 3339 `expires_at` and stays `listening` while the
window is open. The window accepts forwards from **any private sender**
to that bot. Use a dedicated bot. Incoming updates and bot file references are
buffered in memory (account-mode queued items survive restarts). Repeated polls deduplicate
by session, chat and message. An empty window becomes `expired`. Pending work
continues as `queued` or `running`. A session ends as `completed` if any file
succeeded, `failed` if all failed, or `cancelled` on cancellation. Skipped
items count toward `total` only. Unavailable destinations have an empty
`target_path`. Imports fail if the chosen directory disappears. If the worker
gives up on a session, the server resumes it after an hour, and after an hour
more each further time, up to a day.

Omitting `encrypt` uses the drive setting. Requesting encryption without
a configured vault returns HTTP 409. A locked key delays encrypted work.
The worker imports sequentially, applies quota checks and keeps both files
on name collisions. Encrypted files use the standard streaming TGDE upload
and BLAKE3 segment hashes. For plaintext, a single document can be copied
inside Telegram when the source is an eligible destination channel admin.
The copy retains Telegram's original filename. Its caption uses
`ph=unhashed` and omits the content hash because no file bytes are read.
Recovery computes the initial digest when reading this document. Other
files, including photos, use the normal streaming upload. The configured
caption policy applies in both modes.

## Uploads

1. Create an upload with `POST /uploads` and `parent_id`, `name`, `size`,
   `mtime`, and optionally `segment_hashes` and [`conflict`](#name-conflicts)
   (`"fail"`, `"replace"` or `"keep_both"`). Each hash is a hex BLAKE3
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
   `confirmed`, `upload_state`, `account`, and `node` if completed. A client
   that takes more than a minute to send 1 MiB gets a 408; time spent on
   Telegram does not count.
3. Resume through `GET /uploads/{id}`. The authoritative `confirmed`
   position reflects a contiguous stored prefix and may require resending
   a plaintext segment. An offset conflict includes
   `error.details.confirmed`. Replayed bytes must match the staged
   segment's digest. A completed part is acknowledged at its full size
   after Telegram returns the message ID.
4. Cancel with `DELETE /uploads/{id}`. A durable cleanup job removes
   documents from abandoned or cancelled uploads.

New byte-upload plans cap each Telegram document at 2,000 MiB of stored data,
including encryption overhead. Resumable uploads of 512 MiB or more are split on 8 MiB
segment boundaries into up to one part per upload-capable account (each
at least 256 MiB except the last), so the parts can upload in parallel;
WebDAV and S3 single-stream uploads keep the size-only split. The Premium path above that size has
yet to be validated. The upload buffer budget must be at least 26 MiB (one pipelined upload slot).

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
access permanently or belongs to another user after the upgrade, a part
within the validated stored size limit can restart on an account owned by
the uploader. The client receives the usual
`offset_mismatch` with `confirmed:0` if it tries the old offset.
Previously planned oversized parts can start on an eligible Premium
account or continue on their current Premium account. If that route is
lost, the part status reports
`error_code:"upload_replan_required"` and PUT returns HTTP 409 with
that code. Cancel the session and request a new part plan.

Telegram postings with an uncertain outcome are reconciled against channel
messages before a retry can publish another document. Reconciliation
uses an eligible bot owned by the channel owner and saves the next unread ID after each
batch. The scan uses an exact upper bound and checks back to the
recorded send floor, or to the start of the channel for older sessions.
If a scan cannot establish the outcome, the send stays pending. PUT
can return HTTP 503 with `upload_outcome_pending` while reconciliation
is in progress. Cleanup retains unresolved posts and proceeds with other
parts and sessions. A channel creation with an uncertain outcome is held
until the drive user or an administrator checks Telegram and registers the channel ID.

## Channel capacity and account admission

Each new upload or server-side copy reserves a document slot on an active
channel before posting. Each channel's limit includes its prior document
posts and current reservations. New placements rotate among eligible
channels. With an available Premium channel creator, maintenance keeps
two usable channels per user and provisions replacements when capacity
runs out. Bot-only users register their own Telegram channels.
Existing reservations can finish on a channel taken out of rotation.

Account management responses include `max_concurrent_parts`. Change it with
`PATCH /me/accounts/{id}` or `PATCH /admin/accounts/{id}`, using an integer from 1 to 8. It defaults to 2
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
stored part hashes and imports unknown users disabled. Use
`telegramdrive admin link-user` to give a recovered user to a Kratos identity
and enable it. Register Telegram
credentials and reconnect each recovered channel to restore access. Empty
folders and zero-byte files require a database backup.

`telegramdrive admin link-user USER IDENTITY_ID -c config.yaml` lets a Kratos
identity sign in as an existing drive user and enables that user. If the
identity used another user before, that user keeps its data and is named in
the output.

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
| POST `/api/auth/app-passwords` | Takes `label` and needs a sign-in at most 15 minutes old, otherwise 403 `reauthentication_required`. Returns 201 with `{id,label,created_at,password}`. |
| DELETE `/api/auth/app-passwords/{id}` | Revokes the caller's credential. Returns 204, or 404 for an unknown ID or one belonging to another user. |

Save the generated password when created. The DB stores only its digest.
Each user can have up to 32 active credentials. Disabling the account revokes
its application passwords; changing the Kratos password does not. Revocation takes effect for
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

These JSON routes require the browser session cookie and the usual CSRF header
for writes. S3 requests use SigV4 with the separate credential.

| Method and path | Input and result |
| --- | --- |
| GET `/api/auth/s3-credentials` | Lists the caller's credentials as `{items:[{id,label,created_at}]}`. |
| POST `/api/auth/s3-credentials` | Takes `label` and needs a sign-in at most 15 minutes old, otherwise 403 `reauthentication_required`. Returns 201 with `{id,label,created_at,secret_access_key}`. Copy the secret from this response. |
| DELETE `/api/auth/s3-credentials/{id}` | Revokes the caller's credential. Returns 204, or 404 if the credential is unknown or belongs to another user. |

Use `id` as the access key ID. Each user can have up to 32 S3 credentials.
Disabling the account revokes its S3 credentials; changing the Kratos password
does not. Requests already authenticated can finish. Signing secrets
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
`rclone copyto ./file.bin tgd-s3:drive/folder/file.bin`. Single PUTs below
`upload_cutoff` stream without staging. Multipart parts are staged, so keep
concurrent multipart transfers near two to avoid staging throttles. For large files, choose a chunk size that keeps the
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
  Copying an object onto itself with `x-amz-metadata-directive: REPLACE` sets
  its modification time and content type; without the directive it is an
  `InvalidRequest`.
- The server accepts header and query SigV4, including
  `UNSIGNED-PAYLOAD` for S3 clients that rely on TLS. It verifies declared
  SHA-256, Content-MD5, and supported S3 checksum headers before committing
  changes. Supported additional algorithms are CRC32, CRC32C, CRC64NVME,
  SHA-1, and SHA-256. `x-amz-checksum-algorithm` on a non-empty PUT returns that
  checksum. AWS streaming signatures and trailer checksums,
  versioning, ACLs, object tagging, and UploadPartCopy are outside this
  endpoint's scope.
- A known-length PUT streams to Telegram without the spool. No part is
  posted until the body reaches EOF and its signed SHA-256, Content-MD5, and
  checksum headers verify; a failed request is cancelled and leaves no
  object (and removes parent prefixes it created that are still empty).
- Unknown-length PUT and multipart require
  `spool.enabled: true` and an existing writable `spool.dir`. S3 and
  WebDAV share the aggregate `spool.max-bytes` limit (5 GiB by default),
  a 256 MiB free-space floor, and two concurrent staging slots. Temporary
  files are unlinked immediately and encrypted with per-file ephemeral keys.
  The server admits up to 16 concurrent S3 requests per process. A transfer
  has no total time limit, but a client that takes more than a minute to send
  or receive 1 MiB is disconnected; a stalled upload gets a 408
  `RequestTimeout`. Time the server spends on Telegram does not count. A
  request that makes no progress for an hour is cancelled. Control
  XML is capped at 1 MiB. A full spool returns 507 and temporary concurrency
  or multipart metadata exhaustion returns 503.
- Multipart supports initiation, upload and replacement of parts, paginated
  part listing, completion, and abort. Part numbers range from 1 to 10,000
  with at most 256 retained parts and 32 open multipart uploads across the
  process, of which one user can hold 192 parts and 8 uploads. An object can
  therefore have at most 192 parts: with `chunk_size = 16Mi` that is 3 GiB. Parts are at most 5 GiB, and all completed parts except the last
  must be at least 5 MiB. The total staged object must fit the shared spool.
  Replacing a part needs room for the new part while the old one remains
  available. Completion verifies the ordered part list and ETags before
  sending to Telegram. A completion still running after 15 seconds commits a
  `200` response with the XML declaration and sends a space every 15
  seconds so clients do not time out; a failure after that point is returned
  as an `<Error>` document in the body, as S3 does. The existing object remains readable until the
  replacement publishes. Verified objects use the drive's normal encryption,
  captions, and upload checkpoints.
- Incomplete multipart uploads expire 24 hours after initiation and are
  swept every minute. Abort, successful completion, shutdown, and process
  restart release staged parts. After restart, clients start a new multipart
  upload. An upload ID stops working after completion, abort, expiry, or
  restart. Route all requests for an upload to the same process.

### Telegram proxy

Administrators can use `GET /api/admin/telegram/proxy` and
`PUT /api/admin/telegram/proxy`. PUT requires `X-TGD-CSRF: 1`. Both return
the active configuration with credentials represented by presence flags.

```json
{"type":"none","host":"","port":0,"username":"","has_password":false,"has_secret":false,"locked":false,"source":null}
```

PUT requires a `type`. Use `none` to remove the proxy and its credentials.
Both `socks5` and `mtproxy` require a bare `host` and a numeric `port` from 1
through 65535. SOCKS5 accepts optional `username` and `password`. MTProxy
requires a hex `secret` of 16 bytes, 16 bytes prefixed by `dd`, or 16 or
more bytes prefixed by `ee`. Empty or omitted credentials retain the current
password or secret. Set `clear_password` or `clear_secret` to discard it.
Switching types drops unused credentials. Invalid combinations return
400 `invalid_setting`.

Any YAML `telegram.proxy` field or corresponding
`TELEGRAMDRIVE_TELEGRAM_PROXY_*` environment variable locks the whole
setting (source `file` or `env`, PUT returns 409 `locked_setting`).
Runtime changes are stored as JSON including credentials in the database.
Protect database backups accordingly. Changes retire pooled clients and
can interrupt active transfers. Saving does not test connectivity.

## Background archives

All endpoints require a session. Mutations require `X-TGD-CSRF: 1`.
IDs are strings. The root parent ID is `"0"`. Passwords are optional,
sent in JSON only, and never included in job history.

| Method and path | Request and response |
| --- | --- |
| POST /api/archive/inspect | Send `{"node_id":"42","password":"…"}`. Returns 200 with the listing summary below. |
| POST /api/archive/extract | Same input. Returns 202 with `{"job":ArchiveJob}`. Creates a new sibling folder, adding a numeric suffix (` (1)`, ` (2)`, as elsewhere) on conflict. Returns 429 `archive_queue_full` when the caller already has 5 queued or running jobs. |
| POST /api/archive/compress | Send `{"ids":["42","43"],"parent_id":"0","name":"photos.zip"}`. Select 1–500 nodes. Returns 202 with `{"job":ArchiveJob}`. The server appends .zip if needed. |
| GET /api/archive/jobs | Returns 200 with `{"jobs":[ArchiveJob]}`, newest 50 for the caller. |
| GET /api/archive/jobs/{id} | Returns 200 with ArchiveJob. |
| POST /api/archive/jobs/{id}/cancel | Returns 200 with `{"job":ArchiveJob}`. Cancellation is asynchronous and idempotent. |
| DELETE /api/archive/jobs/{id} | Deletes finished history with 204. Active jobs return 409 `job_active`. |

Example inspection response

```json
{"format":"zip","volumes":[{"id":"42","name":"photos.zip","size":123}],"encrypted":false,"needs_password":false,"entry_count":1,"dir_count":0,"total_uncompressed":5,"limits":{"max_entries":10000,"max_total_bytes":53687091200,"max_disk_bytes":10737418240,"max_memory_bytes":1073741824}}
```

Supported inputs include ZIP/ZIP64, RAR4/5 and 7z, including sibling
`.partN.rar`, `.rar` plus `.r00`, `.7z.001` and byte-split `.zip.001`.
Spanned .z01 ZIPs are unsupported. Encrypted headers can hide counts until a
password is supplied. Example ArchiveJob

```json
{"id":"abc","kind":"extract","state":"queued","source_name":"photos.zip","target_id":null,"target_name":null,"parent_id":"0","entries_done":0,"entries_total":null,"entries_skipped":0,"bytes_done":0,"bytes_total":null,"error":null,"created_at":"2026-12-19T12:00:00Z","updated_at":"2026-12-19T12:00:00Z","finished_at":null}
```

Kinds are `extract` and `compress`. States are `queued`, `running`,
`succeeded`, `failed` and `canceled`. Errors use `{"error":{"code":"…","message":"…"}}`.
Missing resources return 404, locked keys 423 and storage outages 503.
Format and limit errors return 422 or appear on the job as `invalid_archive`,
`unsupported_archive`, `missing_volume`, `wrong_password`, `too_many_entries`,
`archive_too_large`, `ratio_exceeded`, `entry_too_large`, `memory_limit` or
`disk_limit`. Jobs can also report `quota_exceeded`, `key_locked`,
`storage_unavailable`, `interrupted` or `canceled`.
