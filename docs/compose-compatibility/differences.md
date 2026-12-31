# Behavioral Differences

Your compose file works the same in most places. This page collects where
incus-compose behaves a little differently, and why.

## Images

Image names work as usual: `nginx:alpine` is `docker.io/library/nginx:alpine`,
and `ghcr.io/myorg/app:v1` is taken as it is.

### Other registries and mirrors

`docker.io`, `ghcr.io`, `quay.io`, `mcr.microsoft.com`, `registry.gitlab.com`
and `codeberg.org` need no setup. Any other registry has to be an Incus remote.
A remote with one of the six names replaces its address, which is how you use a
mirror:

```bash
incus remote add --protocol oci registry.example.com https://registry.example.com
incus remote add --protocol oci docker.io https://docker-mirror.example.com
```

See [Air-Gapped and Proxied Setups](../air-gapped.md) for more on mirrors.

_Since v1.1.0_. Before, every registry had to be a remote.

### Registry logins

Logins come from the credentials helper of the Incus remote. It is the same kind
of helper `docker` uses, so one that has your logins works right away:

```bash
incus remote add --protocol oci ghcr.io https://ghcr.io \
  --credentials-helper docker-credential-pass
```

A registry that needs no setup needs a remote for this too, as in the example.

The login can also be part of the address,
`https://user:token@registry.example.com`. It is then stored as plain text in
`~/.config/incus/config.yml`. Either way Incus receives it as part of the image
URL, and writes that to its log at debug level.

_Since v1.3.0_

### Platforms

Without `platform:` you get the image for the architecture of the server. With
it, the image is pulled for that platform. On a cluster this also decides which
members can run the service.

Two services cannot use the same image name with different platforms.

_Since v1.3.0_

## Port Publishing

Published ports are Incus proxy devices: a process on the host forwards each
connection. For services with a lot of traffic you can use NAT in the kernel
instead:

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    ports:
      - published: "8081"
        target: "80"
        x-incus-compose:
          nat: true
```

```mermaid
flowchart LR
    HOST[host port 8080] --> D{"x-incus-compose.nat?"}
    D -->|"false, the default"| PX["Incus proxy device<br/>a process on the host"]
    D -->|true| NAT["nftables rule<br/>in the kernel"]
    PX --> C[container port 80]
    NAT --> C

    LO["127.0.0.1 on the host"] --> PX
    LO -.->|"not reachable"| NAT
```

> **Warning:** With `nat: true` the port does not answer on `127.0.0.1` of the
> host. Use another address of the host, or stay with the default.

A NAT port listens on IPv4 and IPv6, or only on `host_ip` when you set one:
`0.0.0.0` for IPv4 only, `"::"` for IPv6 only. IPv6 is left out when the network
of the service cannot do IPv6 NAT: OVN, macvlan and physical networks, routed
ones without a static IPv6 address, and bridges with `ipv6.address: none`.

_Since v1.1.0_

_Changed in v1.5.3_: a NAT port listens on IPv6 too, not only on IPv4.

### Ephemeral host ports

For a port without a host side, such as `"8888"`, a free port between 32768 and
60999 is picked. For a range like `"8000-8010:80"` it is one from the range.
[`port`](../cli-reference/inspect.md#port) tells you which.

The instance keeps its port until it is recreated. Then it usually gets the same
one, but not always.

If another program on the host already uses the port, the instance moves to a
free one when it starts, with a warning. With `nat: true` this is not noticed,
and the port goes to the instance.

_Since v1.5.0_

## Network Naming

Networks are named `{project}-{network}`, for example `myapp-frontend`, as long
as that has at most 13 characters. Longer names become `ic-{hash}`. This is a
limit of network interfaces. `incus-compose list` shows both names.

## Volume Permissions

A volume belongs to the user of the image, taken from `oci.uid` and `oci.gid`.
So a service that does not run as root can write to its volumes without a
`chown`.

For bind mounts this means that files on the host appear as files of that user.
Turn it off with `security.shifted`:

```yaml
services:
  web:
    volumes:
      - type: bind
        source: ./html
        target: /usr/share/nginx/html
        read_only: true
        x-incus:
          security.shifted: "false"
```

The files then keep the owner they have on the host, which usually shows as
`nobody` (65534) in the container.

_Since v1.0.0_

## External Volumes

As with `docker compose`, an external volume has to exist and is never removed
by `down --volumes`. Two things are different:

- It has to be in the Incus project of the compose project.
- `incus-compose down --project` deletes that Incus project, and the volume with
  it.

See [External Volumes](volumes.md#external-volumes).

## Instance Naming

Instances are named `{service}-{index}`: `web-1`, `web-2`, `web-3`. The project
is not part of the name, since each has an Incus project of its own.
`container_name` replaces the name, and gets the index appended when there is
more than one replica.

## DNS Resolution

Services find each other by name, as usual. The name of an instance works too:

| Name         | Answer                                        |
| ------------ | --------------------------------------------- |
| `database`   | the addresses of all instances of the service |
| `database-1` | the address of this instance                  |

The answers come from the sidecar [ic-dns](../dns.md). On bridge networks
incus-compose also writes the names into the network's own DNS server
(`raw.dnsmasq`), so they resolve there with `--no-dns` too.

> Setting `raw.dnsmasq` turns off AppArmor for the DNS server of that network,
> not for your containers. It still runs as an unprivileged user.

More names for a service come from [`aliases`](networks.md#network-aliases).

_Since v1.0.0_. ic-dns since v1.4.0.

## Environment Variables

`${VAR}` in a compose file is taken from the `.env` file, not from your shell.
`incus-compose -E` adds the shell's variables. See
[Environment Variables](../environment-variables.md#variables-in-your-compose-file).

## Config Output

`config` prints the same YAML as `docker compose config`. `config --format json`
keeps the `x-` blocks, since `x-incus` and `x-incus-compose` carry most of what
a script would look for:

```json
{
  "services": {
    "web": {
      "image": "docker.io/nginx:alpine",
      "x-incus": { "limits.cpu": "2" }
    }
  }
}
```

Two more details differ in the JSON: empty fields such as `command` are left out
instead of `null`, and keys are sorted by name.

_Since v1.2.0_
