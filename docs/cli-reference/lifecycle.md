# Lifecycle

These commands act on instances that exist. See [Up and Down](up-and-down.md)
for creating and removing them.

They act on the services you name, or on all. `--with-deps` includes the
[linked services](index.md#linked-services).

## start

Start stopped services.

```
incus-compose start [SERVICE...]
```

| Option        | Description                                               |
| ------------- | --------------------------------------------------------- |
| `--timeout`   | Timeout for starting (default: 2m)                        |
| `--with-deps` | Start linked services too                                 |
| `--scale`     | Number of instances, `web=3` (repeatable). _Since v1.5.0_ |

_Since v1.0.0_

## stop

Stop running services. An instance that has not shut down when `--timeout` is up
is killed.

```
incus-compose stop [SERVICE...]
```

| Option        | Description                                               |
| ------------- | --------------------------------------------------------- |
| `--timeout`   | Time to shut down (default: 10s, at least 1s)             |
| `--with-deps` | Stop linked services too                                  |
| `--scale`     | Number of instances, `web=3` (repeatable). _Since v1.5.0_ |

_Since v1.0.0_

_Changed in v1.3.0_: `stop` shuts down gracefully. For the old behavior use
[`kill`](#kill).

## kill

Stop running services at once.

```
incus-compose kill [SERVICE...]
```

| Option           | Description                                                                                     |
| ---------------- | ----------------------------------------------------------------------------------------------- |
| `-s`, `--signal` | `SIGKILL`, `KILL` or `9`, the default. Incus cannot deliver other signals, so they are an error |
| `--with-deps`    | Kill linked services too                                                                        |
| `--scale`        | Number of instances, `web=3` (repeatable). _Since v1.5.0_                                       |

_Since v1.3.0_

## restart

Restart services.

```
incus-compose restart [SERVICE...]
```

| Option        | Description                                               |
| ------------- | --------------------------------------------------------- |
| `--timeout`   | Timeout for stopping and starting (default: 2m)           |
| `--with-deps` | Restart linked services too                               |
| `--scale`     | Number of instances, `web=3` (repeatable). _Since v1.5.0_ |

_Since v1.0.0_

## pause / unpause

Freeze running services, and let them continue.

```
incus-compose pause [SERVICE...]
incus-compose unpause [SERVICE...]
```

| Option        | Description         |
| ------------- | ------------------- |
| `--with-deps` | Linked services too |

A paused service keeps its memory, its address and its open files, but nothing
in it runs. `ps` shows it as `Frozen`. Services are paused before the ones they
depend on, and continue after them.

[ic-healthd leaves a paused service alone](../healthd.md#pausing-a-watched-service).

_Since v1.3.0_

## Environment variables

Every option except `kill --signal` can also be set with a variable, named
`INCUS_COMPOSE_<COMMAND>_<FLAG>`. See
[Environment Variables](../environment-variables.md#cli-configuration) for the
ones that several commands share.

`kill --with-deps` reads the variable of `stop`, `INCUS_COMPOSE_STOP_WITH_DEPS`.
