# Security Policy

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

Use GitHub's **Private Vulnerability Reporting** feature on the repository's **Security** tab (`Security → Advisories → Report a vulnerability`). Include:

- A clear description of the issue and its impact
- Minimal reproduction steps or proof of concept
- Affected version / commit SHA and configuration (SQLite vs. PostgreSQL, bundled or central Kratos, WebDAV/S3, etc.)

We aim to acknowledge reports within 72 hours and coordinate a fix before public disclosure.

## Security Model & Operator Responsibilities

TelegramDrive is designed as a self-hosted storage service backed by Telegram channels:

- **Encryption at rest:** When enabled during setup, files are encrypted client-to-server with per-file `XChaCha20-Poly1305` keys wrapped by a master key (`master.key`). This protects stored content against Telegram and third parties who only see the channel messages. The server administrator has access to the unlocked master key unless `crypto.require-unlock: true` is used (and even then, while unlocked in memory).
- **Backup your passphrase and keys:** Without the master key passphrase (and `master.key` / channel vault message `#tgdvault1`), encrypted files **cannot** be decrypted. Store the passphrase separately in a password manager. Keep `<data-dir>/s3.key` with your backups if you use S3 credentials.
- **Always terminate TLS at a reverse proxy:** TelegramDrive binds `127.0.0.1:8080` by default. Put Caddy, Nginx, or Traefik with HTTPS in front of it and forward `X-Forwarded-Proto: https` (and `Host`) so sign-in, WebDAV Basic auth, and S3 SigV4 verification work safely.
- **Credential isolation:** WebDAV requires dedicated application passwords and S3 requires dedicated SigV4 credentials; browser cookies and login passwords are not accepted on `/webdav/` or `/s3`.
- **Kratos admin API:** Whoever reaches port 4434 of Kratos controls every account. The bundled Kratos binds it to `127.0.0.1` inside its container; never publish or proxy it. The bundled secrets and accounts live in the `kratos-data` volume, so back it up.
- **Administrators:** An identity is an administrator only through `metadata_public.role`, which people cannot edit themselves, or a verified address in `ADMIN_EMAILS`. Changing a password in Kratos does not revoke application passwords or S3 credentials; disabling the drive user blocks all of them.
- **Telegram accounts:** Protect bot tokens, user session strings, and `api_id`/`api_hash` with `0600` permissions. Never commit `.env`, `config.yaml`, `*.session`, or `*.db` files to version control.
