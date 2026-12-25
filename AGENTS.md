# TelegramDrive

Self-hosted cloud drive on Telegram channels: a Go binary with an embedded React app. Ory Kratos is the only sign-in system.

## Rules

- The repository is public: only `example.com` placeholders, no credentials, sessions or personal channel IDs. Code and docs
  are in English, the interface in English and Turkish.
- **Stored files must stay readable:** file names, captions, vault records, encryption headers and segment hashes on
  Telegram keep their format (`docs/architecture.md`). Released migrations are not edited.
- **Real Telegram accounts can be banned:** no uploads through a non-Premium user session, and bulk reads run through bots.
  Live tests use a dedicated test channel, delete only their own messages, and never call logout, reset or account settings.
- Document plans stay at 2,000 MiB or less until 4 GB uploads are verified with a Premium account.
- Do not build test data of hundreds of MiB in memory or under `/tmp`; use small synthetic headers. Compiling `gotd` needs
  more than 2 GB of RAM, see `CONTRIBUTING.md`.
