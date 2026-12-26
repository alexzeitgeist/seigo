# Installation

seigo runs as one application with its web interface included. It does not need
access to your media files. It connects to Plex, Jellyfin, and Emby through their
APIs.

## Docker

The `downstream` branch is distributed as source. Clone it and
[build the image](#build-the-docker-image) before starting a container.
The [quick start](../README.md#quick-start) includes the complete sequence.

Run the local image with a persistent named volume.

```sh
docker run -d \
  --name seigo \
  --restart unless-stopped \
  -p 127.0.0.1:7346:7346 \
  -v seigo-data:/data \
  seigo:downstream
```

Open [http://localhost:7346](http://localhost:7346) on the Docker host. Continue
with [First setup](first-setup.md).

### Docker Compose

Create `compose.yaml` in the root of your `downstream` checkout.

```yaml
services:
  seigo:
    build: .
    image: seigo:downstream
    container_name: seigo
    restart: unless-stopped
    ports:
      - "127.0.0.1:7346:7346"
    volumes:
      - seigo-data:/data

volumes:
  seigo-data:
```

Build and start it with `docker compose up -d --build`.

The container runs as an unprivileged user. The named volume receives the correct
ownership on first use. If you use a host directory instead, it must be writable
by UID and GID `65532`.

The data volume stores `/data/seigo.db` and `/data/seigo.key`. Keep both when you
replace the container. See [Backup and restore](backup-restore.md).

### Build the Docker image

Run this in the root of the checkout.

```sh
docker build -t seigo:downstream \
  --build-arg VERSION="$(git describe --tags --always --dirty)" \
  --build-arg COMMIT="$(git rev-parse HEAD)" .
```

The build checks the application before it produces the image: it lints and tests
the frontend, then runs `go vet` and the backend tests against SQLite and a
PostgreSQL server that only exists during the build. A failing check fails the
build. Add `--build-arg RUN_TESTS=0` to skip the checks.

## Upstream release binary

The binaries on [upstream GitHub Releases](https://github.com/nuxencs/seigo/releases)
contain upstream Seigo. For this fork's features, build the executable from
the `downstream` checkout as described below.

| System | Architectures | Archive |
| --- | --- | --- |
| Linux | AMD64, ARM64 | `.tar.gz` |
| macOS | AMD64 (Intel), ARM64 (Apple silicon) | `.tar.gz` |
| Windows | AMD64, ARM64 | `.zip` |

Extract the archive into a directory that your user can write to. Open a terminal
in that directory and run `./seigo` on Linux or macOS, or `.\seigo.exe` on Windows.
The app creates `seigo.db` and `seigo.key` in the current directory.

Open [http://localhost:7346](http://localhost:7346) and continue with
[First setup](first-setup.md). Go and Bun are not needed to run a release binary.

For a long-running installation, use your operating system's service manager and
an unprivileged service account. Keep its data in a persistent directory. Set the
database and key paths with the [configuration variables](configuration.md).

## Build from source

Install Go 1.27 and Bun 1.4.0. In the source checkout, run:

```sh
make install
make build
./seigo
```

`make build` includes the web interface in the executable. Open
[http://localhost:7346](http://localhost:7346). For Windows, use a shell with Make
available and run `go build -o seigo.exe ./cmd/seigo` after `make build-frontend`.
Start the executable with `.\seigo.exe`.

For frontend development and tests, see [Development](development.md).

## Network and HTTPS

The examples bind the published Docker port to the host's loopback interface.
If another machine sends webhooks, configure a reachable HTTPS reverse proxy
or bind the port to an appropriate trusted network interface.

Standalone binaries listen on `127.0.0.1:7346` by default. To allow access from
other computers, set `SEIGO_ADDR=0.0.0.0:7346`. The Docker image already uses this
address inside the container.

seigo must be able to reach each media server from its own host or container.
Inside Docker, `localhost` refers to the seigo container. Use a reachable server
address or the service name on a shared Docker network.

When a reverse proxy serves the app over HTTPS, set `SEIGO_COOKIE_SECURE=true`.
See [Configuration](configuration.md) and the [security guidance](../SECURITY.md).
