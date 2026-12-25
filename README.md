<p align="center">
  <img src="assets/icon.svg" width="72" height="72" alt="TelegramDrive icon">
</p>

# TelegramDrive

A self-hosted cloud drive for people who want to keep their files in their own Telegram channels and use them from a browser, WebDAV or S3.

[![CI](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/ci.yml/badge.svg)](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/ci.yml)
[![Docker](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/docker.yml/badge.svg)](https://github.com/GokhanOfficial/telegramdrive/actions/workflows/docker.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/file-list-dark.webp">
  <img src="docs/images/file-list-light.webp" alt="The file list of TelegramDrive: folders and encrypted files with dates and sizes, the folder tree on the left and the storage used below it">
</picture>

## Features

- Files are stored as documents in your own Telegram channels, uploaded by your bots or Premium accounts.
- Web interface with folders, search, previews, a trash, and uploads that resume after an interruption.
- WebDAV (`/webdav/`) and path-style S3 (`/s3`) for rclone and other clients.
- Optional encryption before anything is sent to Telegram.
- The file index can be rebuilt from the channels if the database is lost.
- Several users with invitations, storage quotas, passkeys and two-factor sign-in.
- One static Go binary with the web interface built in. SQLite by default, PostgreSQL if you prefer.

[How it works](#how-it-works) has the details.

## Screenshots

<table>
  <tr>
    <td width="50%"><img src="docs/images/upload-in-progress.webp" alt="A photo folder with an upload panel: three files in progress with speed and time left, one finished, and the daily quota left on each Telegram account"></td>
    <td width="50%"><img src="docs/images/photo-preview.webp" alt="A drawing of hills at dawn open in the full-screen photo viewer, with zoom, rotate and download buttons"></td>
  </tr>
  <tr>
    <td>Uploads run in parallel over several bots, with the quota left on each.</td>
    <td>Preview of photos, videos, audio, PDF, text and ZIP files in the browser.</td>
  </tr>
  <tr>
    <td><img src="docs/images/telegram-accounts.webp" alt="The administration page for Telegram accounts: three bots and one Premium account with their daily usage, request rate and channel access"></td>
    <td><img src="docs/images/storage-usage.webp" alt="The storage page: uploaded and downloaded data over the last 30 days as a bar chart, and the largest files below"></td>
  </tr>
  <tr>
    <td>Telegram accounts with their daily usage and channel access.</td>
    <td>Bandwidth and the largest files.</td>
  </tr>
</table>

<p align="center">
  <img src="docs/images/file-list-phone.webp" width="280" alt="The same file list on a phone, one row per folder or file with a round-cornered add button at the bottom right">
</p>
<p align="center">The web interface on a phone.</p>

The pictures show the real interface with invented demo data. The interface is available in English and Turkish, with a light and a dark theme.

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

# Create the first administrator (asks for a password)
docker compose exec kratos sh /etc/kratos/user.sh admin you@example.com owner
```

Open <http://localhost:8080> and sign in.

TelegramDrive binds `127.0.0.1:8080` by default. Put a TLS-terminating reverse proxy (Caddy, Nginx, or Traefik) in front of it and preserve `Host` and `X-Forwarded-Proto: https` (required for sign-in and S3 SigV4 verification). Set `TD_PUBLIC_URL` in `.env` to the HTTPS address people open; passkeys and cookies are tied to it.

On first visit, the setup wizard guides you through:
1. Choosing encrypted (passphrase-protected) or plaintext storage
2. Adding Telegram bot token(s) and/or user session(s)
3. Connecting storage channel(s)

See [deploy/README.md](deploy/README.md) for using a central Kratos, upgrading from versions with local passwords or OIDC, PostgreSQL setup, upgrades, backups, and troubleshooting.

## How it works

- **Single binary, low footprint:** Go + embedded React 19 SPA (`go:embed`), pure-Go SQLite (WAL) by default or optional PostgreSQL, hardened distroless non-root container (`read_only: true`, 512 MiB memory limit by default).
- **Seekable encryption at rest (optional):** Per-file `XChaCha20-Poly1305` encryption in 64 KiB blocks (`TGDE` header) wrapped by a passphrase-derived Argon2id master key — supporting O(1) HTTP Range seeks and optional restart unlock (`crypto.require-unlock`).
- **Database-independent recovery:** Every Telegram document carries a self-describing caption (`#tgd1` / encrypted `#tgd1e`) and channel vault record (`#tgdvault1`), so `telegramdrive recover` can rebuild your file index directly from Telegram channels if the database is lost.
- **Zero disk spool by default:** Uploads stream with backpressure straight to Telegram 512 KiB pieces with resumable checkpoints. An optional bounded spool (`spool.enabled: true`, hard 5 GiB cap + 256 MiB free-space floor) supports S3 multipart and unknown-length WebDAV PUTs without filling your disk.
- **Web UI + WebDAV + S3 (`rclone` ready):** Classic file explorer (light/dark themes, EN & TR UI, drag-and-drop folders, virtualized lists, client-side WASM BLAKE3 deduplication) alongside `/webdav/` (application passwords) and `/s3` (SigV4).
- **Sign-in with Ory Kratos:** Passkeys, passwords, TOTP and recovery codes on the app's own login page. A small Kratos (SQLite) ships in the compose file, or connect the central Kratos you already run. Invite links and per-user storage quotas included.
- **Hybrid Telegram account pool:** Combine multiple bot tokens and Telegram accounts with per-account daily quotas, RPS limits, `FLOOD_WAIT`-aware job rescheduling, and automatic channel access verification.

## Configuration

Configuration loads in precedence order: built-in defaults → optional YAML file (`-c config.yaml`) → `TELEGRAMDRIVE_*` environment variables. Unknown keys or empty numeric/boolean `TELEGRAMDRIVE_*` variables fail fast on boot. Sign-in uses a few variables without the prefix:

| Variable | Meaning |
|---|---|
| `KRATOS_PUBLIC_URL` | How browsers reach Kratos: `/_auth` (bundled, same origin) or `https://id.example.com` (central) |
| `KRATOS_INTERNAL_URL` | How the server reaches the Kratos public API, for example `http://kratos:4433` |
| `PORTAL_SETTINGS_URL` | Optional account portal; empty keeps password and passkey settings inside the app |
| `ADMIN_ROLE_NAME` | `metadata_public.role` that makes an identity an administrator (default `admin`) |
| `ADMIN_EMAILS` | Optional fallback list of verified administrator addresses |

- Example YAML: [config.example.yaml](config.example.yaml)
- Docker Compose env template: [deploy/.env.example](deploy/.env.example)

## CLI Subcommands

```sh
telegramdrive serve -c config.yaml
telegramdrive healthcheck -c config.yaml
telegramdrive recover --db recovered.db --channel <CHANNEL_ID> -c config.yaml --bot-token token.txt --passphrase pass.txt
telegramdrive admin link-user <USER> <KRATOS_IDENTITY_ID> -c config.yaml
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
#    config.yaml: telegram.backend: fake, http.address: 127.0.0.1:8080,
#    kratos.public-url: /_auth, kratos.internal-url: a Kratos you can reach
go run ./cmd/telegramdrive serve -c config.yaml

# 2. Start the Vite dev server (proxies /api and /_auth to TGD_BACKEND, default http://127.0.0.1:8080)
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

# The binary with the bundled Kratos, end to end (needs Docker)
CGO_ENABLED=0 go build -o bin/telegramdrive ./cmd/telegramdrive
scripts/test-kratos.sh bin/telegramdrive
```

> **Building on low-RAM hosts (< 4 GB RAM):** Compiling `github.com/gotd/td` needs > 2 GB RAM. See [CONTRIBUTING.md](CONTRIBUTING.md) for the optional memory-capped `scripts/safe-go` wrapper and pre-warmed CI build cache.

### Translations

English (`web/src/i18n/en.ts`) is the source of truth and drives TypeScript types for `t()`. `web/src/i18n/tr.ts` must maintain exact key parity, enforced by `web/src/i18n/i18n.test.ts`.

## Disclaimer

TelegramDrive is an independent open-source project and is not affiliated with or endorsed by Telegram. You are responsible for complying with Telegram's Terms of Service and applicable laws when operating your instance. Always keep backups of your database, `master.key` / passphrase, and critical data.

## License

Licensed under the [Apache License 2.0](LICENSE).
