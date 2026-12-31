# Exec, Run and CP

These commands use your local `incus` client, with your Incus remotes.

## exec

Run a command in a running instance.

```
incus-compose exec [options] SERVICE COMMAND [ARGS...]
```

```bash
incus-compose exec web id              # as the instance's user, for example 1000:1000
incus-compose exec --user 0 web id     # as root
incus-compose exec web ls -ln /data    # flags of the command need no escaping
```

| Option            | Description                                                        |
| ----------------- | ------------------------------------------------------------------ |
| `-u`, `--user`    | User to run as (default: the instance's)                           |
| `-g`, `--group`   | Group to run as (default: the instance's)                          |
| `-e`, `--env`     | Set a variable, `KEY=VALUE` (repeatable)                           |
| `-w`, `--workdir` | Working directory                                                  |
| `--index`         | Which replica, counted from 0: `--index 1` is `web-2` (default: 0) |
| `-d`, `--detach`  | Run in the background                                              |
| `-T`, `--no-tty`  | Do not allocate a TTY                                              |
| `--privileged`    | Accepted, but does nothing                                         |
| `--dry-run`       | Print the `incus` command instead of running it                    |

The instance's user is the one of the image, or
[`user:`](../compose-compatibility/services.md#user) of the service.

_Since v1.0.0_

## run

Run a one-off command in a new instance of a service.

```
incus-compose run [options] SERVICE [COMMAND] [ARGS...]
```

```bash
incus-compose run --rm db psql -U postgres -c 'select 1'
incus-compose run --rm web sh -c 'exit 42'; echo $?   # 42
```

| Option                     | Description                                                  |
| -------------------------- | ------------------------------------------------------------ |
| `--rm`                     | Remove the instance afterwards                               |
| `-d`, `--detach`           | Print the name of the instance and return                    |
| `--name`                   | Name of the instance (default: `<service>-run-<8 hex>`)      |
| `--entrypoint`             | Replace the entrypoint of the image                          |
| `-u`, `--user` / `--group` | User and group to run as (default: the instance's)           |
| `-w`, `--workdir`          | Working directory                                            |
| `-e`, `--env`              | Set a variable, `KEY=VALUE` (repeatable)                     |
| `-l`, `--label`            | Add a label, `KEY=VALUE` (repeatable)                        |
| `-v`, `--volume`           | Mount a volume (repeatable)                                  |
| `-p`, `--publish`          | Publish a port (repeatable)                                  |
| `-P`, `--service-ports`    | Publish the ports of the service                             |
| `-T`, `--no-tty`           | Do not allocate a TTY                                        |
| `--no-deps`                | Do not start the services it depends on                      |
| `--pull`                   | `always`, `missing` (default) or `never`                     |
| `--build` / `--no-build`   | Build first, or never                                        |
| `--builder`                | Preferred builder, a name or an absolute path                |
| `--timeout`                | Timeout for creating and stopping the instance (default: 2m) |

A one-off is not one of the service's instances:

- `up` leaves it alone, and `down` removes it, with or without `--rm`.
- It has no health check and is never restarted.
- It publishes no ports unless you ask with `-p` or `-P`, since the service may
  already use them.
- On a cluster it ignores `deploy.placement` and the
  [affinity rules](../extras.md#affinity-and-anti-affinity). It runs on the
  member you are connected to, or where the volumes of the stack are.

_Since v1.3.0_

### How the exit code is obtained

Incus reports the exit status of an `exec`, but not of an instance that stopped.
So the one-off runs a small helper that only waits, and your command runs in it
with `exec`.

The helper comes from the image `ghcr.io/lxc/incus-compose/ic-sleep`. It is
fetched once per server and kept in the volume `incus-compose-tools` in the
Incus project `incus-compose`. [`pull`](images.md#pull) fetches it in advance,
for [servers without internet access](../air-gapped.md). To use a mirror, set
`INCUS_COMPOSE_SLEEP_IMAGE`.

Two consequences:

- Your command is not PID 1.
- On a cluster, all members need the same CPU architecture.

_`INCUS_COMPOSE_SLEEP_IMAGE` since v1.4.0_

## cp

Copy files between an instance and your machine.

```
incus-compose cp [options] SERVICE:SRC_PATH DEST_PATH|-
incus-compose cp [options] SRC_PATH|- SERVICE:DEST_PATH
```

```bash
incus-compose cp ./nginx.conf web:/etc/nginx/nginx.conf
incus-compose cp web:/var/log/nginx ./logs
```

| Option                | Description                                                        |
| --------------------- | ------------------------------------------------------------------ |
| `--index`             | Which replica, counted from 0: `--index 1` is `web-2` (default: 0) |
| `-a`, `--archive`     | Keep the owner of the source file                                  |
| `-L`, `--follow-link` | Follow symlinks in the source                                      |
| `--dry-run`           | Print the `incus` command instead of running it                    |

A path is inside an instance when the name before the colon is a service in the
compose file. Everything else, such as `C:\data` or `./a:b`, is a local path.
Directories are copied with everything in them.

A copied file belongs to the user of the instance, so a service that does not
run as root can read it. `--archive` keeps the owner it had.

_Since v1.3.1_

## Environment variables

Every option except `--dry-run` can also be set with a variable, named
`INCUS_COMPOSE_<COMMAND>_<FLAG>`. See
[Environment Variables](../environment-variables.md#cli-configuration) for the
ones that several commands share.
