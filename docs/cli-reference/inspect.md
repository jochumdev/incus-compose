# Inspecting a project

## ls

List the projects on the Incus server. This needs no compose file.

```
incus-compose ls
```

| Option          | Description                                                          |
| --------------- | -------------------------------------------------------------------- |
| `-a`, `--all`   | Include stopped projects                                             |
| `--empty`       | Like `--all`, and include projects without instances                 |
| `-q`, `--quiet` | Only names                                                           |
| `--format`      | `table` (default), `compact` or `json`; `,noheader` drops the header |
| `--filter`      | `name=<regex>` (repeatable)                                          |

`STATUS` counts the instances, for example `running(2)`, or
`exited(1), running(2)` with `--all`. Sidecars and one-offs are not counted.

`down` keeps the Incus project, and volumes in it. `--empty` lists such projects
with an empty `STATUS`; [`down --project`](up-and-down.md#down) deletes them.

`--format json` has the keys of `docker compose ls`: `Name`, `Status` and
`ConfigFiles`.

_Since v1.5.0_. `--empty` since v1.5.4

## ps

List the instances of the project. [`list`](extensions/index.md#list) shows
networks, volumes and sidecars as well.

```
incus-compose ps [SERVICE...]
```

| Option          | Description                                                          |
| --------------- | -------------------------------------------------------------------- |
| `-a`, `--all`   | Include stopped instances                                            |
| `-q`, `--quiet` | Only the names of the instances                                      |
| `--services`    | Only the names of the services                                       |
| `--with-deps`   | Include [linked services](index.md#linked-services)                  |
| `--format`      | `table` (default), `compact` or `json`; `,noheader` drops the header |

`PORTS` lists the published ports, `0.0.0.0:49153->8888/tcp`. An instance marked
`(config changed)` is
[recreated by the next `up`](up-and-down.md#when-an-instance-is-recreated).
Instances of services that are no longer in the compose file show as `<orphan>`.

_Since v1.0.0_. `(config changed)` since v1.4.0, `PORTS`, `compact` and
`,noheader` since v1.5.0.

## config

Check the compose file and print it with everything merged and filled in.

```
incus-compose config [SERVICE...]
```

| Option                                                            | Description                                                                                                       |
| ----------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------- |
| `-q`, `--quiet`                                                   | Only check                                                                                                        |
| `--format`                                                        | `yaml` (default) or `json`                                                                                        |
| `-o`, `--output`                                                  | Write to a file                                                                                                   |
| `--services`, `--volumes`, `--networks`, `--profiles`, `--images` | Print only these names, one per line                                                                              |
| `--hash`                                                          | Print the [config hash](up-and-down.md#when-an-instance-is-recreated) of services, `a,b` or `'*'`. _Since v1.4.0_ |
| `--environment`                                                   | Print the variables used to fill in the file                                                                      |
| `--variables`                                                     | Print the variables the file uses, with their defaults                                                            |

_Since v1.0.0_

## logs

Show the output of the instances.

```
incus-compose logs [SERVICE...]
```

| Option           | Description  |
| ---------------- | ------------ |
| `-f`, `--follow` | Keep reading |

_Since v1.0.0_

## top

Show CPU time, memory and disk of each instance, until you press Ctrl-C.

```
incus-compose top
```

| Option            | Description                          |
| ----------------- | ------------------------------------ |
| `-c`, `--columns` | Columns, as for `incus top`          |
| `--format`        | `table` (default) or `compact`       |
| `--refresh`       | Seconds between updates, at least 10 |

This is `incus top` for the project. It always shows all instances, a sidecar of
the project included.

_Since v1.3.1_

## events

Show the events of the project as they happen.

```
incus-compose events
```

| Option         | Description                                                  |
| -------------- | ------------------------------------------------------------ |
| `-t`, `--type` | `lifecycle` (default), `logging` or `operation` (repeatable) |
| `--format`     | `pretty` (default), `yaml` or `json`                         |
| `--json`       | Short for `--format=json`                                    |

```bash
incus-compose events --json | jq -r .action
```

This is `incus monitor` for the project. It always shows all services.

_Since v1.3.1_

## port

Print where a port of a service is published.

```
incus-compose port [options] SERVICE PRIVATE_PORT
```

```bash
$ incus-compose port web 80
0.0.0.0:8080
```

| Option       | Description                                |
| ------------ | ------------------------------------------ |
| `--protocol` | `tcp` (default) or `udp`                   |
| `--index`    | Which replica, counted from 0 (default: 0) |

`PRIVATE_PORT` is the port inside the instance, on the right in `ports:`. This
is also how you find a
[host port that was picked for you](../compose-compatibility/differences.md#ephemeral-host-ports).
It works for a stopped instance too.

_Since v1.3.0_

## Environment variables

Every option can also be set with a variable, named
`INCUS_COMPOSE_<COMMAND>_<FLAG>`. See
[Environment Variables](../environment-variables.md#cli-configuration) for the
ones that several commands share.
