# Deploying TelegramDrive with Docker Compose

The container image is built by GitHub Actions (`.github/workflows/docker.yml`)
and published to `ghcr.io/gokhanofficial/telegramdrive`. A deployment host
only **pulls and runs** it; `docker-compose.yml` has no `build:` section.

## Image tags

| Tag | Source |
|---|---|
| `latest` | latest push to `main` |
| `main`, `feat-<name>` | latest push to that branch (`/` becomes `-`) |
| `sha-<short sha>` | one exact commit |
| `1.2.3`, `1.2` | release tags `v1.2.3` |

Select one with `TD_IMAGE_TAG` in `.env`. Pin a `sha-…` or release tag in
production when you want upgrades to happen only on purpose.

## Pulling the image from GHCR

Pre-built multi-architecture images (`linux/amd64`, `linux/arm64`) are published publicly to `ghcr.io/gokhanofficial/telegramdrive`. No registry login is required to pull them.

If you host a private fork on GHCR, log in once per host with a token that has `read:packages`:

```sh
gh auth token | docker login ghcr.io -u <github-user> --password-stdin
```

## First run

```sh
cd deploy
cp .env.example .env          # edit: Telegram API id/hash, etc.
mkdir -p data
sudo chown 65532:65532 data   # the container runs as uid/gid 65532 (distroless "nonroot")
docker compose pull
docker compose up -d
docker compose ps             # wait for "healthy"
docker compose logs -f telegramdrive
```

The UI listens on `127.0.0.1:${TD_HTTP_PORT:-8080}` only. Expose it through a
reverse proxy with TLS (Caddy, nginx, Traefik), not by binding `0.0.0.0`.

If `data/` is created by Docker instead (it does so as root when missing), the
app cannot write its database and master key; fix it with the `chown` above.

The container runs hardened: read-only root filesystem, a small `/tmp`
tmpfs, no capabilities, `no-new-privileges`, 1536 MiB memory limit. Anything
the app writes goes to `/data` (= `./data`). If you enable the upload spool,
point `TELEGRAMDRIVE_SPOOL_DIR` at a directory under `/data`.

## Folder sizes

The background worker refreshes recursive folder sizes at startup and every
60 minutes by default. Change `folder-size-minutes` under Storage in the admin
panel to adjust the interval without restarting. The scheduler checks for
changes once a minute. Set it to 0 to stop refreshes and keep cached values.
The maximum is 10080 minutes (one week). Setting `runtime.folder-size-minutes`
in YAML or `TELEGRAMDRIVE_RUNTIME_FOLDER_SIZE_MINUTES` in the environment
sets the initial and reset default, including 0. A saved admin value takes
precedence across restarts. Leave the environment line commented out to use
the built-in default. An empty value prevents startup.

## Upgrading

```sh
cd deploy
docker compose pull && docker compose up -d
docker image prune -f         # optional: remove superseded images
```

`pull_policy: always` also makes a plain `docker compose up -d` check the
registry for a newer image under the same tag. To roll back, set
`TD_IMAGE_TAG` to the previous `sha-…` tag and run `docker compose up -d`.

Take a backup before upgrading (database migrations run on start).

## Backups

Everything that cannot be recovered from Telegram lives in `./data`:

- `telegramdrive.db` (SQLite, the default) — the file index and settings
- `master.key` — the wrapped master key; **without it, stored files cannot be
  decrypted**

Keep the master key passphrase separately (password manager), not next to the
backup. A consistent backup:

```sh
cd deploy
docker compose stop telegramdrive
tar -czf "telegramdrive-$(date +%F).tar.gz" data
docker compose start telegramdrive
```

With the postgres profile, also dump the database:

```sh
docker compose exec -T postgres pg_dump -U telegramdrive telegramdrive | gzip > "telegramdrive-db-$(date +%F).sql.gz"
```

Restore by stopping the stack, replacing `data/` (keep owner 65532), and
for postgres feeding the dump to `psql` in the `postgres` container.

## Using PostgreSQL instead of SQLite

SQLite is the default and fine for a single host. To use the bundled
PostgreSQL service, set in `.env`:

```sh
POSTGRES_PASSWORD=<strong password>
TELEGRAMDRIVE_DATABASE_DRIVER=postgres
TELEGRAMDRIVE_DATABASE_DSN=postgres://telegramdrive:<same password>@postgres:5432/telegramdrive?sslmode=disable
```

and start the stack with the profile (needed on every `up`, or set
`COMPOSE_PROFILES=postgres` in `.env`):

```sh
docker compose --profile postgres up -d
```

Its data lives in `./postgres`. Switching an existing install between SQLite
and PostgreSQL does not migrate data.

## Why images are never built on the host

Compiling TelegramDrive pulls in `github.com/gotd/td`, whose generated
Telegram API package needs more than 2 GB of RAM to compile. On a small or
shared server that can exhaust memory and take down every other service on
it. GitHub's runners build the image instead, with a layer cache, and the
host only downloads a small image (a static binary on distroless). Do not add a `build:` section to
`docker-compose.yml` or run `docker build` on a production host.

## Troubleshooting

- `config: environment variable TELEGRAMDRIVE_… does not match any configuration key`:
  a typo, or a `TELEGRAMDRIVE_*` variable the app does not know. Compose-only
  settings use the `TD_` prefix for this reason.
- `invalid value "" …`: an uncommented `TELEGRAMDRIVE_*` line with no value;
  comment it out instead.
- `denied` / `unauthorized` on pull: if pulling from a private fork, log in to GHCR again (see above); for the upstream public image, check that `TD_IMAGE_TAG` exists and that `~/.docker/config.json` does not hold an expired `ghcr.io` credential.
- Health status: `docker inspect --format '{{json .State.Health}}' telegramdrive-telegramdrive-1`.
  The image's healthcheck runs `/telegramdrive healthcheck`, which requests
  `/healthz` on the configured `http.address`.

### Archive jobs

Extract and compress share a separate encrypted spool. These defaults apply independently of protocol uploads. Adjust the container and Go memory limits when increasing decoder memory.

```dotenv

# Archive jobs (spool defaults to <data-dir>/archive-spool)
# TELEGRAMDRIVE_ARCHIVE_MAX_MEMORY_BYTES=1073741824
# TELEGRAMDRIVE_ARCHIVE_MAX_DISK_BYTES=10737418240
# TELEGRAMDRIVE_ARCHIVE_MAX_ENTRIES=10000
# TELEGRAMDRIVE_ARCHIVE_MAX_TOTAL_BYTES=53687091200
# TELEGRAMDRIVE_ARCHIVE_MAX_RATIO=200
# TELEGRAMDRIVE_ARCHIVE_SPOOL_DIR=/data/archive-spool
```
