# DNS Architecture & Daemon Internals (ic-dns)

How ic-dns turns Incus events into DNS answers, and how to run it by hand. What
it serves and how to configure it is in [DNS](../dns.md).

It is an [ievent](ievent/index.md) chain with one plugin of its own, `dns`:

```
incusd  ->  source  ->  debounce  ->  enricher  ->  dns  ->  http
```

A [log](ievent/log.md) position follows the enricher and one the end of the
chain. `--log TRACE` adds two around debounce.

| Path                       | What is in it                                               |
| -------------------------- | ----------------------------------------------------------- |
| `cmd/ic-dns/chain.go`      | The chain, and which projects are served                    |
| `cmd/ic-dns/dns/`          | The plugin: labels, records, zones, transfers, the listener |
| `cmd/ic-dns/dns/ecs_view/` | The engine that answers queries                             |

## Two Halves

```
events  ->  patch the records  ->  build a snapshot  ->  atomic store
                                                              |
query  ------------------------------------------------>  atomic load
```

**The work happens when something changes, not when a query arrives.** Every
answer is prepared in the snapshot, so a query costs three map lookups. It never
waits for Incus.

One goroutine writes the pointer to the snapshot, and all queries read it. That
is the only thing they share, so there is no lock.

Changes are collected for 150 ms before a new snapshot is published. The end of
a fleet read publishes at once.

**The engine only answers.** `ecs_view` knows nothing about Incus, and
`just boundary` makes sure of it.

The plugin owns its listener and the forwarder behind it. During a shutdown it
answers from the last snapshot while the chain drains.

## Who Is Asking

What a client may see depends on the networks it is on. All clients on the same
set of networks get the same answers, and such a set is called a view.

The client's address is the EDNS0 client subnet, when a resolver sent one along,
else the source of the query. Then:

1. Is it the address of an instance? It gets the view of that instance.
2. Is it in the subnet of known networks? It gets the names on these. So the
   host and other machines on a bridge can resolve too.
3. Otherwise the query is refused. There is no default view, since that would
   show one network's names to another.

Two projects with overlapping subnets can give out the same address. An address
claimed twice belongs to nobody, because picking one could show the wrong
network.

**Views span projects.** Two instances on a shared bridge see each other, also
from different projects and zones. That is why a snapshot is built for the whole
fleet and never per project.

## Names

| Name                | Is                                                                     |
| ------------------- | ---------------------------------------------------------------------- |
| `<instance>.<zone>` | Every instance                                                         |
| `<service>.<zone>`  | All replicas of a service. The compose service wins over `dns.service` |
| An alias            | A CNAME to the instance, from `dns.aliases`                            |

The zone is `<project>.<suffix>`, or what `dns.zone` says.

Labels on the project are the defaults for its instances. Three differ:

- `dns.ns` and `dns.transfer` belong to the zone, so only the project can set
  them. When two projects share a zone, their name servers are joined, and one
  `transfer` is enough.
- `dns.aliases` is not inherited, since every instance would claim the same
  name.

### Aliases

An alias is visible exactly where its target is. The CNAME and the addresses
behind it are prepared together, so it is as fast as any other name.

An alias that is already the name of an instance, a service, a zone or another
alias is dropped. DNS allows nothing next to a CNAME.

An alias outside every zone, such as `shop.example.com.`, gets a zone made up
for its parent. That zone is marked `Shadowing`: it answers the names it has and
forwards the rest, so `www.example.com` keeps working.

### Reverse Records

An address resolves back to its name in the same view. The reverse zone is the
`/24` or `/64` around the **address**, not the subnet of the network. A `/22`
bridge would otherwise make ic-dns responsible for a whole `/16`.

An address outside the subnets of its network has no reverse record. Such an
instance often has a public address, and the rest of that range is not ours.

## Zones For Other Servers

**Serials.** A zone's serial moves when its records do, and only then. It never
moves before the fleet was read once, because nothing is certain until then.

The serials are kept on disk in `--data-dir`. Everything else can be read from
Incus again, but a serial that goes backwards would confuse every secondary.

**Name servers** come from `dns.ns` alone. ic-dns cannot know its secondaries.

**Transfers** (AXFR, and IXFR as a full transfer) go through a plugin of their
own in front of the engine. A transfer has all names of a zone, whatever network
they are on, since the serial belongs to the zone and not to a view. So it
takes:

- TCP
- `dns.transfer` on the project
- an address in `--allow-transfer`

## Ready

`dns` never asks Incus. The enricher tells it about every instance, also about
those that disappeared while nobody was looking.

When the first full read is published, `dns` raises the event `dns/ready`. What
`/ready` reports is in [http](ievent/http.md).

## Running the daemon directly

`incus-compose up` creates and configures the sidecar. To run the daemon
yourself, use `ic-dns run` with these flags. Each can also be set as
`DNS_<NAME>`, for example `DNS_LISTEN`.

_Since v1.4.0_. `--http-token` since v1.5.2.

### Connecting To Incus

| Flag                   | Variable                               | Default              | Description                                                               |
| ---------------------- | -------------------------------------- | -------------------- | ------------------------------------------------------------------------- |
| `--incus`              | `INCUS_COMPOSE_DNS_INCUS`              |                      | URL of the Incus API                                                      |
| `--server-fingerprint` | `INCUS_COMPOSE_DNS_SERVER_FINGERPRINT` |                      | SHA-256 fingerprint of the server's certificate                           |
| `--token`              | `INCUS_COMPOSE_DNS_TOKEN`              |                      | One-time trust token                                                      |
| `--secrets-dir`        | `INCUS_COMPOSE_DNS_SECRETS_DIR`        | `/run/secrets`       | Where a token file is read from when `--token` is empty                   |
| `--data-dir`           | `INCUS_COMPOSE_DNS_DATA_DIR`           | `/var/lib/dns-incus` | Keeps the certificate, the zone serials and the last fleet read           |
| `--client-cert`        | `INCUS_COMPOSE_DNS_CLIENT_CERT`        |                      | Certificate to use instead of enrolling, needs `--client-key`             |
| `--client-key`         | `INCUS_COMPOSE_DNS_CLIENT_KEY`         |                      | Key for `--client-cert`                                                   |
| `--restricted`         | `INCUS_COMPOSE_DNS_RESTRICTED`         | `false`              | Refuse a certificate that is not restricted to `--project`                |
| `--use-remote`         | `INCUS_COMPOSE_DNS_USE_REMOTE`         | `false`              | Use the Incus CLI configuration when there is no certificate and no token |
| `--remote`             | `INCUS_REMOTE`                         |                      | The remote for `--use-remote`, empty means the default one                |

ic-healthd connects the same way, see
[Connecting To Incus](healthd.md#connecting-to-incus).

### What To Serve And Where

| Flag               | Variable                           | Default                       | Description                                                        |
| ------------------ | ---------------------------------- | ----------------------------- | ------------------------------------------------------------------ |
| `--project`        | `INCUS_COMPOSE_DNS_PROJECTS`       |                               | Projects to serve, empty means every marked one                    |
| `--project-marker` | `INCUS_COMPOSE_DNS_PROJECT_MARKER` | `user.label.dns.scope=global` | Project config `KEY=VALUE` that opts a project in                  |
| `--suffix`         | `INCUS_COMPOSE_DNS_SUFFIX`         | `incus`                       | Domain that every project's zone is under                          |
| `--listen`         | `INCUS_COMPOSE_DNS_LISTEN`         | `:53`                         | Address for DNS, UDP and TCP                                       |
| `--forward`        | `INCUS_COMPOSE_DNS_FORWARD`        |                               | Servers for all other names, empty refuses them                    |
| `--allow-transfer` | `INCUS_COMPOSE_DNS_ALLOW_TRANSFER` |                               | Networks (CIDR) that may transfer zones, empty allows nobody       |
| `--echo-subnet`    | `INCUS_COMPOSE_DNS_ECHO_SUBNET`    | `false`                       | Return the client subnet (RFC 7871) in answers                     |
| `--http`           | `INCUS_COMPOSE_DNS_HTTP`           | `:9153`                       | Address for `/metrics`, `/health` and `/ready`, empty turns it off |
| `--http-token`     | `INCUS_COMPOSE_DNS_HTTP_TOKEN`     |                               | Bearer token for the HTTP endpoints, empty leaves them open        |
| `--metrics`        | `INCUS_COMPOSE_DNS_METRICS`        | `false`                       | Serve Prometheus metrics on `/metrics`                             |

### Tuning

| Flag                 | Variable                             | Default | Description                                                         |
| -------------------- | ------------------------------------ | ------- | ------------------------------------------------------------------- |
| `--ttl`              | `INCUS_COMPOSE_DNS_TTL`              | `5`     | Seconds a client may cache an answer. Short, because instances move |
| `--debounce-window`  | `INCUS_COMPOSE_DNS_DEBOUNCE_WINDOW`  | `250ms` | How long a burst has to be quiet                                    |
| `--workers`          | `INCUS_COMPOSE_DNS_WORKERS`          | `16`    | Reads from Incus at once                                            |
| `--read-timeout`     | `INCUS_COMPOSE_DNS_READ_TIMEOUT`     | `10s`   | Time for one read                                                   |
| `--sweep-read-delay` | `INCUS_COMPOSE_DNS_SWEEP_READ_DELAY` | `5s`    | Pause between two reads of a [round](ievent/enricher.md#the-round)  |
| `--exclude`          | `INCUS_COMPOSE_DNS_EXCLUDE`          |         | Leave out `debounce`, `http` or a log position                      |
| `--log`              | `INCUS_COMPOSE_DNS_LOG`              | `INFO`  | `TRACE`, `DEBUG`, `INFO`, `WARN` or `ERROR`                         |
| `--pprof`            | `INCUS_COMPOSE_DNS_PPROF`            | `false` | Serve `/debug/pprof`. Not for production                            |

## Built On CoreDNS

The forwarder, the cache and the listener come from CoreDNS, without its
Corefile. Three things follow from that:

- `serve.go` is modeled on `dnsserver.Server.ServeDNS` of CoreDNS. Compare the
  two by hand when you update CoreDNS.
- CoreDNS's own metrics, such as `coredns_cache_*`, have an empty `server`
  label. It is set by a part that does not run here.
- Any CoreDNS plugin links most of CoreDNS, about 9 MiB. A second one costs next
  to nothing.

A panic in one of these plugins is caught and answered with SERVFAIL. Our own
code does not do that.

## See Also

- [DNS](../dns.md) - using it, labels and commands
- [ievent](ievent/index.md) - the chain and its plugins
- [Zone transfers](../dns.md#zone-transfers-axfr-ixfr) - setting up a secondary
