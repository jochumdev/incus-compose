# Compose Compatibility

incus-compose reads the same compose files as `docker compose` and uses the same
loader for them, so merging, interpolation, `include` and `extends` work as you
know them. It implements most of the
[Compose Specification](https://github.com/compose-spec/compose-spec/blob/main/spec.md).
These pages list what is supported:

| Page                                          | Covers                                                                       |
| --------------------------------------------- | ---------------------------------------------------------------------------- |
| [Services](services.md)                       | `image`, `command`, `user`, `labels`, `dns`, `deploy`, `restart`, hooks, ... |
| [Networks](networks.md)                       | drivers, external networks, addresses, aliases, ACLs                         |
| [Volumes](volumes.md)                         | named volumes, bind mounts, external and image volumes                       |
| [Secrets and configs](secrets-and-configs.md) | `secrets`, `configs`                                                         |
| [Behavioral Differences](differences.md)      | what works a little differently                                              |

What Incus can do beyond the specification is in [Extras](../extras.md).

## Testing Compatibility

`config` tells you what incus-compose makes of your file, without touching a
server:

```bash
incus-compose config --quiet
```

Keys that incus-compose does not use are named in a warning, and the project
runs without them:

```text
WRN not used by incus-compose attribute=services.web.links
```

To create everything without starting it:

```bash
incus-compose up --no-start
incus-compose list
```

## Not Supported (Yet)

- `links` and `external_links`. Use networks, services find each other by name
- `network_mode` other than `none`
- `secrets` and `configs` with `external: true`. Incus has nothing they could
  refer to; use `file`, `content` or `environment`
- `deploy.endpoint_mode`, `deploy.rollback_config` and
  `deploy.resources.reservations`
- `develop`
- `driver_opts`

## Reporting Compatibility Issues

Something that should work does not?
[Open an issue](https://github.com/lxc/incus-compose/issues) with:

1. a minimal `compose.yaml` that shows it
2. what you expected, and what happened
3. the output of `incus-compose version` and `incus version`
