# Extras

The Compose spec covers what is portable across engines. Everything Incus can do
beyond it is reachable from the same compose file, through three escape hatches:

- **`compose.incus.yaml`** - an override file loaded automatically, so the
  upstream `compose.yaml` stays untouched.
- **`x-incus`** - passes any Incus config key straight through to the instance,
  network or volume it sits on. incus-compose does not interpret these.
- **`x-incus-compose`** - features incus-compose implements itself: custom
  builders, devices, volume placement and seeding, backups, healthd, networks
  and ACLs, and DNS.

For what the Compose spec itself supports, see
[Compose Compatibility](compose-compatibility/index.md).

## The Incus override file

If a `compose.incus.yaml` file exists next to the selected `compose.yaml`,
incus-compose loads it automatically as an additional Compose file. Use it for
Incus-specific overrides while keeping the upstream Docker Compose file
unchanged.

```text
compose.yaml
compose.incus.yaml
```

Example `compose.incus.yaml`:

```yaml
services:
  web:
    ports: !reset []
    x-incus:
      limits.memory: 512MiB

networks:
  default:
    x-incus:
      ipv4.address: 10.100.0.2/24
      ipv4.gateway: 10.100.0.1
```

Running with the base file also applies the Incus override when present:

```bash
incus-compose -f compose.yaml up
```

The override file follows normal Compose merge rules. For example, `!reset []`
clears a list from the base file.

## Per-remote pre and post files

You can define per-remote defaults and overrides in your platform's user
configuration directory (`~/.config/incus-compose/` on Linux,
`~/Library/Application Support/incus-compose/` on macOS,
`%LOCALAPPDATA%\incus-compose\` on Windows, or `$INCUS_COMPOSE_CONFIG_DIR`):

- `<remote>_pre.yaml` - loaded **before** the project's `compose.yaml` (provides
  defaults for `ic-healthd`, `ic-dns`, `x-incus`, etc.).
- `<remote>_post.yaml` - loaded **after** the project's `compose.yaml` and
  `compose.incus.yaml` (overrides project settings).

Example `~/.config/incus-compose/local_pre.yaml`:

```yaml
x-incus-compose:
  healthd:
    scope: global
    workers: 8
  dns:
    forwarders:
      - 1.1.1.1:53
      - 9.9.9.9:53
```

## x-incus

`x-incus` keys are passed verbatim to Incus and never interpreted by
incus-compose, so any option Incus accepts works the day Incus adds it.

### Instances

Any Incus instance config key can be set via the `x-incus` extension block on a
service definition. Keys are passed verbatim to the Incus instance config on
creation.

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    x-incus:
      limits.memory: 512MiB
      limits.cpu: "2"
      security.privileged: "true"
```

Any
[Incus instance option](https://linuxcontainers.org/incus/docs/main/reference/instance_options/)
is accepted.

### Networks

Any Incus network config key can be set via the `x-incus` extension block on a
network definition. Keys are passed verbatim to the Incus network config on
creation.

```yaml
networks:
  backend:
    x-incus:
      ipv4.address: 10.100.0.1/24
      ipv6.address: fd42:abc::1/64
      ipv4.dhcp.ranges: 10.100.0.100-10.100.0.200
```

Any
[Incus bridge network option](https://linuxcontainers.org/incus/docs/main/reference/network_bridge/)
is accepted.

### Volumes

Any Incus storage volume config key can be set via the `x-incus` extension block
on a volume definition. Keys are passed verbatim to the Incus volume config on
creation.

```yaml
volumes:
  data:
    x-incus:
      size: 10GiB
      block.filesystem: ext4
```

Any
[Incus storage volume option](https://linuxcontainers.org/incus/docs/main/reference/storage_volumes/)
is accepted.

The `x-incus` block also works inline on a volume entry, which is the only way
to set options on a **bind mount** (a bind's source is a path, not a named
volume):

```yaml
services:
  web:
    volumes:
      - type: bind
        source: ./html
        target: /usr/share/nginx/html
        x-incus:
          security.shifted: "false"
```

An inline `x-incus` block takes precedence over the matching named volume
definition. See
[Volume Permissions](compose-compatibility/differences.md#volume-permissions)
for `security.shifted`.

## x-incus-compose

These are implemented by incus-compose itself rather than passed through.

### Build

Set `x-incus-compose` inside a service's `build:` block to build an image using
the built-in `nix2container` builder or an external custom builder binary:

```yaml
services:
  cache:
    image: ghcr.io/nix-containers/images/valkey:latest
    build:
      x-incus-compose:
        builder: nix2container
        args:
          - github:nix-containers/images#valkey
```

| Key       | Description                                                                                                    |
| --------- | -------------------------------------------------------------------------------------------------------------- |
| `builder` | `nix2container` (built-in in-process builder) or an external builder executable name/path.                     |
| `args`    | Arguments passed to the builder (for `nix2container`, the first argument is the flake target such as `.#api`). |

See
[Builds - Custom Builders and nix2container](builds.md#custom-builders-and-nix2container)
for the external builder contract and full details.

### Devices

Attach raw Incus devices to a service's instances with the
`x-incus-compose.devices` block. Each named entry is passed to Incus verbatim;
the `type` key selects the device type and is required.

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    x-incus-compose:
      devices:
        gpu0:
          type: gpu
          gputype: physical
          pci: "0000:01:00.0"
        extra-disk:
          type: disk
          source: /dev/sdb
          path: /mnt/data
```

This is an escape hatch for device types incus-compose does not model natively
(`gpu`, `unix-char`, `usb`, ...). Compose-managed devices (`ports`, `volumes`,
`networks`) should use their native keys. Any
[Incus device](https://linuxcontainers.org/incus/docs/main/reference/devices/)
is accepted; keys collide by device name, so a raw device sharing a name with a
compose-managed one overrides it.

A `gpu` device's `id:` is the DRM ID (`incus info --resources`, under `GPU` ->
`DRM` -> `ID`, typically a small integer), not the `/dev/dri/cardN` or
`renderDNNN` filename - the device name fails with "Failed to detect requested
GPU device" otherwise.

A `unix-hotplug` device matches on `idVendor`/`idProduct` present on a device's
own udev attributes. It cannot reach a character device created several sysfs
levels below the matched USB node by a kernel driver that fans out into a
different subsystem - the DVB character devices a `dvb-usb` driver creates are
one such case. That case is accepted with no error, and the device simply never
appears in the instance.

_Since 1.0.0-beta.22_

### Volume pool

Set `x-incus-compose.pool` on a named volume to place it in a specific Incus
storage pool. Without this the client's default storage pool is used.

```yaml
volumes:
  data:
    x-incus-compose:
      pool: fast-ssd

services:
  app:
    image: docker.io/myapp:latest
    volumes:
      - data:/var/lib/app
```

To move an existing volume to a different pool, stop the project, then use
`incus storage volume move` via the `incus-compose incus` passthrough:

```bash
incus-compose stop
incus-compose incus storage volume move default/vol-library ext/vol-library
incus-compose start
```

Then update `x-incus-compose.pool` in your compose file and run
`incus-compose up --recreate` to reattach.

Volumes are stored with a `vol-` prefix. Long names are hashed, so
`my-very-long-volume-name` may become `vol-a1b2c3d4...`. A volume's `name:`
replaces the compose key under that prefix, see
[Volume Names](compose-compatibility/volumes.md#volume-names). An
[external volume](compose-compatibility/volumes.md#external-volumes) keeps its
own name. Use `incus storage volume list` to find the actual name before moving:

```bash
incus-compose incus storage volume list default
```

### Volume seeding

A bind mount is normally passed through: Incus attaches a disk device and
**incusd** resolves the source path on its own filesystem, so the files have to
be on the server. Set `x-incus-compose.seed: true` inline on the volume entry to
**copy** the source instead, which is how a bind mount works against a server
that is not your machine:

```yaml
services:
  web:
    image: docker.io/library/busybox:glibc
    volumes:
      - type: bind
        source: ./html
        target: /www
        read_only: true
        x-incus-compose:
          seed: true
```

The source is read by incus-compose, on the machine you run it from, and must
exist there. What happens next depends on what it is:

- **A directory** becomes a custom storage volume, filled from the directory on
  **every `up` and `start`**, overwriting matching files in the volume while
  leaving any other files there untouched.
- **A single file** is pushed into the instance on **every start**, while it is
  still stopped, overwriting what is there. Handy for a config or a key you want
  refreshed each time.

> **Warning:** Changed in v1.3.5. Directory volumes are now re-seeded on every
> `up`, overwriting matching files in the target. Earlier versions only seeded
> the volume when it was first created.

Seeding is a copy, in one direction. Nothing written inside the container comes
back out, so it does not replace a named volume for data you mean to keep.

Seeding is off by default: bind mounts are plain pass-through unless you ask.

_Since: v1.0.0_

### Remote bind mounts

Pass-through bind mounts are normally refused when the Incus server is on a
remote host, because the source path is resolved on the Incus server rather than
on the client machine. When the path already exists on the remote Incus host,
set `x-incus-compose.remote: true` inline on the volume entry (or pass the
global `--allow-remote-mounts` / `INCUS_COMPOSE_ALLOW_REMOTE_MOUNTS` flag) to
skip the same-host and local `os.Stat` checks:

```yaml
services:
  web:
    image: docker.io/library/busybox:glibc
    volumes:
      - type: bind
        source: /srv/shared/data
        target: /data
        read_only: true
        x-incus-compose:
          remote: true
```

_Since: v1.3.5_

### Cluster local storage override

Scaling a service (`deploy.replicas > 1`, `deploy.mode: global`, or placement
across multiple cluster members) on an Incus cluster whose storage pool is
member-local is rejected by default because storage volumes are not shared
across cluster members. Set `x-incus-compose.allow-local-storage: true` at the
top level or on an individual service (or pass `--allow-local-storage` /
`INCUS_COMPOSE_ALLOW_LOCAL_STORAGE`) to allow placement with member-local
storage and log a warning instead:

```yaml
x-incus-compose:
  allow-local-storage: true

services:
  web:
    image: docker.io/nginx:alpine
    deploy:
      mode: global
```

### Affinity and anti-affinity

On an Incus cluster, `x-incus-compose.placement` places a service relative to
other services: `affinity` puts its replicas on members that run the named
service, `anti-affinity` keeps them off those members. Placing a service by
properties of the members themselves is what
[`deploy.placement`](compose-compatibility/services.md#cluster-placement-deployplacement)
is for; the two combine, and rules only choose among the members the
`constraints` leave.

```yaml
services:
  db:
    image: docker.io/postgres:16
  cache:
    image: docker.io/valkey/valkey:alpine
  app:
    image: docker.io/nginx:alpine
    deploy:
      replicas: 3
    x-incus-compose:
      placement:
        affinity:
          - service: db
        anti-affinity:
          - service: cache
            soft: true
```

| Rule            | Hard (default)                                                    | `soft: true`                                           |
| --------------- | ----------------------------------------------------------------- | ------------------------------------------------------ |
| `affinity`      | Every replica runs on a member running the service, or `up` fails | Members running the service first, then the others     |
| `anti-affinity` | No replica runs on a member running the service, or `up` fails    | Members not running the service first, then the others |

- Replicas are spread round-robin over the resulting members. With several
  `affinity` rules, a member has to run all of the named services.
- Soft rules only order the members: `affinity` counts before `anti-affinity`,
  and an earlier rule before a later one.
- Hard `anti-affinity` wins over `affinity`: when the two leave no member, `up`
  fails.
- Services are placed in the order of their rules, which is independent of
  `depends_on`. A service that others name is placed first, without looking
  ahead at what they need; pin it with `constraints` when they are constrained.
- A named service that already runs is followed to, or avoided at, the member it
  runs on. Rules apply when an instance is created, which changing a service's
  rules does on the next `up`; otherwise nothing moves a running one.
- A named service running on a member its own `constraints` no longer allow is
  taken to be on the member it would be recreated on. Changing the constraints
  recreates it there on the next `up`; after changing a cluster member's labels,
  groups or roles instead, run `up --recreate`.
- Hard `affinity` to a service with 0 replicas fails, a soft one has no effect.
- A `mode: global` service with hard rules of its own runs one replica on each
  member they leave.
- Hard `anti-affinity` to a `mode: global` service without `constraints` is
  rejected, since it runs on every member. A soft one logs a warning.
- Rules that name an unknown service or the service itself, and `affinity` that
  forms a cycle, are rejected when the compose file is loaded.

A stack that uses a `bridge` network or a member-local storage pool is pinned to
one member; its rules are ignored with a warning. On a standalone server they
have no effect. A [`run`](cli-reference/exec-run-and-cp.md) one-off ignores the
rules of its service.

### Backup

Configure `incus-compose backup` with the top-level `x-incus-compose.backup`
extension:

```yaml
x-incus-compose:
  backup:
    pool: hdd

services:
  app:
    image: docker.io/nginx:alpine
    volumes:
      - data:/var/lib/app

volumes:
  data:
```

| Key           | Description                                                                                                               |
| ------------- | ------------------------------------------------------------------------------------------------------------------------- |
| `pool`        | Storage pool the backup copies live in. Defaults to the client's default pool; a separate disk is what makes them useful. |
| `meta_volume` | Volume holding the manifests and the locks. Defaults to `ic-backup-manifest`.                                             |

The key only has to be present, so an empty `backup:` is enough to opt in. See
[CLI Reference - backup](cli-reference/extensions/backup.md) for the commands.

### Healthd

Configure the ic-healthd sidecar with the top-level `x-incus-compose.healthd`
extension:

```yaml
x-incus-compose:
  healthd:
    scope: global
    incus: https://:8443
    network: :default
    workers: 128
    restart-workers: 32
    x-incus:
      limits.cpu: 2
      limits.memory: 256MiB

services:
  web:
    image: docker.io/nginx:alpine
```

| Key               | Description                                                                                                                                                                        |
| ----------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `scope`           | `global` (one shared daemon in the Incus `incus-compose` project, the default) or `project` (a sidecar of this project's own). Loses to a scope the Incus project already carries. |
| `incus`           | The Incus API URL healthd connects to. Defaults to the bridge gateway and the connection's port.                                                                                   |
| `network`         | `<project>:<network>` for a managed network, or a plain bridge name. Defaults to the bridge of the project the daemon runs in.                                                     |
| `workers`         | Health checks the daemon runs at once, over every project it watches. Default 128.                                                                                                 |
| `restart-workers` | Restarts it runs at once, over every project it watches. Default 32.                                                                                                               |
| `x-incus`         | Raw Incus instance config for the sidecar, e.g. `limits.*`.                                                                                                                        |
| `external`        | Use a healthd you run yourself; incus-compose neither creates nor looks one up.                                                                                                    |

`scope`, `incus` and `network` are also `--healthd-scope`, `--healthd-incus` and
`--healthd-network` on the CLI, which override the compose file. See
[Health Checking - Scope](healthd.md#scope-one-daemon-or-one-per-project) and
[Network Configuration](healthd.md#network-configuration).

With `scope: global` the daemon is shared, so the first project to bring it up
supplies `incus`, `workers`, `restart-workers` and `x-incus`; a later project
asking for something different is warned and ignored.

When this option is set, incus-compose does not create compose-managed Incus
network resources for service network attachments. Instances use the network
devices provided by the copied profile instead. Service-level static IP
assignments (`ipv4_address` / `ipv6_address`) are not supported in this mode
because incus-compose does not create explicit NIC devices.

### Network

Configure default network driver and uplink settings for the project with the
top-level `x-incus-compose.network` extension:

```yaml
x-incus-compose:
  network:
    driver: ovn
    uplink: incusbr0

services:
  web:
    image: docker.io/nginx:alpine
```

| Key      | Description                                                                                                                                                                                                                      |
| -------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `driver` | Network driver to use for project networks: `auto` (default, uses OVN if available on the Incus server, otherwise bridge), `ovn`, or `bridge`. Can also be set via `--network-driver` or `INCUS_COMPOSE_NETWORK_DRIVER` on `up`. |
| `uplink` | Uplink parent network to use for OVN networks (e.g. `incusbr0`). Applied to OVN networks that do not define their own uplink. Can also be set via `--network-uplink` or `INCUS_COMPOSE_NETWORK_UPLINK` on `up`.                  |

Individual networks can override the uplink using `x-incus-compose.uplink` (or
`x-incus-compose.parent`):

```yaml
networks:
  custom:
    x-incus-compose:
      uplink: my-uplink
```

### Network ACLs

Configure firewall rules on a compose network with the per-network
`x-incus-compose.acl` extension (requires Incus 7.5+ or 7.0.2 LTS):

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    networks:
      - frontend

  api:
    image: docker.io/myorg/api:latest
    networks:
      - frontend
      - backend

  db:
    image: docker.io/postgres:16-alpine
    networks:
      - backend

networks:
  frontend:

  backend:
    x-incus-compose:
      description: "internal database network"
      acl:
        default:
          ingress: reject # OVN only: allow, reject (default), or drop
          egress: reject  # OVN only: allow (default), reject, or drop
        ingress:
          - from: frontend
            ports: ["5432"]
          - from: billing:public
            ports: ["443/tcp"]
            description: "billing webhook callback"
        egress:
          - to: any
            ports: ["53/udp", "53/tcp", "443/tcp"]
```

When `acl` is present on a network, incus-compose creates an Incus Network ACL
with the same sanitized name as the network, attaches it via `security.acls`,
and deletes it on `down`. On OVN networks without an `acl` block, incus-compose
attaches a `<network>-default` ACL that allows intra-network (`@internal`) and
egress traffic while rejecting unsolicited ingress from other networks. When
`acl` is configured on an OVN network, `@internal` ingress and egress rules are
still added automatically unless a rule explicitly targets `@internal`.

| Rule Key      | Description                                                                                                                                                                                                                                                        |
| ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `from` / `to` | Source (`ingress`) or destination (`egress`): a compose network name, `<project>:<network>`, `any` (or omitted), a CIDR/IP/range, `@internal`/`@external` (OVN only), or `@ic-dns`.                                                                                |
| `ports`       | Port/protocol entries: `"5432"` (defaults to `tcp`), `"53/udp"`, `"8000-8010/tcp"`, `"*/icmp4"`, `"*/icmp6"`, `"*/tcp"`, `"*/udp"`. Multiple ports for the same protocol are combined into a single comma-separated rule; omitted matches all protocols and ports. |
| `action`      | `allow` (default), `reject`, `drop`, or `allow-stateless` (`reject`, `drop`, and `allow-stateless` require OVN).                                                                                                                                                   |
| `state`       | `enabled` (default), `logged`, or `disabled` (`logged` and `disabled` require OVN).                                                                                                                                                                                |
| `description` | Optional rule description. Defaults to an auto-generated `incus-compose:` description.                                                                                                                                                                             |

**Target resolution:**

- **OVN-to-OVN** (same-project or `<project>:<network>`): incus-compose creates
  mutual OVN network peers on both networks and compiles the rule subject to
  `@<network>/<peer>`. Both peers are removed on `down`.
- **Bridge** (when either network uses the bridge driver): incus-compose
  resolves the target network's allocated IPv4/IPv6 subnets (`ipv4.address` /
  `ipv6.address`).
- **`@ic-dns`**: incus-compose resolves the running ic-dns sidecar's global IPv4
  and IPv6 addresses to host CIDRs (`10.40.0.53/32`, or
  `10.40.0.53/32,fd42::53/128` when dual-stack), for global and project-scoped
  ic-dns, on OVN and bridge networks. With DNS disabled (`--no-dns` or
  `x-incus-compose.dns.disabled`) or no sidecar running, `up` logs a warning and
  omits the rule rather than allowing all destinations.

**Default actions:**

- Unmatched ingress defaults to `reject`; unmatched egress defaults to `allow`.
- Override the unmatched action on OVN networks via `acl.default.ingress` and
  `acl.default.egress` (`allow`, `reject`, or `drop`), which set
  `security.acls.default.ingress.action` and
  `security.acls.default.egress.action` on the network.
- incus-compose does not silently switch default actions when `acl` is
  configured. Instead, it logs a warning when `acl.egress` is empty and
  `acl.default.egress` is not `reject` or `drop`, or when `acl.ingress` is empty
  and `acl.default.ingress` is `allow`.

With `acl.default.egress: reject` (or `drop`), name lookups fail until an egress
rule allows DNS to ic-dns:

```yaml
networks:
  default:
    x-incus-compose:
      acl:
        default:
          egress: reject
        egress:
          - to: "@ic-dns"
            ports: ["53/udp", "53/tcp"]
```

Quote `"@ic-dns"`: `@` is a reserved indicator at the start of a plain YAML
scalar.

_Since: v1.4.0_

_Changed v1.4.3: @ic-dns target. _

### DNS

Configure the ic-dns sidecar with the top-level `x-incus-compose.dns` extension:

```yaml
x-incus-compose:
  dns:
    disabled: false
    scope: global
    zone: shop.example.org
    network: custom-net
    ipv4_address: 10.0.0.2
    ipv6_address: fd42::2
    no_metrics: false
    allow_transfer:
      - 192.168.1.0/24
    forwarders:
      - 1.1.1.1
      - 8.8.8.8

services:
  web:
    image: docker.io/nginx:alpine
```

| Key              | Description                                                                                                                                                                           |
| ---------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `disabled`       | Set to `true` to disable DNS sidecar creation and DNS configuration for the project. Equivalent to `--no-dns` on `up`.                                                                |
| `scope`          | `global` (one shared daemon in the Incus `incus-compose` project, the default) or `project` (a sidecar dedicated to this project).                                                    |
| `zone`           | Custom DNS zone domain for the project, replacing the default `<project>.incus`.                                                                                                      |
| `network`        | Network attachment for the DNS sidecar. Defaults to the project bridge/network.                                                                                                       |
| `ipv4_address`   | Static IPv4 address assigned to the DNS sidecar instance.                                                                                                                             |
| `ipv6_address`   | Static IPv6 address assigned to the DNS sidecar instance.                                                                                                                             |
| `no_metrics`     | Disable Prometheus metrics endpoint on the DNS sidecar.                                                                                                                               |
| `allow_transfer` | CIDR prefix(es) permitted to perform zone transfers (AXFR/IXFR). Configures `--allow-transfer` on the sidecar and automatically stamps `user.label.dns.transfer=true` on the project. |
| `transfer`       | Explicitly opt the project zone into transfers (`user.label.dns.transfer=true`) without configuring sidecar CIDRs (useful when sharing a global sidecar).                             |
| `forwarders`     | Upstream DNS server(s) (`ip`, `ip:port`, or `resolv.conf` path) for external domains. Defaults to the sidecar's `/etc/resolv.conf` when omitted or empty.                             |

See [DNS (ic-dns)](dns.md) for details on split-horizon resolution and DNS
configuration.
