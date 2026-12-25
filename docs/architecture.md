# TelegramDrive — Architecture & Design

## 1. Intent

TelegramDrive is a self-hosted cloud drive that stores file content in Telegram channels while keeping the full server, web UI, WebDAV endpoint, and S3-compatible endpoint in a single static Go binary.

Key design goals compared to existing Telegram-backed drives:

| Challenge | Design Approach |
|---|---|
| Large files (> 2,000 MiB) | Account router: split into ≤ 2,000 MiB bot parts by default, with Premium session support planned for 2,000–4,000 MiB parts (`8000 × 512 KiB`) once validated |
| Upload throughput | Parallel Telegram parts, parallel 512 KiB pieces per part, multiple accounts rotated concurrently |
| Disk exhaustion on pending uploads | Zero disk spool by default with backpressure from Telegram to the client; optional bounded spool with hard quota + free-space floor for non-seekable S3/WebDAV writes |
| Authentication decoupled from Telegram | Ory Kratos (bundled or central) owns accounts and browser sessions; Telegram accounts are connected once by an administrator |
| Orphaned channel messages | Durable trash retention and abandoned-upload cleanup jobs delete Telegram messages |
| Database loss | Every Telegram document is self-describing (caption + encrypted header); `telegramdrive recover` rebuilds the SQLite index from Telegram channels alone |

## 2. Goals & Anti-Goals

Core capabilities:
- Embedded React Web UI file explorer (upload files & folders, drag & drop, download, mkdir, rename, move, copy, trash/restore, search, list/grid views, context menu, multi-select, keyboard shortcuts, EN/TR i18n).
- WebDAV (`/webdav/`) and path-style S3 (`/s3`) endpoints served by the same binary, compatible with `rclone`.
- Hybrid Telegram account pool: bots plus Premium user sessions.
- Optional at-rest seekable encryption (`XChaCha20-Poly1305`, 64 KiB blocks), master key wrapped from a setup passphrase.
- DB-independent recovery from Telegram alone (`telegramdrive recover`).
- SQLite (default, pure-Go WAL) and PostgreSQL (optional).
- Durable, resumable job queue for all Telegram side effects.
- Optional Linux on-disk download window cache (`download-cache.max-bytes`).
- Multi-user with two roles (`admin`, `user`), invite links, per-user quotas, and Ory Kratos sign-in (passkeys, passwords, TOTP, recovery codes).

Anti-goals (invariants the system must never violate):
- Pending uploads must never fill the host disk.
- A server restart, network drop, or `FLOOD_WAIT` must not lose or half-apply an operation.
- Losing the database must not mean losing stored files (given the passphrase and channel access).
- A non-Premium user session must never be routed for uploads.
- Tests must guard real behavior or regression modes — never filler tests written only to turn green.

## 3. Constraints

- **Resource envelope:** Designed for single-node VPS / homelab deployments (512 MiB container memory limit by default, 256 MiB upload buffer budget, optional 5 GiB bounded spool).
- **Telegram limits:** Upload piece size 512 KiB; 4,000 pieces (2,000 MiB) standard, 8,000 pieces (4,000 MiB) Premium. Bots cannot be Premium, cannot list dialogs, and cannot create channels, but can read channel messages by ID (`channels.getMessages`) when added as channel admins. Captions are capped at 1,024 characters.
- **Single-process ownership:** One server process owns a database instance.

## 4. Architecture

```text
browser / WebDAV / S3 ──▶  telegramdrive (Go, single binary)
                           ├─ api        (HTTP routes, Kratos sessions, CSRF)
                           ├─ kratos     (whoami client, short session cache)
                           ├─ webui      (go:embed React SPA)
                           ├─ webdav     (/webdav/ Basic auth w/ app passwords)
                           ├─ s3         (/s3 path-style SigV4)
                           ├─ fileops    (tree, rename/move/copy/trash)
                           ├─ upload     (resumable sessions → Telegram streams)
                           ├─ download   (range reads, decrypt, prefetch, disk cache)
                           ├─ jobs       (durable queue + workers)
                           ├─ tg         (Storage interface; gotd impl + fake impl)
                           ├─ accounts   (pool, router, quotas, rate limits)
                           ├─ crypto     (keys, seekable AEAD format)
                           ├─ caption    (encode/parse Telegram captions)
                           └─ db         (SQLite | PostgreSQL)
```

Package layout: `cmd/telegramdrive` (`serve`, `recover`, `admin`, `healthcheck`), `internal/...`, and `web/` (Vite + React + TypeScript, embedded via `web/embed.go`).

`tg.Storage` is the seam for all Telegram operations. A `fake` backend (in-memory or local directory with configurable latency and injectable failures such as `FLOOD_WAIT` and dropped connections) powers offline tests and local UI development (`telegram.backend: fake`) without real Telegram credentials.

## 5. Data Model (SQLite & PostgreSQL)

Portable SQL only (`RETURNING`, `ON CONFLICT`), with dialect-specific migrations in `internal/db/migrations/sqlite` and `internal/db/migrations/postgres` managed by `goose`. SQLite uses pure-Go `modernc.org/sqlite` in WAL mode with `busy_timeout` and a single connection for all requests and jobs, so one slow statement holds up everything; only the backup copy opens its own. SQLite has no planner statistics here: recursive tree queries put the recursive table first with `CROSS JOIN` (see `subtree` in `internal/api/move.go`). PostgreSQL uses `pgx`.

Core tables:
- `users` (tied to a Kratos identity by `kratos_id`), `user_oidc_identities` (read-only, matches accounts from the former OIDC sign-in), `application_passwords`, `s3_credentials`, `invites`
- `settings` — runtime-editable settings; YAML/env values override and show as locked
- `accounts`, `account_usage` — bot tokens / encrypted user sessions, quotas, RPS, pause state
- `channels`, `account_channels` — per-user storage channels and per-account MTProto access hashes
- `nodes`, `file_parts` — virtual filesystem tree and ordered Telegram message parts
- `upload_sessions`, `upload_parts`, `s3_multipart_uploads`, `s3_multipart_parts` — resumable transfer checkpoints
- `jobs` — durable DB-backed background job queue

## 6. On-Telegram Format (Backward-Compatible Contract)

### 6.1 Message file names
`<uid>.p<NN>` (e.g. `7f3a9ce1d2...e1.p01`), where `uid` is the 128-bit node UID.

### 6.2 Captions (plain or encrypted)
```text
/Movies/Example.2024.2160p.mkv
#tgd1 u=alice id=7f3a… part=1/30 off=0 size=62597101568 mt=1764670000 ph=<part hash> ch=<content hash> enc=1
```
- Line 1: full virtual path. Line 2: versioned machine line (`#tgd1`).
- In plain-caption mode, `ch` is omitted for encrypted files so plaintext identity is not leaked in captions.
- Optional `f=` lists file flags in the order `s` (starred), `a` (archived), `h` (hidden). No flags means no field. Recovery takes flags and path from the latest part caption. Directory flags only exist in the database.
- Optional `ed=<unix seconds>` is written last in plain captions that were edited after the upload (rename, move, flags, restore, caption mode change). It only makes the text differ, because Telegram ignores an edit that changes nothing and keeps the old edit date; readers ignore it. Encrypted captions differ through their nonce and never carry it, so it takes nothing from the path budget.
- Encrypted caption mode seals line 1 + line 2 with the master key as `#tgd1e <base64>`.
- New paths allow 407 UTF-8 bytes, reserving room for all three flags in encrypted mode. Legacy paths up to 413 bytes remain readable. Sync checks the actual encrypted length before publishing.
- Zero-byte files and empty folders have no Telegram message; they live in the database (requiring DB backups to preserve).

### 6.3 Caption sync
Renames, moves, file flag changes and restores from the trash bump `caption_rev` atomically in SQL. A coalescing background worker edits Telegram captions where `caption_rev_applied < nodes.caption_rev`, keeping renames restart-safe. Files in the trash are not edited: their caption keeps the old path until they are restored.

### 6.4 Content hash, part hash & routing
- **Content hash (`ch`):** BLAKE3 over the concatenated BLAKE3 digests of consecutive 8 MiB plaintext segments (computable in parallel in the browser WASM worker and on the server).
- **Part hash (`ph`):** BLAKE3 over the concatenated BLAKE3 digests of the *stored* bytes of each 8 MiB plaintext segment in that part (including the 93-byte `TGDE` header on part 1 when encrypted).
- **Part sizing:** 8 MiB-aligned in plaintext. Encrypted parts are sized so stored bytes stay within the Telegram document cap (currently capped at ≤ 2,000 MiB for new uploads until live Premium 4 GB validation is completed). Non-Premium user sessions are rejected at registration and never routed.

### 6.5 Seekable encryption (`TGDE`)
- Setup passphrase → Argon2id(salt) → KEK wraps a random 32-byte master key.
- The wrapped master key, salt, and KDF parameters are published as a pinned vault message in each storage channel (`#tgdvault1 <base64>`), and the wrapped key is also in the database. By default the raw key lives in `<data-dir>/master.key` (`0600`) as well, so the server starts unattended. With `crypto.require-unlock: true` it is kept in memory only, and an administrator enters the passphrase after each restart.
- Per file: random 32-byte DEK and 16-byte nonce prefix stored in a 93-byte `TGDE` header at the start of part 1 (wrapped DEK with `XChaCha20-Poly1305` under the master key).
- Body: 64 KiB plaintext blocks sealed independently with `XChaCha20-Poly1305`, nonce = `prefix || uint64(block_index)`, AAD flagging the final block to detect truncation. Block `i` lives at `header + i * (65536 + 16)` for O(1) random seek.

### 6.6 Recovery
`telegramdrive recover --db <new> --channel <id>... --bot-token|--session ... [--passphrase]` scans messages by ID range (bots probe the top message ID via `channels.getMessages`), parses/decrypts captions, verifies part hashes, and rebuilds each user's tree (importing unknown users disabled).

- **Which version wins:** files are imported by the time their caption was last written (Telegram edit date, or post date), newest first. Uploading, renaming and restoring all write the caption, so the live file at a path is newer than versions of it in the trash. Dates have a resolution of one second; ties go to the higher message ID within a channel. If the newest version fails verification, the next older one is recovered.
- **Superseded files:** an older file whose path (or a folder in it) belongs to an already recovered file is not downloaded or imported. The command reports these separately from invalid entries and leaves their messages alone.
- **Trash:** captions do not record deletion, so a trashed file whose path is free comes back as a live file.
- **Repeated messages:** when several messages carry the same file ID and part (for example a forward inside the channel), the newest caption counts, dated by the earliest message with that text. The other messages are used only if that message fails verification.
- **Limits:** a rename, move or restore that caption sync has not published yet is unknown to recovery. If the original message was deleted and only a forwarded copy remains, the copy's post date counts.

## 7. Upload, Download, Jobs & Auth

- **Uploads:** `POST /api/uploads` checks global deduplication via 8 MiB segment digests (proof of possession); otherwise returns a part plan for chunked `PUT /api/uploads/{id}/parts/{no}?offset=` streaming directly into Telegram 512 KiB `upload.saveBigFilePart` pieces with backpressure and DB-checkpointed resume. S3 and unknown-length WebDAV PUTs share the optional bounded spool (`spool.enabled: true`, 5 GiB default cap, 256 MiB free-space floor, 2 concurrent slots, immediately unlinked & ephemerally encrypted temp files). A file that is complete on disk (S3 multipart, unknown-length PUT, archive jobs) and at least 512 MiB is split over the bots like a browser upload; its parts are sent at the same time while at most half of the upload slots are in use and nobody else waits for one. New parts go to the least busy account of the preferred kind.
- **Downloads:** `GET /api/nodes/{id}/content` (Range-capable), streaming ZIP (`GET /api/zip`), WebDAV `GET`, and S3 `GET` map plaintext byte ranges to aligned 1 MiB Telegram `upload.getFile` fetches with parallel prefetch (4 windows by default) and an optional Linux LRU disk cache (`download-cache`). Reads use the first bot of the channel and spill over to the next one once it has 4 in progress; user sessions are only a fallback.
- **Jobs:** Single DB-backed queue (`FOR UPDATE SKIP LOCKED` on PostgreSQL; immediate transactions on SQLite) with leases, heartbeats, exponential backoff, `FLOOD_WAIT`-aware `run_at`, and `dedupe_key` coalescing.
- **Auth:** Ory Kratos is the only identity and browser-session system.
  - The login page runs the Kratos browser flows as JSON, either on a central Kratos (CORS) or under `/_auth/`, where the server forwards an allowlist of self-service calls to the bundled Kratos. Registration is not on that list: accounts come from invitation links.
  - Every protected request sends its cookie to `/sessions/whoami`. Only an active session counts. Answers are cached for 20 seconds under the SHA-256 of the cookie, and logout drops the entry at once.
  - An identity seen for the first time takes over the user it had before Kratos, in one transaction: by `metadata_public.legacy_casdoor_id`, then by verified email. Otherwise it gets a new user. `telegramdrive admin link-user` covers everything else.
  - The role follows the identity on every request and fails closed (`ADMIN_ROLE_NAME`, `ADMIN_EMAILS`).
  - Mutations need `X-TGD-CSRF: 1` and a same-origin `Origin`. WebDAV (application passwords), S3 (SigV4) and signed links keep their own credentials.

For the full HTTP, WebDAV, and S3 contract see [docs/api/http-api.md](api/http-api.md). For measured Telegram throughput and rate limits see [docs/telegram-limits.md](telegram-limits.md).

## Archive jobs

The authenticated archive endpoints persist only a public job snapshot and
its owner. Requests and passwords stay in process memory. A single process-wide
slot serializes extraction and compression. Startup marks unfinished jobs as
interrupted. Failed or canceled extraction moves its output tree to trash.
Each running job refreshes `updated_at` at least every 30 seconds, including
while queued or uploading. At boot and then every minute, unfinished jobs whose
snapshot is older than a 3 minute grace window are marked interrupted and their
partial output is trashed, so a second instance sharing the database never
reclaims a live job. Each user may have 5 queued or running jobs (HTTP 429
`archive_queue_full`); a global backstop of 128 remains.

Volume discovery is owner- and parent-scoped. Bot-backed seekable downloads
meter storage reads. ZIP and 7z use concatenated byte ranges, while RAR opens
named volumes. The format layer checks paths, counts, declared sizes, decoder
memory and actual output as it streams. A job may contain up to 10,000 files
and 10,000 directories, 50 GiB unpacked and a ratio of 200 above the 1 MiB
threshold. Links and special files are skipped. The 7z codec registration
avoids a global password cache and checks dictionaries before allocation.

The default 1 GiB memory budget includes decoder admission and a watchdog
sampling Go heap object bytes through runtime/metrics every 250 ms.
At admission the decoder budget is the smaller of the configured budget and the
headroom below the runtime memory limit (`GOMEMLIMIT`, when set) minus the
current heap and a 128 MiB margin; an archive whose estimated decoder memory
exceeds it fails with `memory_limit`. The watchdog cancels a job with
`memory_limit` when heap growth since the job started exceeds the budget or
the total heap exceeds 90% of the runtime memory limit, so a warm heap cannot
lift the effective ceiling above the limit. This is a process-wide estimate:
other traffic can trigger cancellation and an allocation can occur between
samples. The container memory limit remains the hard ceiling.

Each extracted file or the entire new ZIP is staged under
`<data-dir>/archive-spool` with an ephemeral key and immediate unlink. This
independent 10 GiB budget preserves 256 MiB of free space even when the
S3/WebDAV spool is disabled. Known-size uploads reuse the normal quota,
encryption and Telegram part pipeline. A transient upload failure retries
from the encrypted file with backoff.
