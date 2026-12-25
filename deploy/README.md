# Deploying TelegramDrive with Docker Compose

The container image is built by GitHub Actions (`.github/workflows/docker.yml`)
and published to `ghcr.io/gokhanofficial/telegramdrive`, only after the tests
(`ci.yml`) passed for the same commit and the image passed
`scripts/smoke-image.sh`. A deployment host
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
docker compose exec kratos sh /etc/kratos/user.sh admin you@example.com owner
```

The last command creates the first administrator and asks for a password.

The UI listens on `127.0.0.1:${TD_HTTP_PORT:-8080}` only. Expose it through a
reverse proxy with TLS (Caddy, nginx, Traefik), not by binding `0.0.0.0`.
Set `TD_PUBLIC_URL` to the address people open, for example
`https://drive.example.com`. Cookies and passkeys are tied to it: changing the
hostname later invalidates existing passkeys. The proxy must pass `Host` and
`X-Forwarded-Proto` on.

If `data/` is created by Docker instead (it does so as root when missing), the
app cannot write its database and master key; fix it with the `chown` above.

The container runs hardened: read-only root filesystem, a small `/tmp`
tmpfs, no capabilities, `no-new-privileges`, 1536 MiB memory limit. Anything
the app writes goes to `/data` (= `./data`). If you enable the upload spool,
point `TELEGRAMDRIVE_SPOOL_DIR` at a directory under `/data`.

## Accounts (bundled Kratos)

Ory Kratos keeps the accounts, passwords, passkeys, second factors and browser
sessions, in a small SQLite database in the `kratos-data` volume. The app
forwards `/_auth/` to it, so it needs no hostname or port of its own. Its admin
API listens on `127.0.0.1` inside the container only. Never publish or proxy
port 4434: whoever reaches it controls every account.

```sh
account() { docker compose exec kratos sh /etc/kratos/user.sh "$@"; }
account admin you@example.com owner     # new administrator
account user guest@example.com guest    # new user
account password guest                  # set a password, sign out every device
account reset-2fa guest                 # remove TOTP and recovery codes
```

Everyone else gets an account from an invitation link (Admin → Users). There
is no open registration and no password reset by email. Things to know:

- **Blocking someone:** disable the user in the admin panel. That stops the
  web UI, WebDAV and S3. Deleting an empty drive user leaves the Kratos
  account, and its next sign-in creates a new empty user.
- **Changing a password** signs out other browsers. Application passwords and
  S3 credentials stay valid until you revoke them.
- **Administrators** have `"role": "admin"` in the identity's
  `metadata_public`, or a verified address listed in `ADMIN_EMAILS`.

## Central Kratos

To share accounts with other apps, connect a Kratos you already run. Set in
`.env`:

```sh
COMPOSE_FILE=docker-compose.yml:docker-compose.central.yml
KRATOS_PUBLIC_URL=https://id.example.com
KRATOS_INTERNAL_URL=http://ory-kratos:4433
KRATOS_NETWORK=kratos                                 # Docker network it is on
PORTAL_SETTINGS_URL=https://auth.example.com/settings # optional
```

The bundled Kratos then stays off. The browser talks to the central one
directly, so it must allow this app, here `https://drive.example.com`:

```yaml
serve:
  public:
    cors:
      enabled: true
      allow_credentials: true
      allowed_origins: [https://drive.example.com]
      allowed_methods: [GET, POST, DELETE]
      allowed_headers: [Accept, Content-Type]
cookies:
  domain: example.com                 # shared by both hostnames
session:
  cookie:
    domain: example.com
selfservice:
  allowed_return_urls: [https://drive.example.com]
  methods:
    passkey:
      config:
        rp:
          id: example.com
          origins: [https://id.example.com, https://drive.example.com]
```

Every identity of that Kratos can sign in and gets a drive user on the first
visit. Invitations add nothing there, since accounts come from the central
Kratos. `KRATOS_INTERNAL_URL` must be the public API (4433), never the admin
API.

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

Take a [full backup](#full-backups) before upgrading (database migrations run
on start).

### From a version with local passwords or OIDC

Ory Kratos replaced both. Files, quotas, application passwords and S3
credentials stay with their users. Everyone signs in again.

1. Make a [full backup](#full-backups). The migration drops password hashes, so going back means
   restoring this backup together with the old image tag.
2. Remove every `TELEGRAMDRIVE_OIDC_*` line and `TELEGRAMDRIVE_SETUP_TOKEN` from
   `.env` (`oidc:` and `setup:` from a YAML file). The server refuses to start
   with them.
3. Set `TD_PUBLIC_URL`, or the central Kratos variables above, copy the new
   `docker-compose.yml` and `kratos/`, and start the stack.
4. Connect the accounts:
   - Users of the former OIDC sign-in are matched on their first sign-in: by
     `metadata_public.legacy_casdoor_id`, which holds the old OIDC subject, or
     by the same verified email address.
   - Local password users need one command each. Create the account, then link
     the identity ID it prints:

     ```sh
     docker compose exec kratos sh /etc/kratos/user.sh admin you@example.com owner
     docker compose exec telegramdrive /telegramdrive admin link-user owner <identity id>
     ```

     Link before the first sign-in. Otherwise that sign-in creates an empty
     second user; linking still works afterwards and names the one left over.

## Backups

### Automatic database backups

The app dumps its database into `./data/backups/` every 24 hours and keeps the
newest 7 copies (Admin → Settings → Backups; an interval of 0 turns it off).
`runtime.backup-hours` and `runtime.backup-keep` in YAML, or
`TELEGRAMDRIVE_RUNTIME_BACKUP_HOURS` and `…_BACKUP_KEEP`, set and lock them.

| Database | File | Restores with |
|---|---|---|
| SQLite | `telegramdrive-<UTC time>.sqlite` | copying the file back |
| PostgreSQL | `telegramdrive-<UTC time>.dump` (`pg_dump` custom format) | `pg_restore` |

These are database copies only, on the same disk. They hold no `master.key` and
no Kratos accounts, so make a [full backup](#full-backups) as well. A failed
backup appears under Admin → Jobs with its reason.

The image ships `pg_dump` 17, matching the bundled `postgres:17-alpine`. It
dumps PostgreSQL 17 and older servers. A newer server (for example your own
PostgreSQL 18) is refused with a "server version mismatch" dead job; back such
a server up with its own tools until the image moves to that major.

To restore, stop the app and keep it stopped until the database is back. The
files belong to uid 65532, hence `sudo`.

PostgreSQL, replacing the current database:

```sh
cd deploy
docker compose stop telegramdrive
docker compose exec -T postgres dropdb -U telegramdrive --force telegramdrive
docker compose exec -T postgres createdb -U telegramdrive telegramdrive
sudo cat data/backups/telegramdrive-<UTC time>.dump |
  docker compose exec -T postgres pg_restore -U telegramdrive -d telegramdrive --exit-on-error
docker compose start telegramdrive
```

SQLite:

```sh
cd deploy
docker compose stop telegramdrive
sudo rm -f data/telegramdrive.db-wal data/telegramdrive.db-shm
sudo cp data/backups/telegramdrive-<UTC time>.sqlite data/telegramdrive.db
sudo chown 65532:65532 data/telegramdrive.db
docker compose start telegramdrive
```

### Full backups

A complete backup has up to four parts:

| Part | What it holds |
|---|---|
| `data/` | the SQLite database (default setup), and the keys: `master.key` decrypts the stored files, `telegram-sessions.key` the Telegram sessions, `s3.key` the S3 credentials |
| PostgreSQL dump | the file index and settings, if you use the `postgres` profile |
| `kratos-data` volume | the accounts, and the secrets that protect their sessions and second factors (bundled Kratos only) |
| `.env` | the Telegram API credentials, the PostgreSQL password and your settings |

The parts belong together: a database without its keys, or keys without their
database, does not bring the drive back. The commands below therefore stop the
app and Kratos first and start them only after the last copy, so nothing
changes in between. The drive is offline for that time.

**Treat the backup as a secret.** `master.key` is not protected by the
passphrase, so whoever has the backup and access to the channels can read the
files. With [`crypto.require-unlock`](#protecting-the-master-key) there is no `master.key`; the database
holds the wrapped key and you need the passphrase. Keep the passphrase in a
password manager, not next to the backup.

Run everything in one shell, in this directory. `data/` belongs to uid 65532,
hence `sudo`.

```sh
cd deploy
umask 077                                   # the backup is readable by you only
backup="$HOME/telegramdrive-$(date +%F-%H%M)"
mkdir "$backup"

docker compose stop telegramdrive kratos    # leaves PostgreSQL running
cp .env "$backup/env"
sudo tar --numeric-owner --exclude=data/download-cache -czf - data > "$backup/data.tar.gz"
```

With the bundled Kratos:

```sh
docker compose run --rm --no-deps -T --entrypoint tar kratos \
  -C /var/lib/sqlite -czf - . > "$backup/kratos.tar.gz"
```

With the `postgres` profile:

```sh
docker compose exec -T postgres pg_dump -U telegramdrive -Fc telegramdrive > "$backup/telegramdrive.dump"
```

Then start the services again. `start` keeps the current image, while `up -d`
could pull a newer one.

```sh
docker compose start kratos telegramdrive   # only telegramdrive with a central Kratos
```

Check that the files can be read, then copy the directory to another machine:

```sh
for archive in "$backup"/*.tar.gz; do tar -tzf "$archive" > /dev/null && echo "$archive: ok"; done
docker compose exec -T postgres pg_restore --list < "$backup/telegramdrive.dump" > /dev/null && echo "dump: ok"   # postgres only
```

### Protecting the master key

With encryption on, the server keeps the raw key in `data/master.key` so that it
can start unattended. You can make it ask for the passphrase instead. The key is
then only stored encrypted with the passphrase, in the database and in the
storage channels. The cost: after every restart, encrypted files cannot be read
or written, over WebDAV and S3 either, until an administrator enters the
passphrase. Admin → Encryption shows which of the two applies.

1. Make a [full backup](#full-backups), and have the passphrase at hand. There is
   no reset.
2. Set `TELEGRAMDRIVE_CRYPTO_REQUIRE_UNLOCK=true` in `.env` and apply it:

   ```sh
   docker compose up -d --wait --pull never telegramdrive   # restarts the app, no upgrade
   ```

3. Enter the passphrase under Admin → Encryption and open a stored file. If the
   passphrase is not accepted, set the variable back to `false`: the key file is
   still in place.
4. Only after the file opened, delete the raw key:

   ```sh
   sudo rm data/master.key
   ```

Older backups still hold the raw key; delete them once you have a new one. To go
back later, you need that file again: put it back from a backup before you set
the variable to `false`. `telegram-sessions.key` and `s3.key` stay on the disk
unencrypted in both modes.

### Restoring a full backup

This replaces the current database, keys and accounts. On a new host, clone the
repository first and put the saved `env` back as `deploy/.env`. Run the same
image version that made the backup or a newer one (`TD_IMAGE_TAG`): migrations
only go forward.

Stop everything and restore `data/`. The old directory is kept until you have
checked the result.

```sh
cd deploy
backup="$HOME/telegramdrive-2026-01-31-0300"   # your backup directory

docker compose down                            # keeps the volumes
[ ! -e data ] || sudo mv data "data.before-restore-$(date +%F-%H%M%S)"
sudo tar --numeric-owner -xzpf - < "$backup/data.tar.gz"
```

SQLite needs nothing more, since the database is inside `data/`.

Bundled Kratos: empty the volume and unpack the archive into it. On a new host
this also creates the volume.

```sh
docker compose run --rm --no-deps -T --entrypoint sh kratos \
  -c 'find /var/lib/sqlite -mindepth 1 -delete && tar -C /var/lib/sqlite -xzf -' < "$backup/kratos.tar.gz"
```

PostgreSQL: start only the database and load the dump into an empty one.

```sh
docker compose up -d --wait postgres
docker compose exec -T postgres dropdb -U telegramdrive --force --if-exists telegramdrive
docker compose exec -T postgres createdb -U telegramdrive telegramdrive
docker compose exec -T postgres pg_restore -U telegramdrive -d telegramdrive --exit-on-error \
  < "$backup/telegramdrive.dump"
```

Start the stack, with `--profile postgres` if you use it and it is not in
`COMPOSE_PROFILES`:

```sh
docker compose up -d --wait
```

Sign in and open a stored file. If that works, delete
`data.before-restore-…`.

Backups made with older versions of this guide hold a compressed SQL dump and
an unpacked Kratos directory. After `dropdb` and `createdb`, load that dump
with:

```sh
gunzip -c telegramdrive-db-2026-01-31.sql.gz |
  docker compose exec -T postgres psql -U telegramdrive -d telegramdrive -q -v ON_ERROR_STOP=1 --single-transaction
```

and the directory, in place of the Kratos command above, with:

```sh
tar -C kratos-2026-01-31 -czf - . | docker compose run --rm --no-deps -T --entrypoint sh kratos \
  -c 'find /var/lib/sqlite -mindepth 1 -delete && tar -C /var/lib/sqlite -xzf -'
```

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
host only downloads a small image: a static binary on distroless, plus
`pg_dump` and the libraries it links (from Alpine's signed packages) for
PostgreSQL backups. It has no shell. Do not add a `build:` section to
`docker-compose.yml` or run `docker build` on a production host.

## Troubleshooting

- `config: environment variable TELEGRAMDRIVE_… does not match any configuration key`:
  a typo, or a `TELEGRAMDRIVE_*` variable the app does not know. Compose-only
  settings use the `TD_` prefix for this reason.
- `invalid value "" …`: an uncommented `TELEGRAMDRIVE_*` line with no value;
  comment it out instead.
- `denied` / `unauthorized` on pull: if pulling from a private fork, log in to GHCR again (see above); for the upstream public image, check that `TD_IMAGE_TAG` exists and that `~/.docker/config.json` does not hold an expired `ghcr.io` credential.
- `KRATOS_PUBLIC_URL … must be set`: the compose file is older than the image;
  update it together with `kratos/`.
- Sign-in fails with a security (CSRF) error: `TD_PUBLIC_URL` does not match the
  address in the browser, or the page is served over plain HTTP on something
  other than `localhost`.
- "The sign-in service is not reachable": check `docker compose logs kratos`.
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
