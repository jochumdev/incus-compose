# incus-compose

[![CI](https://github.com/lxc/incus-compose/actions/workflows/main-status.yml/badge.svg?branch=main)](https://github.com/lxc/incus-compose/actions/workflows/main-status.yml?query=branch%3Amain)
[![Coverage 75%](https://img.shields.io/badge/coverage-75%25-yellow)](https://github.com/lxc/incus-compose/actions/workflows/test-e2e.yml)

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

New to Incus? [Why Incus?](https://incus-compose.org/compose/why-incus) explains
what it brings and which tasks `incus-compose` fits.

## Demos

- [Backup in action](https://asciinema.org/a/1263992)
- [30 services with dependencies, started by 30 parallel workers](https://asciinema.org/a/1260145)
- [Immich, a full photo management stack](https://asciinema.org/a/1259458)

## Features

- **Drop-in.** The commands you know, `.env` files, profiles, `depends_on`,
  secrets and configs, read by
  [compose-go](https://github.com/compose-spec/compose-go), the library
  `docker compose` uses too. See the
  [CLI reference](https://incus-compose.org/compose/cli-reference) and the
  [compatibility matrix](https://incus-compose.org/compose/compose-compatibility).
- **Health checks and restarts**, including `depends_on: service_healthy`. See
  [Health Checking](https://incus-compose.org/compose/healthd).
- **Made for remote servers.** Run the same file on
  [several servers, from any client](https://incus-compose.org/compose/why-incus#one-compose-file-many-servers-any-client).
  [`port-forward`](https://incus-compose.org/compose/cli-reference/extensions#port-forward)
  reaches ports you never published.
- **Images** from any OCI registry, cached on the server for all stacks, or
  [built](https://incus-compose.org/compose/builds) with `buildah`, `podman` or
  `docker`.
- **Networking and storage.**
  [Bridge and OVN networks](https://incus-compose.org/compose/compose-compatibility/networks)
  with static IPs and ACLs, and
  [volumes](https://incus-compose.org/compose/compose-compatibility/volumes) on
  the storage pool you choose.
- **Backups.**
  [`backup`](https://incus-compose.org/compose/cli-reference/extensions/backup)
  keeps restore points of your named volumes.
- **Air-gapped.** After one `pull`, `up --pull never` runs without a registry.
  See
  [Air-gapped and Proxied Installs](https://incus-compose.org/compose/air-gapped).
- **All of Incus.** `x-incus` passes any project, instance, network or volume
  option through, and `x-incus-compose` attaches devices such as GPUs, USB and
  raw disks. See [Extras](https://incus-compose.org/compose/extras).

## Quick Start

You need Incus 7.5 or newer, or 7.0.2 LTS,
[listening on the network](https://incus-compose.org/compose/getting-started#incus-must-listen-on-the-network-required).
[Getting Started](https://incus-compose.org/compose/getting-started) walks you
through the setup.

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
- **Windows:**
  [Installing on Windows](https://incus-compose.org/compose/getting-started/windows)

### Run

Next to your `compose.yaml`:

```bash
incus-compose up -d     # create and start
incus-compose ps        # list the instances
incus-compose logs -f   # follow the logs
incus-compose down      # stop and remove, volumes stay
```

## Quick Links

All docs: [incus-compose.org/compose](https://incus-compose.org/compose/)

- **[Getting Started](https://incus-compose.org/compose/getting-started)** -
  Install and run your first compose project
- **[CLI Reference](https://incus-compose.org/compose/cli-reference)** -
  Commands and options
- **[Compose Compatibility](https://incus-compose.org/compose/compose-compatibility)** -
  What works and what doesn't
- **[Air-gapped](https://incus-compose.org/compose/air-gapped)** - pull once
  connected, run disconnected
- **[Extras](https://incus-compose.org/compose/extras)** - `x-incus`,
  `x-incus-compose`, and the `compose.incus.yaml` override file
- **[Developer](https://incus-compose.org/compose/developer)** - the
  resource-first design behind incus-compose
- **[Why Incus?](https://incus-compose.org/compose/why-incus)** - what Incus
  brings and which tasks `incus-compose` fits
- **[Changelog](CHANGELOG.md)** - what changed since 0.0.1-beta1

### Examples

The files and their descriptions are in [examples](examples/).

## Community

- **Questions and discussion:**
  [discuss.linuxcontainers.org](https://discuss.linuxcontainers.org)
- **Bugs and feature requests:**
  [GitHub issues](https://github.com/lxc/incus-compose/issues/new)
- **Fixes and new features** are welcome. Please read the
  [contributing guidelines](CONTRIBUTING.md) first.

## Credits

incus-compose wouldn't be what it is without the people who tested it, filed
reports, and pushed on ideas along the way: @apetrov-dev, @bburky, @blurry,
@code-by-tanveer, @duskmoss, @edorgeville, @ishaan-jindal,
@jagadabi-tarun-meesho, @jochumdev, @kgoetz, @lrdecoder, @neitsab, @pikeas,
@PranavRaoUT, @pyrodogg, @rnmehta726, @Sagi, @stgraber, @tallica and @Tofil.

It also stands on a few libraries that make maintaining it far easier:

- [compose-spec/compose-go](https://github.com/compose-spec/compose-go) - parses
  and resolves the compose file
- [lxc/incus](https://github.com/lxc/incus) - the container/VM engine and Go
  client this all talks to
- [creativeprojects/go-selfupdate](https://github.com/creativeprojects/go-selfupdate) -
  powers `self-update`
- [dominikbraun/graph](https://github.com/dominikbraun/graph) - the `depends_on`
  dependency graph
- [bradleyjkemp/cupaloy](https://github.com/bradleyjkemp/cupaloy) - snapshot
  testing across the test suite

This project is inspired by
[@bketelsen](https://github.com/bketelsen/incus-compose). Some components are
adapted from [docker compose](https://github.com/docker/compose). The
`install.sh` script is adapted from
[golangci-lint](https://github.com/golangci/golangci-lint).

This project uses AI tools as development aids (drafting, iteration, reviews,
tests, and documentation). Everything done by these tools has been manually
reviewed.

Earlier development was on [Gitlab](https://gitlab.com/r3j0/incus-compose/).

## License

[Apache 2.0](LICENSE)

`internal/progress/` is derived from
[Docker Compose](https://github.com/docker/compose) `cmd/display/` (Copyright
Docker Compose CLI authors, Apache 2.0).
