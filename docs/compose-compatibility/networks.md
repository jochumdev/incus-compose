# Networks

Supported:

- [OVN and bridge networks](#network-drivers-ovn-and-bridge), chosen for you
- [networks that exist already](#external-networks), of Incus, the host or
  another project
- [static addresses](#static-ip-assignment), [MAC addresses](#mac-address) and
  [extra names](#network-aliases) per service
- `ipam.config` with `subnet` and `gateway`, one for IPv4 and one for IPv6
- `internal`, for a network without a way out
- [firewall rules](#network-acls) between networks
- any Incus option, with [`x-incus`](../extras.md#networks)

_`ipam.config` since v1.3.4_

Not supported: `network_mode` other than `none`, and `driver_opts`.

## Network Drivers (OVN and Bridge)

A new project gets OVN networks when the Incus server has OVN set up and is
version 7.5 or newer, or 7.0.2 LTS. Otherwise it gets bridges. An existing
project keeps what it has.

To choose yourself:

```yaml
x-incus-compose:
  network:
    driver: ovn # auto (default), ovn or bridge
    uplink: incusbr0 # for OVN
```

`--network-driver` and `--network-uplink` on `up` do the same. A single network
can have its own uplink:

```yaml
networks:
  backend:
    x-incus-compose:
      uplink: incusbr1
```

A project has either OVN networks or bridges, never both.

_Since v1.4.0_

### Bridges on a server with OVN

> **Warning:** The shared [ic-dns](../dns.md) is on an OVN network there, and a
> bridge cannot reach it. A project with `driver: bridge` needs an ic-dns of its
> own, or none.

```yaml
x-incus-compose:
  network:
    driver: bridge
  dns:
    scope: project # or disabled: true
```

With `scope: project`, also set `dns.network` if the project does not use the
`default` network.

### Bridges on a cluster

A bridge is created on every online member, but it does not connect them. So a
service with one replica runs, with its volumes, on the member you are connected
to. For a project that spans members use OVN.

_Since v1.4.0_

## External Networks

With `external: true` a network that exists is used. incus-compose never creates
or deletes it, and `up` fails when it is missing.

```yaml
networks:
  shared:
    external: true
    name: alpha:dns
```

What `name:` can be:

| `name:`     | Uses                                                                   |
| ----------- | ---------------------------------------------------------------------- |
| `alpha:dns` | the network `dns` of the compose project `alpha`                       |
| `incusbr0`  | this network of Incus                                                  |
| `br0`       | this bridge or interface of the host, even if Incus does not manage it |
| not set     | the network with the name in the compose file                          |

Use the `project:network` form for other projects. It keeps working when the
name is so long that it [becomes a hash](differences.md#network-naming).

> **Warning:** Bridges like `incusbr0` cannot be used in a project with OVN
> networks. On a server with OVN,
> [set `driver: bridge`](#bridges-on-a-server-with-ovn) for the project. To
> connect OVN networks of two projects, use [ACLs](#network-acls).

With the shared ic-dns, incus-compose connects it to an external OVN network,
and does not change the network otherwise. If that network has an ACL that
rejects outgoing traffic, allow port 53 (UDP and TCP) to ic-dns there.

_Since v1.0.0_. `name:` since v1.2.0, `project:network` since v1.3.0, unmanaged
networks of the host since v1.3.5, ic-dns on external OVN networks since v1.5.0.

## Automatic DHCP Ranges

When you give a network an address, incus-compose keeps a part of it free for
static addresses and lets DHCP use the rest:

| Subnet             | Static         | DHCP             |
| ------------------ | -------------- | ---------------- |
| /24                | `.1-.63`       | `.64-.254`       |
| /16                | `.0.0-.63.255` | `.64.0-.255.254` |
| /28                | `.1-.3`        | `.4-.14`         |
| IPv6, bridges only | `::0-::ff`     | `::100-::ffff`   |

Set `ipv4.dhcp.ranges` or `ipv6.dhcp.ranges` in `x-incus` to choose the range
yourself. Networks that exist already are not changed.

_Since v1.0.0_

## NIC Order

A service has one interface per network. The network with the highest `priority`
is `eth0`, and networks with the same priority are sorted by name:

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    networks:
      backend: # eth1
      frontend: # eth0
        priority: 10

networks:
  backend:
  frontend:
```

The order is set when the instance is created.

_Since v1.4.2_

## Static IP Assignment

The network needs an address of its own, and the static address should be
outside its [DHCP range](#automatic-dhcp-ranges):

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    networks:
      frontend:
        ipv4_address: 10.100.0.2
        ipv6_address: fd42:abc::2

networks:
  frontend:
    x-incus:
      ipv4.address: 10.100.0.1/24
      ipv6.address: fd42:abc::1/64
```

A static address is for a service with one replica.

_Since v1.0.0_

## Internal networks

`internal: true` removes the way out, so services on it reach only each other:

```yaml
networks:
  backend:
    internal: true
```

To do that for a single service, set `x-incus-compose.internal: true` where it
uses the network. When a service is on several networks and one should not be
its way out, use `gateway: false`:

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    networks:
      frontend:
      storage:
        x-incus-compose:
          gateway: false
```

_Since v1.1.0_. `gateway: false` since v1.2.0.

## MAC Address

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    networks:
      frontend:
        mac_address: 00:16:3e:aa:bb:cc

networks:
  frontend:
```

Set on the service itself, `mac_address` is for its [first network](#nic-order).
If both are set there, they have to be the same.

> **Warning:** All replicas get the same address, so use it only for a service
> with one.

_Since v1.4.2_

## Network Aliases

`aliases` give a service more names on a network:

```yaml
services:
  db:
    image: docker.io/postgres:16-alpine
    networks:
      default:
        aliases:
          - db.mydomain.lan
```

An alias belongs to one instance. When a service has more, only the first one
gets it. The name of the service covers all of them.

_Since v1.1.0_

## Network ACLs

On OVN, services reach others on the same network and the outside, but not other
networks. On a bridge there is no such limit. Rules of your own go into
`x-incus-compose.acl`:

```yaml
networks:
  frontend:

  backend:
    x-incus-compose:
      acl:
        ingress:
          - from: frontend
            ports: ["5432"]
```

See [Extras - Network ACLs](../extras.md#network-acls) for everything you can
write there.

_Since v1.4.0_
