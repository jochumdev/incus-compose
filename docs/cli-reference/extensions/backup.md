# Backup

`backup` copies the named volumes of a project into a separate Incus project,
`<project>-backup`, and keeps restore points of them. `down` never touches that
project, not even with `--volumes` or `--project`.

Demo: https://asciinema.org/a/1263992

```
incus-compose backup <subcommand>
```

| Subcommand                               | Description                                          |
| ---------------------------------------- | ---------------------------------------------------- |
| `create [SERVICE...]`                    | Copy the volumes and take a restore point            |
| `list`                                   | The runs recorded so far                             |
| `verify [TIMESTAMP]`                     | Check a run's restore points are all still there     |
| `restore [TIMESTAMP\|NAME] [SERVICE...]` | Put a run's contents back into the project's volumes |
| `delete [TIMESTAMP]`                     | Drop a run, or prune with `--keep-last`              |

Every subcommand takes `--pool`, which wins over
[`x-incus-compose.backup.pool`](../../extras.md#backup). It matters most on a
separate disk.

> **Bind mounts are not backed up.** Use a named volume for anything worth
> keeping.

Only the first run copies everything. Later ones copy what changed, so the
copies in the backup project are never deleted.

_Since v1.3.0_

## backup create

```
incus-compose backup create [SERVICE...]
```

| Option   | Description                                                         |
| -------- | ------------------------------------------------------------------- |
| `--name` | Unique name for this run, shown by `list`                           |
| `--live` | Copy while the services run. The copy is like after a power failure |
| `--pool` | Storage pool for the backup volumes                                 |

Without `--live` the services in scope are stopped for the copy and started
again afterwards.

## backup list

```
incus-compose backup list
```

| Option     | Description                                                        |
| ---------- | ------------------------------------------------------------------ |
| `--format` | table (default), compact, yaml, json; `,noheader` drops the header |
| `--pool`   | Storage pool to look in                                            |

`SIZE` is what the run's backup volumes occupy. Incus reports usage per volume
and not per restore point, so runs sharing a volume report the same figure, and
pools that do not track per-volume usage - `dir` among them - report `0B`.

_`compact` and `,noheader` since v1.5.0_

## backup verify

```
incus-compose backup verify [TIMESTAMP]
```

| Option     | Description                                                        |
| ---------- | ------------------------------------------------------------------ |
| `--format` | table (default), compact, yaml, json; `,noheader` drops the header |
| `--pool`   | Storage pool to look in                                            |

Checks the newest run, or the one the timestamp names. Each volume reports `ok`,
`backup volume missing` or `restore point missing`, and the project is compared
against the run: a volume added since reads `not in this backup`, one removed
reads `no longer in the project`. Exits non-zero if any row is not `ok`, so it
works from a cron.

_`compact` and `,noheader` since v1.5.0_

## backup restore

```
incus-compose backup restore [TIMESTAMP|NAME] [SERVICE...]
```

| Option      | Description                                                        |
| ----------- | ------------------------------------------------------------------ |
| `--name`    | The argument is the name of a run, not a timestamp. _Since v1.5.0_ |
| `--volume`  | Restore only this volume (repeatable)                              |
| `--dry-run` | Print what would be restored and stop                              |
| `--yes`     | Restore without asking; required without a terminal                |
| `--pool`    | Storage pool to restore from                                       |

Restores the newest run unless a timestamp is given, or the named run when
`--name` is passed. This overwrites live data, so it refuses while any of the
services holding those volumes is running - stop them first with
`incus-compose stop`.

```bash
incus-compose stop
incus-compose backup restore --dry-run
incus-compose backup restore --yes
incus-compose backup restore --name daily --yes
incus-compose start
```

## backup delete

```
incus-compose backup delete [TIMESTAMP]
```

| Option        | Description                       |
| ------------- | --------------------------------- |
| `--keep-last` | Delete every run but the newest N |
| `--pool`      | Storage pool to delete from       |

Takes a timestamp or `--keep-last`, not both and not neither. It removes the
restore points and the run's manifest; the backup volumes stay, so the next
`create` is still a delta. Deleting the newest run therefore costs a full copy
next time, and says so.

## Environment variables

`INCUS_COMPOSE_BACKUP_POOL` is `--pool` for all subcommands. The other options
are named `INCUS_COMPOSE_BACKUP_<SUBCOMMAND>_<FLAG>`, except those that
[have no variable on purpose](../../environment-variables.md#flags-without-a-variable).
