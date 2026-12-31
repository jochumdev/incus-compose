# Examples

- [apt-cacher-ng](apt-cacher-ng/) - A caching proxy for Debian/Ubuntu package
  downloads, so `apt-get` pulls each package once. Feeds
  `scripts/setup-nested-incus.sh -a`.
- [caddy](caddy/) - Caddy as a reverse-proxy front door, split in two - a
  host-facing instance and an internal one, sharing one certificate store.
- [gitea](gitea/) - Gitea, a lightweight self-hosted Git service, backed by
  Postgres.
- [hugo](hugo/) - Hugo is one of the most popular open-source static site
  generators - fast builds, no runtime dependencies.
- [immich](immich/) - Immich, a self-hosted photo and video backup solution.
- [kimai](kimai/) - Kimai, an open-source time-tracking application, backed by
  MariaDB.
- [leafwiki](leafwiki/) - LeafWiki - a self-hosted wiki as a single Go binary,
  Markdown + SQLite on disk, no external database.
- [many-dependencies](many-dependencies/) - Testbed and example for a deep
  service dependency graph, exercising `depends_on` with
  `condition: service_healthy`.
- [oci-registry-cache](oci-registry-cache/) - One `ociregistry` instance as a
  pull-through cache for every upstream registry at once, with the reverse proxy
  naming the upstream per vhost.
- [pdns](pdns/) - A split-horizon home resolver: `dnscrypt-proxy` as the
  client-facing resolver, PowerDNS as the authoritative server for the local
  zone, with PowerDNS-Admin and MariaDB behind it.
- [raw-bind-mount](raw-bind-mount/) - Bind-mounting an arbitrary host path into
  an Incus container via `x-incus.raw.lxc`, for when a regular Compose
  `volumes:` bind mount isn't expressive enough.
- [wikijs](wikijs/) - Wiki.js, a modern wiki app, backed by Postgres.
