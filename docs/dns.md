# DNS (ic-dns)

`ic-dns` is the sidecar that answers for your services: `db` finds the database,
in every project, without any setup. It reads the names and addresses from the
Incus API and follows its events, so scaling or restarting a service shows up
right away.

It is on by default. `up` starts it, gives the project its own zone,
`<project>.incus`, and points every instance at it. Turn it off with
`up --no-dns` or `x-incus-compose.dns.disabled: true`.

_Since v1.4.0_

```mermaid
flowchart LR
    API["Incus API<br/>and events"] -->|"keeps the zones current"| DNS["ic-dns"]
    CLIENT["client instance"] -->|"1. web?"| DNS
    DNS -->|"2. 10.90.190.10"| CLIENT
    CLIENT -.->|"3. connects directly"| WEB["web instance<br/>10.90.190.10"]
```

## Names an instance answers to

| Name                                   | Comes from                                            | Answers with                  |
| -------------------------------------- | ----------------------------------------------------- | ----------------------------- |
| `<instance>.<zone>`                    | the instance, such as `web-1`                         | its addresses                 |
| `<service>.<zone>`                     | the service, or the label `user.label.dns.service`    | the addresses of all replicas |
| `<alias>.<zone>`, or any absolute name | `aliases` in the compose file, or the label `aliases` | a CNAME to the instance       |
| reverse lookup of an address           | every address on the instance's networks              | the name of the instance      |

Inside a project the short name is enough: `db` works as well as
`db.shop.incus`.

## Configuration

```yaml
x-incus-compose:
  dns:
    zone: shop.example.org
    forwarders:
      - 1.1.1.1
      - 8.8.8.8

services:
  web:
    image: docker.io/nginx:alpine
    networks:
      default:
        aliases:
          - api.shop.example.org
```

| Key              | Default               | Description                                                                                                  |
| ---------------- | --------------------- | ------------------------------------------------------------------------------------------------------------ |
| `disabled`       | `false`               | No sidecar and no DNS settings for this project, like `--no-dns`                                             |
| `scope`          | `global`              | `global` shares one sidecar in the Incus project `incus-compose`; `project` gives this project its own       |
| `zone`           | `<project>.incus`     | The zone of this project                                                                                     |
| `forwarders`     | `/etc/resolv.conf`    | Where other names are looked up: `ip`, `ip:port` or the path of a `resolv.conf`                              |
| `network`        | the project's network | Network the sidecar is attached to                                                                           |
| `ipv4_address`   | automatic             | Static IPv4 address of the sidecar                                                                           |
| `ipv6_address`   | automatic             | Static IPv6 address of the sidecar                                                                           |
| `incus`          | detected              | URL the sidecar reaches Incus at. On a cluster, use a host name that resolves to all members. _Since v1.5.3_ |
| `x-incus`        | -                     | Raw Incus instance config for the sidecar, such as `limits.memory`. _Since v1.5.3_                           |
| `no_metrics`     | `false`               | Turn off the Prometheus endpoint                                                                             |
| `allow_transfer` | none                  | CIDRs that may ask for a [zone transfer](#zone-transfers-axfr-ixfr). Also opts this project's zone in        |
| `transfer`       | `false`               | Opt this project's zone in to transfers when the shared sidecar already allows them                          |

> **Warning:** On an OVN-capable Incus server, the shared `global` `ic-dns`
> sidecar runs on the OVN `icompose0` network and reaches project networks via
> OVN network peering. Instances on `bridge` networks (such as custom bridges
> with `x-incus-compose.network.driver: bridge` or external bridges like
> `incusbr0`) cannot reach `icompose0`, so mixing the global OVN `ic-dns` with
> bridge networks leaves DNS unreachable. Bridge projects on an OVN server must
> either run a dedicated sidecar (`scope: project`, plus `network:` when not
> using `default`) or disable `ic-dns` (`disabled: true` / `--no-dns`) to use
> the bridge's built-in `dnsmasq`.

## Split horizon: who asks matters

Not every instance can reach every other one, so `ic-dns` answers with what the
one asking can use:

- **Only shared networks.** You get the addresses on networks you share with the
  target.
- **Nothing else leaks.** For a name you cannot reach, the answer is `NXDOMAIN`,
  as if it did not exist.

```mermaid
sequenceDiagram
    participant ClientA as Client A (shares net1)
    participant ClientB as Client B (on net2)
    participant DNS as ic-dns
    participant Web as Web (on net1)

    Note over ClientA,Web: Client A shares net1 with Web
    ClientA->>DNS: Query A web.shop.incus
    DNS-->>ClientA: Answer: 10.90.1.10 (routable)
    ClientA->>Web: Connect to 10.90.1.10

    Note over ClientB,Web: Client B shares no network with Web
    ClientB->>DNS: Query A web.shop.incus
    DNS-->>ClientB: NXDOMAIN (fail-closed, no leak)
```

`ic-dns` knows who is asking from the
[client subnet](https://datatracker.ietf.org/doc/html/rfc7871) in the query,
which Incus's own dnsmasq adds when it forwards one, and otherwise from the
source address.

## Labels that configure DNS

The same settings exist as `user.label.dns.*` keys in Incus. Use them for
projects and instances that `incus-compose` does not manage:

| Key        | Set on   | Meaning                                                                                           |
| ---------- | -------- | ------------------------------------------------------------------------------------------------- |
| `scope`    | project  | Opts the project in (`global` or `project`)                                                       |
| `zone`     | project  | The full zone name, replacing `<project>.<suffix>`                                                |
| `ns`       | project  | Comma-separated NS names for the zone                                                             |
| `transfer` | project  | Opts the zone into AXFR and IXFR zone transfers (see [Zone Transfers](#zone-transfers-axfr-ixfr)) |
| `service`  | instance | An extra service name every replica carrying it answers to                                        |
| `aliases`  | instance | Comma-separated extra names, each created as a CNAME                                              |

```bash
incus project set shop user.label.dns.scope=global
incus project set shop user.label.dns.zone=shop.example.org
incus project set shop user.label.dns.transfer=true
incus config set web user.label.dns.service=api --project shop
incus config set web user.label.dns.aliases=alias1,me.example.com. --project shop
```

A name that ends in a dot is absolute, anything else belongs to the zone. With
the labels above, `web` in `shop` also answers to `alias1.shop.example.org` and
`me.example.com`.

Name your own name servers for a zone the same way:

```bash
incus project set shop user.label.dns.ns=ns1.example.org.,ns2.example.org.
```

## Which projects are served

The projects named with `--project` on the daemon. Without any, every project it
can see that carries the marker `user.label.dns.scope=global`, which `up` sets
for you.

## Zone transfers (AXFR / IXFR)

A secondary name server, such as BIND, PowerDNS or Knot DNS, can copy a zone and
serve it to the rest of your network.

```mermaid
sequenceDiagram
    participant Sec as Secondary DNS (BIND/PowerDNS)
    participant DNS as ic-dns (:53 TCP)
    participant Incus as Incus Fleet

    Note over Sec,DNS: Gate 1: Peer IP matches --allow-transfer CIDRs<br/>Gate 2: Project has user.label.dns.transfer=true
    Sec->>DNS: TCP AXFR / IXFR query for shop.example.org
    DNS->>DNS: Validate peer IP against allowlist & verify zone transfer enabled
    DNS-->>Sec: Stream zone records bracketed by SOA apex
    Note over Sec: Secondary loads complete zone with current serial
```

Both gates have to be open, or the request is `REFUSED`:

1. **The daemon** allows the address of the secondary with `--allow-transfer`.
   By default it allows nobody.
2. **The zone** is opted in with `user.label.dns.transfer=true` on its project.

In the compose file, `allow_transfer` opens both. With a sidecar that several
projects share, the others only need `transfer: true`.

Good to know:

- A transfer holds the **whole zone**, without the split horizon.
- Transfers use TCP. Requests over UDP are refused.
- Ask for the zone itself, such as `shop.example.org`, not for a name inside it.
- An IXFR request with an older serial gets the full zone.

## Managing the sidecar

```bash
incus-compose dns status             # state and addresses
incus-compose dns status --metrics   # with Prometheus metrics
incus-compose dns logs --follow
incus-compose dns up                 # create or recreate it
incus-compose --trace dns up         # the same, logging every event
incus-compose dns down
```

### dns status

```text
Status: ready
IPv4: 10.90.190.53
IPv6: fd42::53
```

| Option      | Default | Variable                           | Description                     |
| ----------- | ------- | ---------------------------------- | ------------------------------- |
| `--format`  | `text`  | `INCUS_COMPOSE_DNS_STATUS_FORMAT`  | `text` or `json`                |
| `--port`    | `9153`  | `INCUS_COMPOSE_DNS_HTTP_PORT`      | HTTP port to ask the sidecar on |
| `--metrics` | `false` | `INCUS_COMPOSE_DNS_STATUS_METRICS` | Include the Prometheus metrics  |

### dns logs

| Option           | Variable                        | Description    |
| ---------------- | ------------------------------- | -------------- |
| `--follow`, `-f` | `INCUS_COMPOSE_DNS_LOGS_FOLLOW` | Follow the log |

### dns up

| Option             | Variable                           | Description                                                        |
| ------------------ | ---------------------------------- | ------------------------------------------------------------------ |
| `--scope`          | `INCUS_COMPOSE_DNS_SCOPE`          | `global` or `project`. A scope the project already carries wins    |
| `--network`        | `INCUS_COMPOSE_DNS_NETWORK`        | Network the sidecar is attached to                                 |
| `--ipv4`, `--ipv6` | `INCUS_COMPOSE_DNS_IPV4`, `_IPV6`  | Static addresses of the sidecar                                    |
| `--incus`          | `INCUS_COMPOSE_DNS_INCUS`          | URL the sidecar reaches Incus at                                   |
| `--forward`        | `INCUS_COMPOSE_DNS_FORWARD`        | Where other names are looked up (repeatable)                       |
| `--suffix`         | `INCUS_COMPOSE_DNS_SUFFIX`         | What the zones end in, `incus` by default                          |
| `--ttl`            | `INCUS_COMPOSE_DNS_TTL`            | Seconds a client may keep an answer, 5 by default                  |
| `--listen`         | `INCUS_COMPOSE_DNS_LISTEN`         | Address for DNS, UDP and TCP, `:53` by default                     |
| `--http`           | `INCUS_COMPOSE_DNS_HTTP`           | Address for `/metrics`, `/health` and `/ready`, `:9153` by default |
| `--no-metrics`     | `INCUS_COMPOSE_DNS_NO_METRICS`     | Turn off the Prometheus endpoint                                   |
| `--project-marker` | `INCUS_COMPOSE_DNS_PROJECT_MARKER` | Project config `KEY=VALUE` that opts a project in                  |
| `--allow-transfer` | `INCUS_COMPOSE_DNS_ALLOW_TRANSFER` | CIDRs that may ask for a zone transfer                             |
| `--pull`           | `INCUS_COMPOSE_DNS_PULL`           | `always`, `missing`, `never` or `policy`                           |
| `--timeout`        | `INCUS_COMPOSE_DNS_TIMEOUT`        | Time to create and start it, 10s by default                        |

### dns down

| Option            | Variable                         | Description                                                     |
| ----------------- | -------------------------------- | --------------------------------------------------------------- |
| `--force`         | `INCUS_COMPOSE_DNS_DOWN_FORCE`   | Stop a shared sidecar without asking, even if others rely on it |
| `--volumes`, `-v` | `INCUS_COMPOSE_DNS_DOWN_VOLUMES` | Remove its data volume too                                      |
| `--timeout`       | `INCUS_COMPOSE_DNS_TIMEOUT`      | Time to stop it, 10s by default                                 |

## See Also

- [Networks](compose-compatibility/networks.md) - networks, static addresses and
  aliases
- [DNS Architecture & Daemon Internals](developer/dns.md) - how it works inside,
  and how to run the daemon yourself
