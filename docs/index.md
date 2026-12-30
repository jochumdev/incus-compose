# incus-compose

A drop-in replacement for `docker compose` that runs your `compose.yaml` on
[Incus](https://linuxcontainers.org/incus/) - with the full Incus API available
as an escape hatch when you need more than the Compose spec covers.

```yaml
services:
  db:
    image: docker.io/postgres:18-alpine
    environment:
      POSTGRES_PASSWORD: example
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres"]

  web:
    image: docker.io/nginx:alpine
    depends_on:
      db: { condition: service_healthy }
    ports:
      - "8080:80"
    deploy:
      resources:
        limits:
          cpus: "1"
          memory: 512M
```

```bash
incus-compose up -d
```

A plain compose file, running unchanged.

```mermaid
flowchart LR
    subgraph F["your files"]
        direction TB
        CY[compose.yaml]
        CI["compose.incus.yaml<br/>optional Incus settings"]
        DE[.env]
    end

    F --> IC[incus-compose]
    IC --> P

    subgraph P["one Incus project per stack"]
        direction TB
        INST["instances<br/>web-1, db-1, ..."]
        NET["networks<br/>an IP per instance"]
        VOL["storage volumes"]
    end

    subgraph G["shared by all stacks"]
        direction TB
        HD["ic-healthd<br/>health checks and restarts"]
        DNS["ic-dns<br/>service names"]
        IMG["image cache"]
    end

    G --> P
```

New to Incus? [Why Incus?](why-incus.md) explains what it brings and which tasks
`incus-compose` fits.

## Demos

- [Backup in action](https://asciinema.org/a/1263992)
- [30 services with dependencies, started by 30 parallel workers](https://asciinema.org/a/1260145)
- [Immich, a full photo management stack](https://asciinema.org/a/1259458)

## Features

- **Drop-in.** The commands you know, `.env` files, profiles, `depends_on`,
  secrets and configs, read by
  [compose-go](https://github.com/compose-spec/compose-go), the library
  `docker compose` uses too. See the [CLI reference](cli-reference/index.md) and
  the [compatibility matrix](compose-compatibility/index.md).
- **Health checks and restarts**, including `depends_on: service_healthy`. See
  [Health Checking](healthd.md).
- **Made for remote servers.** Run the same file on
  [several servers, from any client](why-incus.md#one-compose-file-many-servers-any-client).
  [`port-forward`](cli-reference/extensions/index.md#port-forward) reaches ports
  you never published.
- **Images** from any OCI registry, cached on the server for all stacks, or
  [built](builds.md) with `buildah`, `podman` or `docker`.
- **Networking and storage.**
  [Bridge and OVN networks](compose-compatibility/networks.md) with static IPs
  and ACLs, and [volumes](compose-compatibility/volumes.md) on the storage pool
  you choose.
- **Backups.** [`backup`](cli-reference/extensions/backup.md) keeps restore
  points of your named volumes.
- **Air-gapped.** After one `pull`, `up --pull never` runs without a registry.
  See [Air-gapped and Proxied Installs](air-gapped.md).
- **All of Incus.** `x-incus` passes any project, instance, network or volume
  option through, and `x-incus-compose` attaches devices such as GPUs, USB and
  raw disks. See [Extras](extras.md).

## Quick Start

You need Incus 7.5 or newer, or 7.0.2 LTS,
[listening on the network](getting-started/index.md#incus-must-listen-on-the-network-required).
[Getting Started](getting-started/index.md) walks you through the setup.

### Install

```bash
curl -sSfL https://raw.githubusercontent.com/lxc/incus-compose/main/install.sh | sh -s -- -b ~/.local/bin
```

Other ways to get it:

- **Archives:** [Releases page](https://github.com/lxc/incus-compose/releases)
- **Arch Linux:**
  [incus-compose-bin](https://aur.archlinux.org/packages/incus-compose-bin), or
  [incus-compose-git](https://aur.archlinux.org/packages/incus-compose-git) for
  builds from `main`
- **macOS:** `brew install tallica/tap/incus-compose`
  ([details](https://discuss.linuxcontainers.org/t/lazyincus-a-lazydocker-style-terminal-ui-for-incus/27283))
- **Windows:** [Installing on Windows](getting-started/windows.md)

### Run

Next to your `compose.yaml`:

```bash
incus-compose up -d     # create and start
incus-compose ps        # list the instances
incus-compose logs -f   # follow the logs
incus-compose down      # stop and remove, volumes stay
```

## Community

- **Questions and discussion:**
  [discuss.linuxcontainers.org](https://discuss.linuxcontainers.org)
- **Bugs and feature requests:**
  [GitHub issues](https://github.com/lxc/incus-compose/issues/new)
- **Fixes and new features** are welcome. Please read the
  [contributing guidelines](https://github.com/lxc/incus-compose/blob/main/CONTRIBUTING.md)
  first.
