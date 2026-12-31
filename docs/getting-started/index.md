# Getting Started

incus-compose is a drop-in replacement for `docker compose` that runs your
existing `compose.yaml` files on Incus.

## Prerequisites

- An Incus server, on this machine or another one: version 7.5 or newer, or
  7.0.2 LTS
- The `incus` client on your machine
- To [build images](../builds.md): `buildah`, `podman` or `docker`

### Incus must listen on the network (required)

Set this once on the server, even if you use Incus only locally:

```bash
incus config set core.https_address=:8443
```

incus-compose needs it for two things: Incus copies
[cached images](#image-caching) from project to project over the network, and
[ic-healthd](../healthd.md) connects to it. To listen on one address only, use
`10.0.0.5:8443` instead of `:8443`.

## Installation

### Install script (recommended)

```bash
curl -sSfL https://raw.githubusercontent.com/lxc/incus-compose/main/install.sh | sh -s -- -b ~/.local/bin
```

The script downloads the release for your system and compares its checksum. In a
directory of your own, as here,
[`self-update`](../cli-reference/extensions/index.md#self-update) works too. For
all users of the machine:

```bash
curl -sSfL https://raw.githubusercontent.com/lxc/incus-compose/main/install.sh | sudo sh -s -- -b /usr/local/bin
```

To get a certain version, add its tag at the end, for example `v1.5.2`.

### Binary

Every release has archives for Linux, macOS and Windows on the
[Releases page](https://github.com/lxc/incus-compose/releases). On macOS and
Windows, incus-compose works with an Incus server on a Linux machine, see
[Installing on Windows](windows.md).

### Source

```bash
go install github.com/lxc/incus-compose/cmd/incus-compose@latest
```

A binary built this way uses the `latest` sidecar images. To work on
incus-compose itself, see [Developer](../developer/index.md).

## Your first project

Create a directory with this `compose.yaml`:

```yaml
services:
  db:
    image: docker.io/postgres:18-alpine
    environment:
      POSTGRES_PASSWORD: example
    volumes:
      - pgdata:/var/lib/postgresql
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres"]
      interval: 5s

  web:
    image: docker.io/nginx:alpine
    ports:
      - "8080:80"
    depends_on:
      db: { condition: service_healthy }

volumes:
  pgdata:
```

Start it:

```bash
incus-compose up -d
```

and open `http://localhost:8080`, or the address of your Incus server.

```bash
incus-compose list             # what is there, and is it healthy?
incus-compose logs -f          # follow the logs
incus-compose exec db psql -U postgres

incus-compose down             # remove the instances, the data stays
incus-compose down --project   # remove everything, the data too
```

### What `up` does

```mermaid
flowchart TD
    S([incus-compose up]) --> P["create the Incus project,<br/>named after your directory"]
    P --> HD{"any healthcheck, restart policy,<br/>or service_healthy dependency?"}
    HD -->|yes| SC[start the ic-healthd sidecar]
    HD -->|no| IMG
    SC --> IMG{"image already in the cache?"}
    IMG -->|yes| CP[copy it into the project]
    IMG -->|no| PULL["pull from the registry,<br/>store it in the cache"]
    PULL --> CP
    CP --> NV[create networks and volumes]
    NV --> INST["create and start instances<br/>in dependency order"]
    INST --> WAIT["wait for service_healthy<br/>dependencies to report healthy"]
```

The sidecar [ic-healthd](../healthd.md) runs the health checks and restarts what
fails. `up` waits for it wherever `service_healthy` is used. If something about
health or restarts looks wrong,
[look there first](../healthd.md#debugging-ic-healthd).

### Every instance has an address

```bash
$ incus-compose list
+----------+---------+---------------+--------------------------+---------+---------+--------------+
|   KIND   |  NAME   |  INCUS_NAME   |          IMAGE           | STATUS  | HEALTH  |  ADDRESSES   |
+----------+---------+---------------+--------------------------+---------+---------+--------------+
| network  | default | ic-wsxnuht7zt |                          | Exists  |         |              |
+----------+---------+---------------+--------------------------+---------+---------+--------------+
| instance | app     | app-1         | docker.io/node:20-alpine | Running | Unknown | 10.210.241.3 |
|          +---------+---------------+--------------------------+---------+---------+--------------+
|          | web     | web-1         | docker.io/nginx:alpine   | Running | Unknown | 10.210.241.2 |
+----------+---------+---------------+--------------------------+---------+---------+--------------+
```

From the machine Incus runs on you can use it directly, without publishing a
port: `curl http://10.210.241.2`.

### Every project is its own

A compose project gets an Incus project with its own instances, networks and
volumes. It is named after the directory, or with `-p`:

```bash
incus-compose -p testing up -d
```

## Settings for Incus

Keep what belongs to Incus in a `compose.incus.yaml` next to your
`compose.yaml`. It is loaded automatically, and the original file stays as it
is:

```yaml
# compose.incus.yaml
services:
  web:
    ports: !reset [] # reach it by its address instead
    networks:
      default:
        ipv4_address: 10.131.32.17

networks:
  default:
    x-incus:
      ipv4.address: 10.131.32.1/24
```

See [Extras](../extras.md) for what is possible.

## Image Caching

Images are pulled into the Incus project `incus-compose-cache` and copied from
there into your projects. So the first `up` takes a while, and the next ones, in
any project, do not need the registry. The cache stays when you remove a
project.

To use another project, or none, set
[`--image-cache`](../cli-reference/index.md#disabling-the-cache).

## Local vs Remote Incus

incus-compose uses your Incus remotes. `--remote`, or `INCUS_REMOTE`, chooses
another one than the default.

```bash
incus-compose --remote homeserver up -d
```

Two things depend on where the server is:

|                                    | Server on this machine     | Server elsewhere                                                   |
| ---------------------------------- | -------------------------- | ------------------------------------------------------------------ |
| Bind mounts                        | work                       | need [`seed`](../extras.md#volume-seeding), which copies the files |
| Health checks over the Unix socket | need an address, see below | -                                                                  |

A bind mount is opened by the server, so the path has to exist there. If it
does, and you mean that path, see
[Remote bind mounts](../extras.md#remote-bind-mounts).

### HTTPS Remote (for remote servers and health checks)

ic-healthd connects to Incus over HTTPS. With an HTTPS remote it finds the
address by itself, also when the server is this machine. Over the Unix socket it
needs a `core.https_address` with a host in it, such as `10.0.0.5:8443`, or
[`--healthd-incus`](../healthd.md#network-configuration).

To add a remote, create a token on the server:

```bash
incus config trust add my-laptop
```

and use it on your machine:

```bash
incus remote add homeserver <address of the server>
incus remote switch homeserver
incus list --all-projects # test it
```

### Project-restricted certificate (shared servers)

On a shared server, a user can get a certificate that is restricted to some
projects. It cannot create projects or trust tokens, so an admin prepares the
server:

```bash
# The project, with the marks incus-compose would otherwise set on it
incus project create myapp \
  -c user.incus-compose.managed=true \
  -c user.healthcheck.enabled=true

# The image cache, and the global project holding the locks and the tools
# volume, both here one per tenant
incus project create myapp-cache
incus project create myapp-global

# The certificate, restricted to those three
incus config trust add myapp-ci --restricted --projects myapp,myapp-cache,myapp-global
```

The user names the cache and the global project, and uses a bridge the admin
made as an
[external network](../compose-compatibility/networks.md#external-networks):

```bash
incus-compose --image-cache myapp-cache --global-project myapp-global up
```

```yaml
services:
  web:
    image: docker.io/library/nginx
    networks:
      - lan

networks:
  lan:
    external: true
    name: incusbr0
```

Several users can share one global project. They then see each other's locks.

With such a certificate incus-compose

- does not start ic-healthd and ic-dns, since both need a trust token. The admin
  can run an ic-healthd for the project, and the user connects to it with
  [`--external-healthd`](../healthd.md#using-your-own-healthd)
- does not write the names of services to a bridge it may not edit
- tells you what to ask the admin for when something is missing

**With OVN** the project can have networks of its own. The admin creates it with
`-c features.networks=true`. The user names the uplink with `--network-uplink`,
unless there is only one. To offer just one, the admin adds:

```bash
-c restricted=true \
-c restricted.networks.uplinks=<uplink> \
-c restricted.containers.lowlevel=allow # incus-compose sets raw.lxc
```

_Since v1.4.2_

## Next Steps

- [Compose Compatibility](../compose-compatibility/index.md) - what is
  supported, and what works a little differently
- [Extras](../extras.md) - what Incus adds
- [CLI Reference](../cli-reference/index.md) - all commands
- [Terminology](../terminology.md) - the words of Compose, Incus and
  incus-compose
- [Why Incus?](../why-incus.md) - when it is a good choice
