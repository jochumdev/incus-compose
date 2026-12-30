# incus-compose

[![CI](https://github.com/lxc/incus-compose/actions/workflows/test-e2e.yml/badge.svg?branch=main)](https://github.com/lxc/incus-compose/actions/workflows/test-e2e.yml?query=branch%3Amain)
[![Coverage 75%](https://img.shields.io/badge/coverage-75%25-yellow)](https://github.com/lxc/incus-compose/actions/workflows/test-e2e.yml)

A drop-in replacement for `docker compose` that runs your `compose.yaml` on
[Incus](https://linuxcontainers.org/incus/) - with the full Incus API available
as an escape hatch when you need more than the Compose spec covers.

```yaml
services:
  db:
    image: docker.io/postgres:18-alpine
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres"]
    deploy:
      resources:
        limits:
          cpus: "2"
          memory: 2G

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
incus-compose up
```

A plain compose file, running unchanged.

## Demos

- [backup in action](https://asciinema.org/a/1263992)
- [30-service dependency graph, 30 parallel workers](https://asciinema.org/a/1260145)
- [Immich - a full photo-management stack](https://asciinema.org/a/1259458)

## Why incus-compose?

Point it at the `compose.yaml` you already have and run it against Incus instead
of Docker.

- Use existing `docker-compose.yml` files unchanged - no rewrite, no new format
  to learn
- Windows, macOS, and Linux clients drive a remote Incus host over HTTPS - no
  Docker Desktop, no WSL, no local VM
- Pull Docker/OCI images directly from docker.io, ghcr.io, and other registries
  via Incus's native OCI registry support

New to Incus? See [Why Incus?](https://incus-compose.org/compose/why-incus) for
what the platform brings over a classic OCI engine setup.

## Features

**Drop-in.** All the commands you know - `up`, `down`, `start`, `stop`,
`restart`, `pause`, `logs`, `exec`, `cp`, `top`, `ps`, `config`, `build` -
parsing via compose-go with `.env` interpolation, profiles, `depends_on`,
secrets, and configs. See the
[CLI reference](https://incus-compose.org/compose/cli-reference) and the
[compatibility matrix](https://incus-compose.org/compose/compose-compatibility).

**Operable.** Health checks, restart policies, and `depends_on: service_healthy`
ordering via the `ic-healthd` sidecar; scaling with `up --scale`; project
isolation; live progress for pulls and lifecycle. See
[Health Checking](https://incus-compose.org/compose/healthd).

**Fast images.** OCI pulls from any registry, a two-stage cache that survives
`down`/`up` and dodges rate limits, and local builds via Podman/Docker. See
[Builds](https://incus-compose.org/compose/builds).

**Air-gapped ready.** `pull` is the only command that needs a registry, so a
project pulls on a connected machine and runs on a disconnected one;
`--pull never` makes that a guarantee rather than a hope, and the sidecar and
one-off helper images point at your own mirror like any other. See
[Air-gapped and Proxied Installs](https://incus-compose.org/compose/air-gapped).

**Real networking and storage.** Bridge networks with static IPs, port
publishing via proxy devices or kernel NAT, volumes with UID/GID shifting,
seeded bind mounts, and per-volume pool placement.

**Incus-native when you want it.** Every instance, network, and volume option
passes straight through via `x-incus`; `x-incus-compose` adds devices (GPU, USB,
raw disk), project-wide resource limits, and healthd tuning. See
[Extras](https://incus-compose.org/compose/extras).

**Extensions.** `incus-compose backup` snapshots a project's data volumes into a
backup project - create, list, verify, restore, and prune - so a stack's state
survives the project itself, and `incus-compose port-forward` forwards a local
TCP port into an instance, published or not. See
[backup](https://incus-compose.org/compose/cli-reference/extensions/backup) and
[port-forward](https://incus-compose.org/compose/cli-reference/extensions#port-forward).

## Quick Start

Requires Incus 7.0.2 (LTS, unreleased) or 7.5+ (unreleased), `podman` or
`docker` for image building and an Incus https remote (needed for
healthchecking) with OCI registries added. See
[Getting Started](https://incus-compose.org/compose/getting-started) for the
full setup walkthrough.

Install the latest release:

```bash
curl -sSfL https://raw.githubusercontent.com/lxc/incus-compose/main/install.sh | sh -s -- -b ~/.local/bin
```

Or grab a prebuilt archive from the
[Releases Page](https://github.com/lxc/incus-compose/releases).

On Arch Linux, install
[incus-compose-bin](https://aur.archlinux.org/packages/incus-compose-bin) (or
[incus-compose-git](https://aur.archlinux.org/packages/incus-compose-git) for
builds from `main`) from the AUR.

On Mac you may use `brew install tallica/tap/incus-compose` see:
https://discuss.linuxcontainers.org/t/lazyincus-a-lazydocker-style-terminal-ui-for-incus/27283
.

Then point it at your existing `compose.yaml`:

```bash
# Start services
incus-compose up -d

# View logs
incus-compose logs -f

# List running services
incus-compose list

# Stop and remove
incus-compose down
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
- **[Why Incus?](https://incus-compose.org/compose/why-incus)** - What Incus
  brings over a classic OCI engine setup
- **[Changelog](CHANGELOG.md)** - what changed since 0.0.1-beta1

### Examples

The files and their descriptions are in [examples](examples/).

## Support and community

The following channels are available for questions and discussion around
incus-compose.

### Bug reports

You can file bug reports and feature requests at:
[`https://github.com/lxc/incus-compose/issues/new`](https://github.com/lxc/incus-compose/issues/new)

### Community support

Community support is handled at:
[`https://discuss.linuxcontainers.org`](https://discuss.linuxcontainers.org)

## Contributing

Fixes and new features are greatly appreciated. Make sure to read our
[contributing guidelines](CONTRIBUTING.md) first!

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
