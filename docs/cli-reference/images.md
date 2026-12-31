# Images

## build

Build the images of services with a `build:` block. Services without one are
skipped.

```
incus-compose build [SERVICE...]
```

| Option       | Description                                                                                                                                                           |
| ------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--no-cache` | Build without the builder's layer cache, and [bypass the shared image cache](../builds.md#image-caching)                                                              |
| `--pull`     | Pull policy for the images the build depends on: `always`, `missing` or `policy` (default), `never`. For fresh base images set `build.pull: true` in the compose file |
| `--builder`  | Preferred builder, a name or an absolute path                                                                                                                         |

See [Builds](../builds.md) for the supported `build:` options.

_Since v1.0.0_

## pull

Pull the images of the services.

```
incus-compose pull [SERVICE...]
```

| Option                          | Description                              |
| ------------------------------- | ---------------------------------------- |
| `--policy`                      | `always` (default), `missing` or `never` |
| `--ignore-buildable`            | Skip images that can be built            |
| `--ignore-pull-failures`        | Pull what it can, ignore the rest        |
| `--include-deps`, `--with-deps` | Pull for linked services too             |

`pull` also fetches the images of ic-healthd, ic-dns and the `run` helper. After
it, the server has everything for an [offline start](../air-gapped.md).

Running instances are left alone. The next `up`
[recreates](up-and-down.md#when-an-instance-is-recreated) those whose image
changed.

_Since v1.0.0_

## Environment variables

Every option can also be set with a variable, named
`INCUS_COMPOSE_<COMMAND>_<FLAG>`. See
[Environment Variables](../environment-variables.md#cli-configuration) for the
ones that several commands share.
