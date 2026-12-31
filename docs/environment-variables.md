# Environment Variables

Two different things are called that: the variables your compose file uses, and
the ones that configure `incus-compose` itself.

## Variables in your compose file

`${VAR}` in a compose file comes from the `.env` file next to it, or from the
files you name with `--env-file`, which then replace `.env`.

```env
# .env
API_KEY=your-api-key
DEPLOYED_BY=${USER}
```

```yaml
# compose.yaml
services:
  app:
    image: docker.io/example/app:latest
    environment:
      API_KEY: ${API_KEY}
      DEPLOYED_BY: ${DEPLOYED_BY}
```

Your shell's own variables are not passed on by themselves. A `.env` file can
pull in the ones you want, like `USER` above. The file then lists everything the
project uses, and the project comes out the same on every machine.

```mermaid
flowchart LR
    ENV[".env or the<br/>--env-file files"] --> M[compose model]
    OS["your shell environment<br/>PATH, EDITOR, ..."] -.->|"only where a .env line<br/>interpolates it"| ENV
    OS -->|"--os-env / -E"| M
```

### The `--os-env` / `-E` flag

With `-E` the whole shell environment is available, as in `docker compose`:

```bash
export API_KEY=your-api-key
incus-compose -E up
```

When a key is in both, the shell wins over `.env`.

### Special characters in values

A `$` in a value is interpolated too: `PASSWORD=abc$def` becomes `abc`. For a
value with `$`, quotes or backslashes, use double quotes and escape them:
`PASSWORD="abc\$def"`.

## CLI Configuration

Flags can also be set with an environment variable. A flag on the command line
wins over the variable, and the variable over the default.

The name is `INCUS_COMPOSE_<COMMAND>_<FLAG>`, so `--timeout` is
`INCUS_COMPOSE_UP_TIMEOUT` on `up` and `INCUS_COMPOSE_DOWN_TIMEOUT` on `down`.
`incus-compose <command> --help` shows the variable behind each flag.

```bash
export INCUS_REMOTE=myserver
export INCUS_COMPOSE_FILE=compose.yaml,compose.prod.yaml
incus-compose up -d

INCUS_COMPOSE_DEBUG=1 incus-compose up
```

_Since v1.0.0_ for the global options, v1.1.0 for the options of all commands.

### Project and Files

| Variable                          | Flag                        | Description                                                  |
| --------------------------------- | --------------------------- | ------------------------------------------------------------ |
| `INCUS_COMPOSE_FILE`              | `--file`, `-f`              | Compose configuration files (comma-separated for multiple)   |
| `INCUS_COMPOSE_PROJECT_NAME`      | `--project-name`, `-p`      | Project name                                                 |
| `INCUS_COMPOSE_PROJECT_DIRECTORY` | `--project-directory`, `-P` | Working directory                                            |
| `INCUS_COMPOSE_ENV_FILE`          | `--env-file`                | Alternative environment files (comma-separated for multiple) |
| `INCUS_COMPOSE_PROFILES`          | `--profile`                 | Profiles to enable (comma-separated for multiple)            |
| `INCUS_COMPOSE_OS_ENV`            | `--os-env`, `-E`            | Include OS environment variables for interpolation           |

### Incus Connection

| Variable                            | Flag                    | Description                                                                                                                                                                                                                 |
| ----------------------------------- | ----------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `INCUS_REMOTE`                      | `--remote`              | Incus remote name from CLI config (e.g., `local`, `myserver`)                                                                                                                                                               |
| `INCUS_SERVER_URL`                  | `--server-url`          | Direct HTTPS endpoint to connect to (e.g., `https://192.168.1.10:8443`)                                                                                                                                                     |
| `INCUS_CLIENT_CERT_FILE`            | `--client-cert-file`    | Path to client certificate file (required with `--server-url`)                                                                                                                                                              |
| `INCUS_CLIENT_KEY_FILE`             | `--client-key-file`     | Path to client key file (required with `--server-url`)                                                                                                                                                                      |
| `INCUS_SERVER_FINGERPRINT`          | `--server-fingerprint`  | Pinned server certificate SHA-256 fingerprint (required with `--server-url`)                                                                                                                                                |
| `INCUS_COMPOSE_IMAGE_CACHE`         | `--image-cache`         | Incus project used as image cache (`INCUS_COMPOSE_IMAGE_CACHE`, default: `incus-compose-cache`); set `""` to disable caching and pull straight into the project, see [CLI Reference](cli-reference/index.md#global-options) |
| `INCUS_COMPOSE_GLOBAL_PROJECT`      | `--global-project`      | Incus project holding the locks, the tools volume and the global-scope sidecars (default: `incus-compose`), see [CLI Reference](cli-reference/index.md#global-options). _Since v1.4.2_                                      |
| `INCUS_COMPOSE_STORAGE_POOL`        | `--storage-pool`        | Default storage pool (default: `detect`)                                                                                                                                                                                    |
| `INCUS_COMPOSE_ALLOW_REMOTE_MOUNTS` | `--allow-remote-mounts` | Allow pass-through bind mounts on a remote Incus server (`true`/`1`, since v1.3.5)                                                                                                                                          |

An explicit `--remote` CLI flag takes precedence over `--server-url` /
`INCUS_SERVER_URL`. Otherwise, `INCUS_SERVER_URL` takes precedence over
`INCUS_REMOTE` or the default Incus remote.

_Direct server connection (`--server-url`) since v1.3.5_

### Display and Debugging

| Variable                 | Flag         | Description                                                                        |
| ------------------------ | ------------ | ---------------------------------------------------------------------------------- |
| `INCUS_COMPOSE_ANSI`     | `--ansi`     | Colors and control characters: `never`, `always`, `auto` (default)                 |
| `INCUS_COMPOSE_PROGRESS` | `--progress` | Progress output: `auto` (default), `tty`, `plain`, `json`, `quiet`. _Since v1.5.0_ |
| `INCUS_COMPOSE_DEBUG`    | `--debug`    | Debug logging                                                                      |
| `INCUS_COMPOSE_TRACE`    | `--trace`    | Log every event too, implies `--debug`. _Since v1.2.0_                             |
| `INCUS_COMPOSE_WORKERS`  | `--workers`  | How many things run at once (default: `4`)                                         |
| `NO_COLOR`               | -            | No colors, see [no-color.org](https://no-color.org/)                               |

### Shared by several commands

These have no command in their name, because more than one command reads them:

| Variable                                                       | Flag                                    | Description                                                                                                           |
| -------------------------------------------------------------- | --------------------------------------- | --------------------------------------------------------------------------------------------------------------------- |
| `INCUS_COMPOSE_SCALE`                                          | `--scale`                               | Number of instances, `service=num`                                                                                    |
| `INCUS_COMPOSE_REMOVE_ORPHANS`                                 | `--remove-orphans`                      | Remove instances that are no longer in the compose file. _Since v1.5.0_                                               |
| `INCUS_COMPOSE_NO_HEALTHD`                                     | `--no-healthd`                          | Do without [ic-healthd](healthd.md)                                                                                   |
| `INCUS_COMPOSE_EXTERNAL_HEALTHD`                               | `--external-healthd`                    | Use a [healthd of your own](healthd.md#using-your-own-healthd)                                                        |
| `INCUS_COMPOSE_HEALTHD_SCOPE`, `_INCUS`, `_NETWORK`            | `--healthd-scope`, `-incus`, `-network` | [Scope](healthd.md#scope-one-daemon-or-one-per-project) and [network](healthd.md#network-configuration) of ic-healthd |
| `INCUS_COMPOSE_NO_DNS`                                         | `--no-dns`                              | Do without [ic-dns](dns.md). _Since v1.4.0_                                                                           |
| `INCUS_COMPOSE_NETWORK_DRIVER`, `INCUS_COMPOSE_NETWORK_UPLINK` | `--network-driver`, `--network-uplink`  | [Network driver](compose-compatibility/networks.md#network-drivers-ovn-and-bridge). _Since v1.4.0_                    |
| `INCUS_COMPOSE_ALLOW_LOCAL_STORAGE`                            | `--allow-local-storage`                 | Scale on a cluster without [shared storage](extras.md#cluster-local-storage-override). _Since v1.4.0_                 |
| `INCUS_COMPOSE_BACKUP_POOL`                                    | `--pool`                                | Storage pool for [backups](cli-reference/extensions/backup.md). _Since v1.3.0_                                        |
| `INCUS_COMPOSE_STOP_WITH_DEPS`                                 | `--with-deps`                           | [Linked services](cli-reference/index.md#linked-services) too, for `stop` and `kill`                                  |

### Images of incus-compose

These have no flag. `{version}` in the value is replaced with the version of
incus-compose.

| Variable                      | Default                                          |
| ----------------------------- | ------------------------------------------------ |
| `INCUS_COMPOSE_HEALTHD_IMAGE` | `ghcr.io/lxc/incus-compose/ic-healthd:{version}` |
| `INCUS_COMPOSE_DNS_IMAGE`     | `ghcr.io/lxc/incus-compose/ic-dns:{version}`     |
| `INCUS_COMPOSE_SLEEP_IMAGE`   | `ghcr.io/lxc/incus-compose/ic-sleep:{version}`   |

_Since v1.0.0_. `INCUS_COMPOSE_DNS_IMAGE` and `INCUS_COMPOSE_SLEEP_IMAGE` since
v1.4.0.

### Flags without a variable

A forgotten variable must not delete, replace or skip anything, so these can
only be given on the command line:

| Command                      | Flags                          |
| ---------------------------- | ------------------------------ |
| `up`                         | `--recreate`                   |
| `down`                       | `--project`, `--volumes`       |
| `kill`                       | `--signal`                     |
| `exec`, `cp`, `port-forward` | `--dry-run`                    |
| `backup create`              | `--name`, `--live`             |
| `backup restore`             | `--name`, `--yes`, `--dry-run` |

## The ic-healthd daemon

The sidecars read variables of their own, `INCUS_COMPOSE_HEALTHD_*` and
`INCUS_COMPOSE_DNS_*`. incus-compose sets them, and you only need them to run a
daemon yourself. They are listed under
[ic-healthd](developer/healthd.md#running-the-daemon-directly) and
[ic-dns](developer/dns.md#running-the-daemon-directly).

Two of them you may meet anyway:

- `INCUS_COMPOSE_HEALTHD_INCUS` is the URL the sidecar reaches Incus at. `up`
  and `healthd up` read it and pass it on to the daemon.
- `INCUS_COMPOSE_HEALTHD_HTTP_TOKEN` protects the daemon's HTTP endpoints, see
  [HTTP bearer token](healthd.md#http-bearer-token). _Since v1.5.2_

## See Also

- [CLI Reference](cli-reference/index.md) - commands, flags and their variables
- [Services](compose-compatibility/services.md#environment) - `environment:` and
  `env_file:`
