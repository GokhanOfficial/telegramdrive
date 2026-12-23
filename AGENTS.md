# TelegramDrive

Self-hosted cloud drive backed by Telegram channels (Go single binary + embedded React SPA).

## Architecture & boundaries
- Layout: `cmd/telegramdrive` (`serve`, `recover`, `admin`, `healthcheck`), `internal/*`, `web/` (embedded via `go:embed`).
- All Telegram operations go through the `tg.Storage` interface (`fake` backend for offline tests).
- Ory Kratos is the only identity and browser-session system (`internal/kratos`, `internal/api/identity.go`): the server asks `/sessions/whoami` and never stores passwords or sessions. WebDAV, S3 and signed links keep their own credentials. The bundled Kratos lives in `deploy/kratos`; test it with `scripts/test-kratos.sh`.
- Default database is SQLite; PostgreSQL is optional. Migrations live in `internal/db/migrations/{sqlite,postgres}` and are **append-only** after first release.
- Language: code, comments, and repo docs are in English; UI supports EN + TR.
- Container images are built by GitHub Actions (`.github/workflows/docker.yml`) and published to GHCR; do not add a `build:` section to `deploy/docker-compose.yml`.

## Hard invariants (do not break)
- **On-Telegram compatibility:** `<uid>.p<NN>` filenames, `#tgd1`/`#tgd1e` captions, `#tgdvault1` vault records, `TGDE` seekable XChaCha20-Poly1305 headers (64 KiB blocks), and 8 MiB BLAKE3 segment hashes must stay backward-compatible.
- **Account & quota safety:** Never assign a non-Premium user session to uploads; new document plans are capped at ≤2,000 MiB until live Premium 4 GB is verified; bulk reads and recovery run through bots, never a user session.
- **Live Telegram test safety:** Never invoke logout, reset, or account-settings APIs on real user sessions; live tests must target only a dedicated test channel and delete only messages they created.
- **Zero-spool default:** Uploads stream without disk spool by default. When spool is enabled (S3/unknown-size WebDAV), S3 + WebDAV share a hard 5 GiB cap, 256 MiB free-space floor, and 2 slots, with immediate unlink + ephemeral encryption. Archive extract and compress jobs have a separate encrypted spool (10 GiB default, 256 MiB free-space floor, immediate unlink and ephemeral keys).
- **Security & config:** JSON mutations require `X-TGD-CSRF: 1`. Unknown or empty `TELEGRAMDRIVE_*` env vars fail fast on boot (compose uses `TD_*` vars; sign-in uses the unprefixed `KRATOS_*`, `PORTAL_SETTINGS_URL` and `ADMIN_*`). Container `/data` must be owned by `65532:65532` (distroless nonroot, `read_only: true`, `cap_drop: ALL`).
- **Identity:** Admin rights fail closed: only `metadata_public.role == ADMIN_ROLE_NAME` or a verified `ADMIN_EMAILS` address. Users are tied to an identity by `users.kratos_id`; never match accounts by username or an unverified email. The Kratos admin API (`:4434`) stays on container loopback and is never published or proxied. Use only `example.com` placeholders in the repo.
- **Secrets:** Never commit, log, or paste Telegram API credentials, bot tokens, session strings, Kratos cookies or secrets, or master keys into code, commits, issues, or PRs.
- **Tests:** Write tests only to verify real behavior and regression modes — never filler tests just to turn green.
- **Test & benchmark memory safety:** Never generate multi-hundred-MiB or GiB-scale synthetic fixtures (e.g., ZIP/archive stress or DoS payloads) in RAM (`bytes.Buffer`) or under `/tmp` (which may be `tmpfs` backed by RAM/swap). Bound Go test/bench/ad-hoc runs with `GOMEMLIMIT` (e.g. `GOMEMLIMIT=2GiB`) or cgroup `MemoryMax` + `MemorySwapMax=0`, and test large-scale/DoS bounds with small synthetic headers/mocks instead of materializing gigabytes in memory.

## Reference docs
- Architecture & storage format: `docs/architecture.md`
- HTTP / S3 / WebDAV contract: `docs/api/http-api.md`
- Measured Telegram limits & defaults: `docs/telegram-limits.md`
- Deployment details: `deploy/README.md`
- Contributing & low-memory build notes: `CONTRIBUTING.md`
