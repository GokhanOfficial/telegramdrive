<p align="center">
  <img src="assets/icon.svg" width="72" height="72" alt="TelegramDrive">
</p>

# TelegramDrive

A self-hosted cloud drive backed by Telegram channels — delivered as a **single static Go binary** with an embedded React Web UI, **WebDAV** (`/webdav/`), and **path-style S3** (`/s3`) endpoints.

[![CI](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/ci.yml/badge.svg)](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/ci.yml)
[![Docker](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/docker.yml/badge.svg)](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/docker.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

## Why TelegramDrive?

- **Single binary, low footprint:** Go + embedded React 19 SPA (`go:embed`), pure-Go SQLite (WAL) by default or optional PostgreSQL, hardened distroless non-root container (`read_only: true`, 512 MiB memory limit by default).
- **Seekable encryption at rest (optional):** Per-file `XChaCha20-Poly1305` encryption in 64 KiB blocks (`TGDE` header) wrapped by a passphrase-derived Argon2id master key — supporting O(1) HTTP Range seeks and optional restart unlock (`crypto.require-unlock`).
- **Database-independent recovery:** Every Telegram document carries a self-describing caption (`#tgd1` / encrypted `#tgd1e`) and channel vault record (`#tgdvault1`), so `telegramdrive recover` can rebuild your file index directly from Telegram channels if the database is lost.
- **Zero disk spool by default:** Uploads stream with backpressure straight to Telegram 512 KiB pieces with resumable checkpoints. An optional bounded spool (`spool.enabled: true`, hard 5 GiB cap + 256 MiB free-space floor) supports S3 multipart and unknown-length WebDAV PUTs without filling your disk.
- **Web UI + WebDAV + S3 (`rclone` ready):** Classic file explorer (light/dark themes, EN & TR UI, drag-and-drop folders, virtualized lists, client-side WASM BLAKE3 deduplication) alongside `/webdav/` (application passwords) and `/s3` (SigV4).
- **Decoupled authentication:** Built-in username/password (Argon2id), optional TOTP 2FA, invite links, per-user storage quotas, and optional OIDC/SSO login (`oidc.*`).
- **Hybrid Telegram account pool:** Combine multiple bot tokens and Telegram accounts with per-account daily quotas, RPS limits, `FLOOD_WAIT`-aware job rescheduling, and automatic channel access verification.

## Quick Start (Docker Compose)

Pre-built multi-architecture images (`linux/amd64`, `linux/arm64`) are published to GHCR at `ghcr.io/gokhanofficial/telegramdrive`.

```sh
git clone https://github.com/GokhanOfficial/telegramdrive.git
cd telegramdrive/deploy
cp .env.example .env
# Edit .env with your Telegram API ID/Hash (from https://my.telegram.org) and settings

mkdir -p data
sudo chown 65532:65532 data   # container runs as distroless nonroot (uid/gid 65532)
docker compose pull
docker compose up -d
docker compose ps             # wait for "healthy"
```

TelegramDrive binds `127.0.0.1:8080` by default. Put a TLS-terminating reverse proxy (Caddy, Nginx, or Traefik) in front of it and preserve `Host` and `X-Forwarded-Proto: https` (required for `Secure` cookies, OIDC callbacks, and S3 SigV4 verification).

On first visit, the setup wizard guides you through:
1. Creating the initial administrator account (or claiming it via OIDC + `TELEGRAMDRIVE_SETUP_TOKEN`)
2. Choosing encrypted (passphrase-protected) or plaintext storage
3. Adding Telegram bot token(s) and/or user session(s)
4. Connecting storage channel(s)

See [deploy/README.md](deploy/README.md) for PostgreSQL setup, upgrades, backups, and troubleshooting.

## Configuration

Configuration loads in precedence order: built-in defaults → optional YAML file (`-c config.yaml`) → `TELEGRAMDRIVE_*` environment variables. Unknown keys or empty numeric/boolean `TELEGRAMDRIVE_*` variables fail fast on boot.

- Example YAML: [config.example.yaml](config.example.yaml)
- Docker Compose env template: [deploy/.env.example](deploy/.env.example)

## CLI Subcommands

```sh
telegramdrive serve -c config.yaml
telegramdrive healthcheck -c config.yaml
telegramdrive recover --db recovered.db --channel <CHANNEL_ID> -c config.yaml --bot-token token.txt --passphrase pass.txt
telegramdrive admin reset-password <USER> --password-file pass.txt -c config.yaml
```

## Documentation

- **Deployment & operations:** [deploy/README.md](deploy/README.md)
- **Architecture & on-Telegram format:** [docs/architecture.md](docs/architecture.md)
- **HTTP, WebDAV & S3 API contract:** [docs/api/http-api.md](docs/api/http-api.md)
- **Measured Telegram limits & defaults:** [docs/telegram-limits.md](docs/telegram-limits.md)
- **Security policy & threat model:** [SECURITY.md](SECURITY.md)
- **Contributing & local builds:** [CONTRIBUTING.md](CONTRIBUTING.md)

## Local Development

Requires **Go 1.26+** (CI builds with Go 1.27.4) and **Node.js 22+** (for the embedded Web UI).

```sh
# 1. Start the backend with the offline fake Telegram store (no credentials needed)
#    config.yaml: telegram.backend: fake, http.address: 127.0.0.1:8080
go run ./cmd/telegramdrive serve -c config.yaml

# 2. Start the Vite dev server (proxies /api to TGD_BACKEND, default http://127.0.0.1:8080)
cd web
npm ci
npm run dev
```

Build and verify:

```sh
# Frontend checks + production bundle (embedded into Go via web/embed.go)
cd web && npm run lint && npm run typecheck && npm test && npm run build && cd ..

# Backend vet, tests, and static binary
make vet
make test
make build
```

> **Building on low-RAM hosts (< 4 GB RAM):** Compiling `github.com/gotd/td` needs > 2 GB RAM. See [CONTRIBUTING.md](CONTRIBUTING.md) for the optional memory-capped `scripts/safe-go` wrapper and pre-warmed CI build cache.

### Translations

English (`web/src/i18n/en.ts`) is the source of truth and drives TypeScript types for `t()`. `web/src/i18n/tr.ts` must maintain exact key parity, enforced by `web/src/i18n/i18n.test.ts`.

## Disclaimer

TelegramDrive is an independent open-source project and is not affiliated with or endorsed by Telegram. You are responsible for complying with Telegram's Terms of Service and applicable laws when operating your instance. Always keep backups of your database, `master.key` / passphrase, and critical data.

## License

Licensed under the [Apache License 2.0](LICENSE).
