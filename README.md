<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-light.svg">
    <img alt="seigo" src="docs/assets/logo-light.svg" width="240">
  </picture>
</h1>

<p align="center">
  <sub><em>say-go</em> · /ˈseɪ.ɡoʊ/</sub><br>
  Keep your watch progress in sync across Plex, Jellyfin, and Emby.
</p>

## About this fork

This is the `downstream` branch of [alexzeitgeist/seigo](https://github.com/alexzeitgeist/seigo),
based on [nuxencs/seigo](https://github.com/nuxencs/seigo). The `main` branch
tracks upstream.

This fork adds support for managed Plex Home accounts, respects individual
library permissions and handles native Emby webhooks. You can merge existing
watch histories during setup and run on webhooks with periodic full checks
when polling is disabled. Seigo reads each destination before and after a
change to detect newer activity and confirm the result.

See the [changes and known limitations](docs/fork.md) and
[webhook setup](docs/providers.md#webhooks).

<div align="center">
  <img src="docs/assets/overview-framed.webp" alt="seigo Overview with connected media servers, linked people, and recent sync activity using example data" width="100%">
</div>

## Documentation

- [Installation](docs/installation.md) covers Docker, Compose and local builds.
- [First setup](docs/first-setup.md): connect servers, link accounts, and review your first sync.
- [Provider notes](docs/providers.md): credentials, Plex Home users, library selection, and webhooks.
- [OIDC login](docs/oidc.md): identity providers, local TSIDP testing, and administrator recovery.
- [Configuration](docs/configuration.md): listen address, database, HTTPS, and logging.
- [Backup and restore](docs/backup-restore.md) and [upgrades](docs/upgrade.md): keep your data and credentials recoverable.
- [Development](docs/development.md): local setup, checks, and release builds.

## Features

- **Watch-state sync**: share watched, unwatched, and in-progress states for movies and episodes, including resume positions.
- **Accounts grouped by person**: link someone's accounts across servers while keeping each person's progress separate.
- **Review before the first sync**: choose a starting account, inspect the proposed changes, and apply them when you are ready.
- **Flexible sync directions**: let accounts send changes only or send and receive. Set a server default and override individual accounts when needed.
- **Media matching**: match movies and episodes across libraries. Review uncertain matches and link media manually.
- **Playback protection**: skip items that are currently playing. Review contradictory changes instead of silently overwriting them.
- **Automatic updates**: use scheduled checks, provider webhooks, or **Sync now**. Inspect results and failures in Activity.
- **Administrator login**: use a local password or connect TSIDP, Authentik, Authelia, or Keycloak through OIDC.
- **Self-hosted**: run one application with a built-in web interface. Use SQLite by default or connect PostgreSQL.

## Quick start

Build this branch locally to get the fork's changes. The image published
under `ghcr.io/nuxencs/seigo` contains the upstream version.

```sh
git clone --branch downstream https://github.com/alexzeitgeist/seigo.git
cd seigo
docker build -t seigo:downstream --build-arg COMMIT="$(git rev-parse HEAD)" .
docker run -d \
  --name seigo \
  --restart unless-stopped \
  -p 127.0.0.1:7346:7346 \
  -v seigo-data:/data \
  seigo:downstream
```

Open [http://localhost:7346](http://localhost:7346). Create your administrator
account, add your servers, and link the accounts that belong to each person.
Follow [First setup](docs/first-setup.md) to review matching and apply the initial
sync. Automatic sync starts for a person after the initial sync succeeds.

The `seigo-data` volume keeps your database and credential key between container
updates. Back up both together. The example binds to localhost. For remote
webhook senders, use an address they can reach and review the
[network settings](docs/installation.md#network-and-https).

## How syncing works

During setup you can copy a starting account or [merge watch histories](docs/first-setup.md#6-preview-the-initial-sync).
After that, the newest explicit
playback change normally wins. If two accounts make contradictory changes within
two minutes, seigo asks you to resolve the conflict.

**Send only** accounts supply changes but never receive them. **Send and receive**
accounts do both. A send-only account does not have permanent priority over other
sources. See [First setup](docs/first-setup.md) for the full behavior.

## Support

- Use [upstream issues](https://github.com/nuxencs/seigo/issues) for problems
  you can reproduce on upstream Seigo.
- [Security policy](SECURITY.md): report a vulnerability privately.

## License

MIT. See [LICENSE](LICENSE).
