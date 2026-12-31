# CLI Reference

```
incus-compose [global options] COMMAND [options] [SERVICE...]
```

The commands are those of `docker compose`, plus a few of our own.
`incus-compose --help` lists them in the same two groups:

**compose**

| Page                                   | Commands                                               |
| -------------------------------------- | ------------------------------------------------------ |
| [Up and Down](up-and-down.md)          | `up`, `down`                                           |
| [Lifecycle](lifecycle.md)              | `start`, `stop`, `kill`, `restart`, `pause`, `unpause` |
| [Images](images.md)                    | `build`, `pull`                                        |
| [Inspecting](inspect.md)               | `ls`, `ps`, `config`, `logs`, `top`, `events`, `port`  |
| [Exec, Run and CP](exec-run-and-cp.md) | `exec`, `run`, `cp`                                    |

**extensions**

| Page                              | Commands                                                         |
| --------------------------------- | ---------------------------------------------------------------- |
| [Extensions](extensions/index.md) | `list`, `port-forward`, `incus`, `healthd`, `dns`, `self-update` |
| [Backup](extensions/backup.md)    | `backup`                                                         |

`incus-compose version` prints the version.

## Instance Lifecycle

Which command leaves you where:

```mermaid
stateDiagram-v2
    state "not created" as absent

    [*] --> absent
    absent --> running: up
    absent --> stopped: up --no-start
    stopped --> running: start
    running --> stopped: stop
    running --> stopped: kill
    running --> running: restart
    running --> paused: pause
    paused --> running: unpause
    running --> absent: down
    stopped --> absent: down
```

`down` keeps volumes and images. `down --images` and `down --volumes` delete
them, and `down --project` deletes the whole Incus project.

## Global Options

They go before the command. Each has an
[environment variable](../environment-variables.md#cli-configuration).

| Option                      | Description                                                                    |
| --------------------------- | ------------------------------------------------------------------------------ |
| `-f`, `--file`              | Compose file (repeatable)                                                      |
| `-p`, `--project-name`      | Project name                                                                   |
| `-P`, `--project-directory` | Project directory (default: where the first compose file is)                   |
| `--profile`                 | Compose profile to enable (repeatable)                                         |
| `--env-file`                | File with variables, instead of `.env` (repeatable)                            |
| `-E`, `--os-env`            | [Use the shell's variables too](../environment-variables.md#the-os-env-e-flag) |

**Server**

| Option                  | Description                                                                                                                                    |
| ----------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------- |
| `--remote`              | Incus remote to use                                                                                                                            |
| `--server-url`          | HTTPS URL of an Incus server, to connect without a remote. Needs the next three. _Since v1.3.5_                                                |
| `--client-cert-file`    | Client certificate                                                                                                                             |
| `--client-key-file`     | Client key                                                                                                                                     |
| `--server-fingerprint`  | SHA-256 fingerprint of the server's certificate                                                                                                |
| `--storage-pool`        | Storage pool for volumes (default: `detect`)                                                                                                   |
| `--image-cache`         | Incus project for [cached images](#disabling-the-cache) (default: `incus-compose-cache`)                                                       |
| `--global-project`      | Incus project for the shared sidecars, locks and tools (default: `incus-compose`). Give each tenant of a shared server its own. _Since v1.4.2_ |
| `--allow-remote-mounts` | Allow bind mounts of [paths on a remote server](../extras.md#remote-bind-mounts). _Since v1.3.5_                                               |

**Output**

| Option       | Description                                                                 |
| ------------ | --------------------------------------------------------------------------- |
| `--ansi`     | Colors: `never`, `always`, `auto` (default)                                 |
| `--progress` | Progress: `auto` (default), `tty`, `plain`, `json`, `quiet`. _Since v1.5.0_ |
| `--debug`    | Debug logging                                                               |
| `--trace`    | Log every event too, implies `--debug`. _Since v1.2.0_                      |
| `--workers`  | How many things to do at once (default: `4`)                                |

[`NO_COLOR`](https://no-color.org/) is respected.

### Disabling the Cache

With `--image-cache ""` images are pulled into each project directly. That saves
one copy of each image on the server, but every project pulls for itself.

## Linked services

Services are linked by `depends_on`:

| Command                                                      | Named services                  | To change that   |
| ------------------------------------------------------------ | ------------------------------- | ---------------- |
| `up`, `run`                                                  | and the services they need      | `--no-deps`      |
| `down`                                                       | and the services that need them | `--no-deps`      |
| `start`, `stop`, `kill`, `restart`, `pause`, `unpause`, `ps` | only these                      | `--with-deps`    |
| `pull`                                                       | only these                      | `--include-deps` |

`up --no-deps` does not wait for `service_healthy` either.

## Docker Compose command parity

`build`, `config`, `down`, `logs`, `ls`, `ps`, `pull`, `restart`, `start`,
`stop` and `up` work as you know them. These are a little different:

| `docker compose`     | `incus-compose`     | Difference                                                                   |
| -------------------- | ------------------- | ---------------------------------------------------------------------------- |
| `cp`                 | `cp`                | Files belong to the instance's user, not root.                               |
| `events`             | `events`            | No service filter                                                            |
| `exec`, `cp`, `port` | the same            | `--index` counts from 0                                                      |
| `kill`               | `kill`              | Only `SIGKILL`                                                               |
| `pause` / `unpause`  | `pause` / `unpause` | Freezes the instance                                                         |
| `port`               | `port`              | Answers for a stopped instance too                                           |
| `run`                | `run`               | [The command is not PID 1](exec-run-and-cp.md#how-the-exit-code-is-obtained) |
| `top`                | `top`               | Per instance, not per process                                                |

For anything else there is [`incus-compose incus`](extensions/index.md#incus),
which runs any `incus` command in the project.

## Shell Completion

`incus-compose completion <shell>` prints a script for `bash`, `zsh`, `fish` or
`pwsh`. It completes commands, flags, the project's services, directories for
`--project-directory` and the files for `--file` (both natively, so `~` and
variables expand), and the incus-protocol remotes for `--remote`, and needs no
Incus server:

```bash
# .bashrc and .zshrc
source <(incus-compose completion bash)
source <(incus-compose completion zsh)

# fish
incus-compose completion fish > ~/.config/fish/completions/incus-compose.fish
```

_Since v1.5.0_
