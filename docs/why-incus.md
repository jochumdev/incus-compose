# Why Incus and incus-compose

[Incus](https://linuxcontainers.org/incus/) runs OCI application containers,
Linux system containers and virtual machines from one daemon with one REST API.
It is Apache-2.0 and developed in the open under the
[Linux Containers](https://linuxcontainers.org/) umbrella.

`incus-compose` is a drop-in replacement for `docker compose` that runs your
existing `compose.yaml` on it. You keep the file and the commands you know, and
your applications live next to your Linux machines and VMs. The file stays a
normal Compose file: Incus-specific settings can go into a `compose.incus.yaml`
next to it, which only `incus-compose` reads.

| You want to run                             | Use                                         |
| ------------------------------------------- | ------------------------------------------- |
| An application that ships as `compose.yaml` | `incus-compose up`                          |
| A Linux machine you log into and maintain   | `incus launch images:debian/trixie box`     |
| Something that needs its own kernel         | `incus launch images:debian/trixie --vm vm` |

## Why Incus

Containers, VMs, networks, storage, images and clustering come in one package,
and OCI images run directly on it.

| Incus brings                                   | Which means                                                       |
| ---------------------------------------------- | ----------------------------------------------------------------- |
| Application containers, system containers, VMs | One tool and one API for everything on the host                   |
| Unprivileged containers by default             | Root in a container is an ordinary user on the host               |
| Projects                                       | Stacks get their own volumes, limits and access                   |
| Storage pools                                  | Volumes live on ZFS, Btrfs, LVM, Ceph or LINSTOR                  |
| Managed networks                               | Bridges and OVN, with a fixed address per service if you want one |
| Remotes                                        | The same commands work on this machine and on a server elsewhere  |

## Why incus-compose

Incus manages single instances. `incus-compose` manages the stack, meaning
everything in one compose file:

- Services, networks, volumes, `.env`, profiles and `depends_on` from the file
  you already have
- Health checks and restart policies, including `depends_on: service_healthy`
- Builds from a Dockerfile straight into Incus, and an image cache shared by all
  projects
- An Incus project per stack, with DNS for its services
- Any other Incus option through [`x-incus`](extras.md#x-incus)

A compose file that does not run is a bug, unless the
[compatibility matrix](compose-compatibility/index.md) lists it.

## Where it fits well

### One compose file, many servers, any client

The `incus` and `incus-compose` clients run on Windows, macOS and Linux and talk
HTTPS to a Linux server. Running a stack needs nothing else on the client;
[building images](builds.md) needs `buildah`, `podman` or `docker` there.

Switch the remote and the same file runs on another server, at the same time if
you like. What differs goes into a second file:

```bash
incus-compose --remote prod up -d
incus-compose --remote dev -f compose.yaml -f compose.dev.yaml up -d
```

A [`compose.incus.yaml`](extras.md#the-incus-override-file) is merged after the
files you name, so it wins over `compose.dev.yaml`. To change something it sets,
use `compose.dev.incus.yaml`, which is picked up the same way and comes last.

It also works the other way round. The server does not care which client it
talks to or where the checkout lives, so a colleague or a CI runner can carry on
where you stopped:

```bash
# you, in ~/src/shop
incus-compose up -d

# later, a CI runner in /builds/42/shop
incus-compose up -d   # same files, nothing to recreate
```

```mermaid
flowchart LR
    subgraph C["same compose.yaml"]
        A["your laptop"]
        B["a colleague, or CI"]
    end

    subgraph P["remote: prod"]
        PS["project shop"]
    end

    subgraph D["remote: dev"]
        DS["project shop"]
    end

    A --> PS
    B --> PS
    A -->|"+ compose.dev.yaml"| DS
    B -->|"+ compose.dev.yaml"| DS
```

For that to hold:

- Run `up` from one client at a time.
- Use the same `.env` values, and the same
  [per-remote files](extras.md#per-remote-pre-and-post-files) if you have any.
- Set `name:` in the compose file if the checkout directories are named
  differently.
- Copy local files over with [`seed`](extras.md#volume-seeding). A plain bind
  mount only works on the machine Incus runs on.

While developing,
[`port-forward`](cli-reference/extensions/index.md#port-forward) reaches a port
you never published.

### Upgrades you can undo

Take a restore point first, and you have a way back:

```bash
incus-compose backup create --name pre-upgrade
# set the new tag
incus-compose up -d

# if it goes wrong, set the old tag again, then
incus-compose stop
incus-compose backup restore --name pre-upgrade
incus-compose up -d
```

[`backup create`](cli-reference/extensions/backup.md#backup-create) keeps its
copies in an Incus project of their own, so `down --project` does not touch
them. Bind mounts are not included. Keep what matters in a named volume.

### Self-hosted applications

Leave the upstream `compose.yaml` as it is and put your changes into a
[`compose.incus.yaml`](extras.md#the-incus-override-file) next to it. A new
upstream version is then a file you replace, not one you merge.

```yaml
# compose.incus.yaml
services:
  server:
    ports: !reset [] # reached by its own address instead
    networks:
      default:
        ipv4_address: 10.100.0.10/24

networks:
  default:
    x-incus:
      ipv4.address: 10.100.0.1/24

volumes:
  library:
    x-incus-compose:
      pool: hdd # photos on the big disks, the database stays on the default pool
```

The [examples](https://github.com/lxc/incus-compose/tree/main/examples) include
Immich, Gitea, Wiki.js and Caddy.

### CI and throwaway environments

Every project name is a separate copy of the stack, so parallel jobs do not
collide. `up` waits for `service_healthy` dependencies, `run` exits with the
status of the command, and `down --project` removes the stack with its volumes.
The shared image cache stays, so the next job does not pull again.

```bash
export INCUS_COMPOSE_PROJECT_NAME="ci-$JOB_ID"
trap 'incus-compose down --project' EXIT

incus-compose up -d
incus-compose run --rm --no-deps app npm test   # dependencies are already up
```

### Air-gapped environments

After one `pull`, `incus-compose` itself needs no internet.

```bash
incus-compose pull                 # while connected
incus-compose up -d --pull never   # air-gapped: never contacts a registry
```

`pull` also fetches `ic-healthd`, `ic-dns` and `ic-sleep`. Their tags carry the
`incus-compose` version, so `pull` again after an update of `incus-compose`.

Services with `build:` still need whatever their Dockerfile downloads.
[Air-gapped and Proxied Installs](air-gapped.md) covers that and registry
mirrors.

### Servers shared by several teams

A
[project-restricted certificate](getting-started/index.md#project-restricted-certificate-shared-servers)
lets a user reach only the projects an admin prepared for them, with the CPU and
memory limits the admin set. Such a certificate cannot start the sidecars. The
admin can run `ic-healthd` for the project; `ic-dns` is skipped, and so are
service names on a bridge the user may not edit.

### Hardware and clusters

- GPUs, USB devices and raw disks attach to a service as
  [Incus devices](extras.md#devices).
- On an Incus cluster,
  [`deploy.placement`](compose-compatibility/services.md#cluster-placement-deployplacement)
  and [affinity rules](extras.md#affinity-and-anti-affinity) choose the members.
  Scaling across members needs shared storage by default.

## Where something else fits better

- **You deploy to Kubernetes or a managed service** such as ECS or Cloud Run.
- **Your stack needs the Docker socket**, as with Traefik's Docker provider or
  caddy-docker-proxy. Those tools
  [do not discover Incus instances](compose-compatibility/services.md#labels),
  so `docker compose` is the right home for them. But we have
  [incus-templated](https://incus-compose.org/templated/): it turns instance
  labels into a Caddyfile, or any other config file you have a template for, and
  keeps it current as instances come and go. Its labels are its own, so yours
  need rewriting.
- **Your compose file needs `network_mode: host` or `service:`, or external
  secrets.** They are not supported, see
  [Networks](compose-compatibility/networks.md) and
  [Not Supported](compose-compatibility/index.md#not-supported-yet).
- **You are describing machines, not an application.** Keep those in `incus` or
  [incus-apply](https://github.com/abiosoft/incus-apply). For the odd service
  that needs a real init, `image: images:debian/trixie` boots a system
  container.

## Know before you start

- You need
  [Incus 7.5 or newer, or 7.0.2 LTS](getting-started/index.md#prerequisites),
  and it has to
  [listen on the network](getting-started/index.md#incus-must-listen-on-the-network-required)
  even when you only use it locally.
- Health checks and restarts come from the `ic-healthd` sidecar. By default one
  sidecar serves all projects, which saves a container per project. Its
  certificate is unrestricted, so a compromised sidecar means a compromised
  Incus server. [`scope: project`](healthd.md#choosing-project-scope) limits it
  to one project.
- Application containers are newer in Incus than system containers and have seen
  less production use.
- `incus-compose` is built for single servers, edge nodes and small clusters.
  Large clusters are untested.

## See Also

- [Getting Started](getting-started/index.md) - install and run your first
  project
- [Behavioral Differences](compose-compatibility/differences.md) - what works
  differently from `docker compose`
- [Terminology](terminology.md) - Compose, Incus and incus-compose terms
