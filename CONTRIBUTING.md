# Contributing

Thank you for your interest in contributing to TelegramDrive!

## Prerequisites

- **Go 1.26+** (CI runs with Go 1.27.4)
- **Node.js 22+** (for `web/`)
- Optional: PostgreSQL 17 if you want to run dual-dialect DB tests (`TEST_POSTGRES_DSN`)
- Optional: rclone 1.76.1 (WebDAV/S3 client tests) and the PostgreSQL 17 client, `pg_dump` and `pg_restore` (backup round trip). Without them those tests skip locally; CI sets `TEST_REQUIRE_TOOLS=1`, which makes a missing tool a failure

## Standard Local Workflow

```sh
# Backend
make vet
make test
make build

# Frontend
cd web
npm ci
npm run lint
npm run typecheck
npm test
npm run build
```

Rebuild the Go binary after `npm run build` to embed the updated `web/dist` assets via `web/embed.go`.

To check a container image you built (on a development machine, never a production host): `scripts/smoke-image.sh <image>`.

## Building on Low-Memory Hosts (< 4 GB RAM)

Compiling `github.com/gotd/td` (its generated `tg` package) requires more than 2 GB of RAM. Only two packages import `gotd`: `internal/tg/gotd` and `cmd/tgspike`.

On small or shared Linux servers with systemd, you can opt in to the memory-capped wrapper:

- Use `make safe-build`, `make safe-test`, `make safe-vet` (or invoke `scripts/safe-go` directly). It runs Go inside a memory-capped, low-priority `systemd-run --user` cgroup and skips `gotd` packages unless a pre-warmed build cache is present. It lists what it skipped: `internal/api` and `cmd` are among them, so name those packages (with `SAFE_GO_MEM=8G`) before you call a change tested.
- Fetch CI's compiled cache with `scripts/ci-cache` (requires `gh`) so `scripts/safe-go` can build and test `gotd` packages under the cap.
- Avoid `-race` on packages that import `gotd` on low-RAM machines.
- For editors (`gopls`) on low-RAM hosts, consider filtering out gotd packages via `"build.directoryFilters": ["-internal/tg/gotd", "-cmd/tgspike"]`.

## Guidelines

- **Preserve on-Telegram compatibility:** Do not break `<uid>.p<NN>` filenames, `#tgd1`/`#tgd1e` captions, `#tgdvault1` vault records, `TGDE` encryption headers, or 8 MiB BLAKE3 segment hashing.
- **Migrations are append-only:** Add new numbered migration files in both `internal/db/migrations/sqlite` and `internal/db/migrations/postgres`; do not edit existing released migrations.
- **Meaningful tests only:** Every test should guard real behavior or a regression mode. Run offline tests against the `fake` Telegram backend.
- **No secrets in PRs:** Never commit `.env`, `config.yaml`, bot tokens, Telegram sessions, or personal channel IDs. CI runs `gitleaks` on pull requests.
- **i18n parity:** When adding user-facing UI strings or API error codes, update both `web/src/i18n/en.ts` and `web/src/i18n/tr.ts`.
