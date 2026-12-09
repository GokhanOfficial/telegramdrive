# Measured Telegram Limits & Transfer Defaults

Measured on 2026-12-03 against live Telegram MTProto with the `gotd` backend (`internal/tg/gotd`) in a private test channel using `cmd/tgspike` (seeded ChaCha8 PRNG data, piece by piece; every created message deleted at the end of each experiment).

The runner set `FloodWaitAbsorb` to 1 ns so every `FLOOD_WAIT` was observed and recorded; waits up to 120 s were waited out and retried, and longer waits stopped the experiment. Accounts tested: one bot (channel administrator) and one non-Premium user session.

## Baseline Findings

- Bots accept `AccessHash: 0` for channels they administer (`channels.getChannels` and sends work with `InputChannel{ChannelID, AccessHash: 0}`); no hash learned from updates is needed. User sessions resolve the access hash via `messages.getDialogs`.
- Telegram ignores a re-sent piece once both pieces of its 1 MiB pair `(2k, 2k+1)` are saved, so re-sent pieces must be byte-identical (deterministic re-encryption).
- Non-Premium accounts (bots and non-Premium users) receive `FILE_PARTS_INVALID` from `upload.saveBigFilePart` for totals above 4,000 pieces (2,000 MiB).
- Pinning a message posts a service message in the channel that must also be deleted during cleanup.

## Caption Edits (`edit-caption`)

A 4 KiB document per account followed by 5 consecutive caption edits (`messages.editMessage`):

| Account | Edit | Latency | Result |
|---|---:|---:|---|
| bot | 1 | 96 ms | ok |
| bot | 2 | 88 ms | ok |
| bot | 3 | 111 ms | ok |
| bot | 4 | 83 ms | ok |
| bot | 5 | 5.651 s | ok (`FLOOD_WAIT_5` absorbed) |
| user | 1–5 | 74–85 ms | ok |

Both accounts can edit document captions repeatedly. The bot's 5th edit received `FLOOD_WAIT_5`, indicating bot edits likely share the same posting budget as sends.

## Cross-Account Deduplication Copy (`copy`)

A 64 KiB document uploaded by each account, copied by the other account (`channels.getMessages` + `messages.sendMedia` with `inputMediaDocument`), read back, then read again after deleting the source message:

| Copier | Source Uploaded By | Copy | Read Copy | Read After Source Deleted |
|---|---|---|---|---|
| bot | user | ok | ok, bytes match | ok, bytes match |
| user | bot | ok | ok, bytes match | ok, bytes match |

Cross-account `sendMedia` deduplication copies work in both directions without needing `forwardMessages` or server-side re-upload.

## Small-File Posting Rate (`small-files`)

60 one-piece documents (4 KiB) per account, sent back to back (`upload.saveBigFilePart` + `messages.sendMedia`):

| Account | Sent | Elapsed | Messages/min | `FLOOD_WAIT`s (s) | Latency p50 / p90 / max |
|---|---:|---:|---:|---|---|
| bot | 60 | 2m59.4s | 20.1 | 3, 4, 40, 4, 4, 4, 43, 4, 4, 4, 42, 4 | 209 ms / 4.82 s / 43.85 s |
| user | 60 | 12.1s | 298.5 | none | 194 ms / 239 ms / 359 ms |

The bot was throttled to **~20 messages/min** in one channel, matching Telegram's documented bot rate limit.

## Upload & Download Throughput (`throughput`)

128 MiB (256 × 512 KiB pieces) per configuration with `N` concurrent `upload.saveBigFilePart` senders, followed by full-file reads in 1 MiB windows (`upload.getFile`) with `P` parallel reads:

| Account | Operation | Concurrency | Time | MiB/s | `FLOOD_WAIT`s | Result |
|---|---|---:|---:|---:|---:|---|
| bot | upload | 1 | 49.0 s | 2.61 | 0 | ok |
| bot | upload | 4 | 29.6 s | 4.32 | 0 | ok |
| bot | upload | 8 | 29.7 s | 4.30 | 0 | ok |
| bot | upload | 16 | 29.6 s | 4.33 | 0 | ok |
| user | upload | 1 | 25.3 s | 5.06 | 0 | ok |
| user | upload | 4 | 10.5 s | 12.19 | 0 | ok |
| user | upload | 8 | 7.3 s | 17.47 | 0 | ok |
| user | upload | 16 | 6.4 s | 20.14 | 4 (`1s`) | ok |
| bot | read own | 1 | 17.5 s | 7.33 | 0 | ok |
| bot | read own | 4 | 5.2 s | 24.81 | 0 | ok |
| bot | read own | 8 | 10.5 s | 12.25 | 23 (`1–3s`) | ok |
| user | read own | 1 | 13.9 s | 9.19 | 0 | ok |
| user | read own | 4 | 8.7 s | 14.65 | 1 (`1s`) | ok |
| user | read own | 8 | 8.4 s | 15.33 | 23 (`1–3s`) | ok |
| bot | read user's | 8 | 7.5 s | 17.09 | 15 (`1–3s`) | ok |

## Partial Upload Retention (`partial-retention`)

10 MiB upload (20 pieces): pieces 0–9 saved, 15-minute idle wait (exceeding `IdleTimeout` of 10 min), then pieces 10–19 saved, committed, and read back byte-identical for both bot and user accounts. Partial uploads survive at least 15 minutes and connection idle resets.

## History / Bulk Message Reads

Listing ~380 message IDs via `channels.getMessages` (batches of 100) using a user session immediately triggered repeated `FLOOD_WAIT_31` responses, whereas a bot read the same range without throttling. Reconciliation and recovery scans therefore prefer bots and scan bounded ID ranges.

## Resulting Defaults in TelegramDrive

1. **Per-document cap:** New upload plans cap each Telegram document at ≤ 2,000 MiB until live Premium 4,000 MiB (8,000-piece) uploads and cross-account bot reads of > 2,000 MiB documents are validated.
2. **Concurrency defaults:** `MaxConcurrentPiecesBot = 4` (bot upload throughput plateaus at 4), `MaxConcurrentPiecesUser = 8`, `MaxConcurrentReads = 4` (bot achieved 24.8 MiB/s with zero `FLOOD_WAIT`; 8 parallel reads degraded due to `FLOOD_WAIT_1..3`).
3. **`FloodWaitAbsorb = 5s`:** Absorbs transient 1–3 s transfer waits in-band while surfacing 30–43 s send/edit/history waits to the durable job queue as `tg.FloodWait`.
4. **Channel rotation:** Multiple active channels per user (default 2) and multiple bots help amortize the ~20 messages/min small-file posting budget.
5. **Bot-first reads & recovery:** Bulk scans, reconciliation, and recovery default to bots rather than user sessions.
