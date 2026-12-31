# Extensions

Commands that `docker compose` does not have.

| Command                         | Does                                         |
| ------------------------------- | -------------------------------------------- |
| [`backup`](backup.md)           | Back up and restore the volumes of a project |
| [`list`](#list)                 | List everything in the project               |
| [`port-forward`](#port-forward) | Forward a local port into an instance        |
| [`incus`](#incus)               | Run an `incus` command in the project        |
| [`healthd`](#healthd)           | Manage the ic-healthd sidecar                |
| [`dns`](#dns)                   | Manage the ic-dns sidecar                    |
| [`self-update`](#self-update)   | Update incus-compose                         |

## list

List the resources of the project, with the health of the instances and the
sidecar that watches them. [`ps`](../inspect.md#ps) lists instances only, as
`docker compose` does.

```
incus-compose list [SERVICE...]
```

| Option         | Description                                                                  |
| -------------- | ---------------------------------------------------------------------------- |
| `--format`     | `table` (default), `compact`, `yaml` or `json`; `,noheader` drops the header |
| `--no-healthd` | Leave out the ic-healthd sidecar                                             |

_Since v1.0.0_. `compact` and `,noheader` since v1.5.0.

## port-forward

Forward a local TCP port into an instance. The port does not have to be
published, so you can reach a database without opening it to the network.

```
incus-compose port-forward [options] SERVICE TARGET_PORT [LISTEN_PORT]
```

```bash
incus-compose port-forward db 5432          # 127.0.0.1:5432 -> 5432 in db
incus-compose port-forward db 5432 15432    # 127.0.0.1:15432 -> 5432 in db
incus-compose port-forward db 5432 0.0.0.0:15432
```

| Option      | Description                                     |
| ----------- | ----------------------------------------------- |
| `--index`   | Which replica, counted from 0 (default: 0)      |
| `--dry-run` | Print the `incus` command instead of running it |

`LISTEN_PORT` defaults to `TARGET_PORT`. Either can have an address in front,
IPv6 in square brackets. The command uses your local `incus` client and runs
until you press Ctrl-C.

_Since v1.3.0_

## incus

Run any `incus` command in the project. It is the same as
`INCUS_PROJECT=<project> incus COMMAND`.

```
incus-compose incus COMMAND [ARGS...]
```

```bash
incus-compose incus list
incus-compose incus config show web-1
incus-compose incus config set web-1 limits.memory 512MiB
incus-compose incus exec web-1 -- bash
```

_Since v1.0.0_

## healthd

Manage the ic-healthd sidecar.

| Subcommand | Description                                               |
| ---------- | --------------------------------------------------------- |
| `status`   | State, addresses and metrics                              |
| `logs`     | The log, `--follow` to keep reading                       |
| `up`       | Create the sidecar, or replace one running an older image |
| `down`     | Stop and remove it, `--force` to do so without asking     |
| `restart`  | Restart the container                                     |
| `reload`   | Read everything from Incus again                          |

See [Managing the sidecar](../../healthd.md#managing-the-sidecar) for the
options, and for which sidecar the commands act on.

_Since v1.0.0_. `status` since v1.3.0.

## dns

Manage the ic-dns sidecar.

| Subcommand | Description                                           |
| ---------- | ----------------------------------------------------- |
| `status`   | State, addresses and metrics                          |
| `logs`     | The log, `--follow` to keep reading                   |
| `up`       | Create or recreate the sidecar                        |
| `down`     | Stop and remove it, `--force` to do so without asking |

See [DNS](../../dns.md) for the options.

_Since v1.4.0_

## self-update

Update incus-compose to the latest release from GitHub.

```
incus-compose self-update
```

| Option          | Description                               |
| --------------- | ----------------------------------------- |
| `--pre-release` | Consider pre-releases too                 |
| `--draft`       | Consider drafts too, needs `GITHUB_TOKEN` |

The command exists only when the binary is a release and you can write to its
directory. It downloads the release for your system from
[lxc/incus-compose](https://github.com/lxc/incus-compose), compares it with the
`checksums.txt` of the release, and replaces the binary only if they match.

To check where a download comes from as well, use the GitHub attestations:

```bash
gh attestation verify incus-compose_<version>_<os>_<arch>.tar.gz --repo lxc/incus-compose
```

Set `GITHUB_TOKEN` if you run into the rate limit of GitHub.

_Since v1.0.0_

_Changed in v1.5.0_: the download is verified.

## Environment variables

Every option except `port-forward --dry-run` can also be set with a variable,
named `INCUS_COMPOSE_<COMMAND>_<FLAG>`. See
[Environment Variables](../../environment-variables.md#cli-configuration) for
the ones that several commands share.

The options of `healthd up` and `dns up` leave out the `up`, as in
`INCUS_COMPOSE_HEALTHD_NETWORK` and `INCUS_COMPOSE_DNS_NETWORK`. `--timeout` is
the same for `up` and `down`, and `--port` of `status` is
`INCUS_COMPOSE_HEALTHD_HTTP_PORT` and `INCUS_COMPOSE_DNS_HTTP_PORT`.
