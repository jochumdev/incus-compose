# Health Checking (ic-healthd)

`ic-healthd` is the sidecar that runs your health checks and restarts what
fails. Incus has no health checks of its own, so every `healthcheck:`, every
`restart:` policy and every `depends_on: { condition: service_healthy }` goes
through it.

You do not have to set anything up. `incus-compose up` starts it as soon as a
service needs it:

```yaml
services:
  db:
    image: docker.io/postgres:18-alpine
    environment:
      POSTGRES_PASSWORD: example
    restart: unless-stopped
    healthcheck:
      test: ["CMD", "pg_isready", "-U", "postgres"]
      interval: 10s
      timeout: 5s
      retries: 5

  web:
    image: docker.io/nginx:alpine
    depends_on:
      db: { condition: service_healthy }
```

```bash
incus-compose up -d
incus-compose list             # shows the health of each instance
incus-compose healthd status   # is the sidecar itself ready?
```

> **Without ic-healthd nothing is restarted, and `up` can get stuck.** It waits
> for `service_healthy` until `--dependency-timeout` (5m by default, `0` waits
> forever) and then fails. If something looks wrong with health, restarts or the
> start order, look at [ic-healthd first](#debugging-ic-healthd).

To do without it, run `up --no-healthd`. Nothing is checked or restarted then,
and `up` does not wait for `service_healthy`.

## Checks and restarts

The keys mean the same as in a
[Dockerfile](https://docs.docker.com/reference/dockerfile#healthcheck). These
are the defaults:

| Key              | Default  |
| ---------------- | -------- |
| `start_period`   | 0s (off) |
| `start_interval` | 5s       |
| `interval`       | 30s      |
| `timeout`        | 30s      |
| `retries`        | 3        |

After `retries` failures in a row the instance is `unhealthy`, and restarted if
it has a restart policy. The first restart comes after `interval * retries`. The
delay doubles with every further restart, up to 5 minutes.

```mermaid
stateDiagram-v2
    state "stopped on purpose" as parked

    [*] --> stopped: the daemon finds it,<br/>not running yet
    stopped --> starting: started, inside<br/>the start period
    stopped --> healthy: started, test passes

    starting --> healthy: test passes
    starting --> unhealthy: start_period elapsed,<br/>test still failing

    healthy --> unhealthy: retries consecutive failures
    unhealthy --> healthy: test passes again

    healthy --> stopped: it stopped
    unhealthy --> stopped: it stopped

    unhealthy --> restarting: a restart policy is set
    restarting --> starting: first delay interval * retries,<br/>doubling, capped at 5m

    stopped --> parked: it was stopped on purpose, with<br/>restart unless-stopped
    parked --> starting: started again
```

_Since v1.0.0_

### Restart Without a Test

A `restart:` policy works without a `healthcheck:` too. `ic-healthd` then
watches whether the instance runs, and starts it again when it stops.

`unless-stopped` leaves an instance alone after `incus-compose stop`.

_Since v1.0.0_

### Dockerfile HEALTHCHECK

An image can bring its own `HEALTHCHECK`. It is used when the compose file says
nothing, as in `docker compose`:

| Compose file                 | The instance gets                         |
| ---------------------------- | ----------------------------------------- |
| no `healthcheck:`            | the image's check, or none if it has none |
| `healthcheck:` with a test   | its own check                             |
| `healthcheck: disable: true` | no check                                  |

The image's check is read from the registry when the image is pulled. If the
registry cannot be reached, as in an [air-gapped environment](air-gapped.md),
you get a warning and no check. Declare the check in the compose file if you
depend on it.

_Since v1.3.2_. Images cached by an older version carry no check until they are
pulled again.

### Opting a service out

Use `healthcheck: disable: true`, or keep the block and switch off the watching:

```yaml
services:
  tool:
    image: docker.io/example/tool:latest
    x-incus:
      user.healthcheck.enabled: "false"
```

_Since v1.2.0_. `disable: true` since v1.3.2.

### Pausing a watched service

A paused instance cannot answer a health check. `incus-compose pause` therefore
tells `ic-healthd` to leave it alone, its status reads `stopped`, and `unpause`
puts it back on watch.

_Since v1.3.0_. After an update from an older version, run
`incus-compose healthd up` once.

## Scope: One Daemon Or One Per Project

One `ic-healthd` can watch any number of projects, so by default a server has
exactly one:

| Scope              | Where it runs                                              | Watches                                              |
| ------------------ | ---------------------------------------------------------- | ---------------------------------------------------- |
| `global` (default) | instance `ic-healthd` in the Incus project `incus-compose` | every project marked `user.healthcheck.scope=global` |
| `project`          | instance `{project}-ic-healthd` in the project             | that one project                                     |

`incus-compose down` removes a sidecar of the project's own. It never touches
the shared one.

_Since v1.2.0_. Before, every project had a sidecar of its own.

### Choosing project scope

```yaml
x-incus-compose:
  healthd:
    scope: project
```

or `up --healthd-scope project` the first time. You get:

- **Least privilege.** The sidecar's certificate is restricted to its project,
  see [Security](#security).
- **Isolation.** If it stops, only its own project is without health checks.

It costs one more container per project, which counts against the
[project's limits](#sizing-the-sidecar).

### Changing the scope later

`up` stores the scope on the Incus project, and the stored one wins:

```mermaid
flowchart TD
    S([which daemon watches this project?]) --> P{"user.healthcheck.scope<br/>on the Incus project?"}
    P -->|yes| USE[use it]
    P -->|no| C{"--healthd-scope given?"}
    C -->|yes| USEC[use it]
    C -->|no| X{"x-incus-compose.healthd.scope?"}
    X -->|yes| USEX[use it]
    X -->|no| D[global]
```

To change it, change the stored value and run `up` again. The project is handed
over without two daemons watching it at the same time.

```bash
incus project set my-project user.healthcheck.scope=project
incus-compose up -d
```

## Security

`ic-healthd` can run commands in the instances it watches, and start, stop and
restart them.

- **With `scope: project`** its certificate is restricted to that one project.
- **The shared daemon has an unrestricted certificate.** It has to reach
  projects that do not exist yet, and a restricted certificate has a fixed list.
  This means a compromised `ic-healthd` container is a compromised Incus server.

The shared daemon is one container with one binary, from an image you can
[choose yourself](#sidecar-image), and it is reachable only over the bridge you
attach it to. If that is too much trust for your server, use `scope: project`.

## Network Configuration

ic-healthd runs in its own container and must reach the Incus HTTPS API from the
inside. Two things are configured:

- **`network`** - the Incus network (or host bridge) healthd attaches its NIC
  to.
- **`incus`** - the Incus API URL healthd connects to.

```mermaid
flowchart LR
    subgraph P["its project"]
        H["ic-healthd<br/>or {project}-ic-healthd"]
    end

    H -->|NIC| BR["network:<br/>that project's own bridge,<br/>project:network,<br/>or a host bridge"]
    BR -->|"IPv4 gateway"| EP["incus:<br/>https://gateway:client-port<br/>or a pinned URL"]
    EP --> API[Incus HTTPS API]
```

Both can be set in the compose file or overridden on the CLI. CLI flags and
environment variables take priority over the compose file.

```yaml
name: my-project
x-incus-compose:
  healthd:
    # Incus API endpoint healthd connects to.
    # Default: `core.https_address` when it names a host, else the host address
    # on `network` below with the port incus-compose itself connected on.
    incus: https://<ip-of-the-projects-bridge>:8443
    # `<project>:<network>` for a managed network, or a plain bridge name.
    # We assume the current project if you leave the first part empty.
    # Default: the bridge of the project the daemon runs in.
    network: :default
```

| Flag                | Environment variable            | Compose key                       |
| ------------------- | ------------------------------- | --------------------------------- |
| `--healthd-incus`   | `INCUS_COMPOSE_HEALTHD_INCUS`   | `x-incus-compose.healthd.incus`   |
| `--healthd-network` | `INCUS_COMPOSE_HEALTHD_NETWORK` | `x-incus-compose.healthd.network` |

`incus-compose healthd up` takes the same two options as `--incus` and
`--network`.

_Since v1.0.0_

### `network`

- **Empty (default)** - a bridge of the project the daemon runs in, created if
  needed: `icompose0` for the shared daemon, the project's own `default` network
  for a project-scoped one. Either way healthd can come up before the rest of
  the project.
- **`<project>:<network>`** - a managed Incus network, optionally in another
  project. A network the compose file declares is created before the sidecar
  attaches to it; anything else must already exist.
- **A value without `:`** - a host bridge name (e.g. `incusbr0`, or a bridge
  Incus does not manage such as `br0`). It must already exist.

The bridge's IPv4 gateway is used as the default Incus endpoint, so healthd can
reach Incus over it. A bridge Incus does not manage carries no gateway in its
config, so pair one with an explicit `incus` below.

### `incus`

- **Empty (default)** - resolved in this order:

  1. **`core.https_address`, if it names a host.** `10.0.0.5:8443` is used as
     `https://10.0.0.5:8443` and nothing below is consulted. A bare `:8443`
     names no host, so it falls through.
  2. **The bridge gateway of `network`, with the port incus-compose connected
     on.** This is the case `core.https_address = :8443` lands in: Incus listens
     on all interfaces, so the bridge IP reaches it.

  Step 2 needs a HTTPS connection - over a unix socket there is no port to
  reuse, so set `--healthd-incus` explicitly. It also needs a managed bridge; on
  one Incus does not manage there is no gateway to read and `healthd up` fails
  naming the network rather than guessing an endpoint the sidecar cannot reach.

- **An explicit URL** - used verbatim, e.g. `https://10.0.0.1:8443`. Combine
  with `network` to pin both the bridge and the endpoint.

### Combinations

`empty` below means the fallback, i.e. `core.https_address` names no host.

| `network`                  | `incus` | Behavior                                  |
| -------------------------- | ------- | ----------------------------------------- |
| default                    | empty   | Own bridge IP + client port (the default) |
| default                    | URL     | Own bridge for the NIC, pinned endpoint   |
| bridge / `project:network` | empty   | Different bridge, auto-detected IP        |
| bridge / `project:network` | URL     | Different bridge, pinned endpoint         |

## Sizing the sidecar

The sidecar gets `limits.cpu.allowance: 200ms/100ms`, two CPUs worth of time,
and `limits.memory: 256MiB`. Change that, or any other Incus option, with
`x-incus`:

```yaml
x-incus-compose:
  healthd:
    workers: 256
    restart-workers: 64
    x-incus:
      limits.cpu: 4
      limits.memory: 512MiB
```

`workers` (128) is how many checks run at once, `restart-workers` (32) how many
restarts, over all projects it watches.

> **Quota.** A sidecar with `scope: project` counts against the `limits.*` of
> your project. The shared one has a project of its own and does not.

The first project that starts the shared daemon decides its settings. A later
project that asks for others gets a warning and is otherwise ignored, so that
nobody restarts a daemon that others are using. See
[Changing the daemon's settings](#changing-the-daemons-settings).

_Since v1.2.0_

## Managing the sidecar

In a project these commands act on the daemon that watches it. Without a compose
file they act on the shared one.

| Command           | Description                                               |
| ----------------- | --------------------------------------------------------- |
| `healthd status`  | State, addresses and metrics                              |
| `healthd logs`    | The log, `--follow` to keep reading                       |
| `healthd up`      | Create the sidecar, or replace one running an older image |
| `healthd down`    | Stop and remove it                                        |
| `healthd restart` | Restart the container                                     |
| `healthd reload`  | Read everything from Incus again, rarely needed           |

`healthd up` takes `--scope`, `--incus`, `--network`, `--binary`, `--pull`,
`--no-metrics` and `--timeout`. In a project where no service needs `ic-healthd`
it stops with an error. Without a compose file it creates the shared daemon,
which then waits for projects to opt in with their own `up`.

`healthd down` on the shared daemon ends health checking for **every** project
that uses it. It lists them and asks first. `--force` skips the question and is
required without a terminal.

_Since v1.0.0_. Without a compose file since v1.2.0.

### healthd status

```text
Status: ready
IPv4: 10.90.190.100
IPv6: fd42::100
```

| Option      | Default | Variable                               | Description                     |
| ----------- | ------- | -------------------------------------- | ------------------------------- |
| `--format`  | `text`  | `INCUS_COMPOSE_HEALTHD_STATUS_FORMAT`  | `text` or `json`                |
| `--port`    | `9153`  | `INCUS_COMPOSE_HEALTHD_HTTP_PORT`      | HTTP port to ask the sidecar on |
| `--metrics` | `false` | `INCUS_COMPOSE_HEALTHD_STATUS_METRICS` | Include the Prometheus metrics  |

_Since v1.3.0_. The addresses and the options since v1.4.0.

### Changing the daemon's settings

The daemon gets its settings when it is created and keeps them. To change
`workers`, `incus`, `x-incus` or the log level, recreate it:

```bash
incus-compose healthd down --force
incus-compose --debug healthd up      # with verbose logging
```

`--trace` logs every Incus event and every check on top of that. Use it to find
out why a project is not watched, and go back afterwards, since on a busy server
it buries everything else.

> Recreating the shared daemon pauses health checking for all projects for a few
> seconds. Leave out `--force` to see which ones, and be asked first.

_`--trace` since v1.2.0_

### Sidecar Image

The image is `ghcr.io/lxc/incus-compose/ic-healthd:{version}`. Set
`INCUS_COMPOSE_HEALTHD_IMAGE` to use another one; `{version}` is replaced with
the version of incus-compose.

`up` and `healthd up` replace the sidecar when your image is a **newer**
release, never an older one, so an old client cannot downgrade a shared daemon.
Tags that are not a release version, such as `latest`, replace it whenever they
differ.

To update the daemon on a server:

```bash
incus-compose self-update
incus-compose healthd up
```

_Since v1.0.0_

_Changed in v1.2.0_: only a newer release replaces the sidecar.

## Metrics

ic-healthd serves Prometheus metrics on `/metrics` (default `:9153`, set with
`--http-address` / `INCUS_COMPOSE_HEALTHD_HTTP_ADDRESS`). Metrics are on by
default; `--metrics=false` disables them.

| Metric                                 | Type      | Labels                | Description                                                                              |
| -------------------------------------- | --------- | --------------------- | ---------------------------------------------------------------------------------------- |
| `checker_instances`                    | gauge     | `status`              | Watched instances by health status.                                                      |
| `checker_instance_health`              | gauge     | `project`, `instance` | Per-instance health: `0`=unknown, `1`=starting, `2`=healthy, `3`=unhealthy, `4`=stopped. |
| `checker_checks_total`                 | counter   | `result`              | Health check executions by result (`passed`/`failed`).                                   |
| `checker_check_duration_seconds`       | histogram | `project`, `instance` | Health check exec duration.                                                              |
| `checker_last_check_timestamp_seconds` | gauge     | `project`, `instance` | Unix time of the last completed check; `0` if none yet.                                  |
| `checker_restarts_total`               | counter   | `result`              | Restart attempts by result.                                                              |
| `checker_pool_refusals_total`          | counter   | `pool`                | Actions deferred because a worker pool was full.                                         |
| `enricher_projects`                    | gauge     | -                     | Watched projects held in state.                                                          |
| `enricher_instances`                   | gauge     | -                     | Instances held in state.                                                                 |
| `enricher_sweeps_total`                | counter   | `result`              | Discovery sweeps by result.                                                              |
| `http_last_event_timestamp_seconds`    | gauge     | -                     | Unix time of the last event on the chain; `0` if none yet.                               |

_Since v1.4.0_. `checker_instance_health`, `checker_check_duration_seconds`,
`checker_last_check_timestamp_seconds` and `http_last_event_timestamp_seconds`
since v1.5.2.

Example Prometheus scrape config:

```yaml
scrape_configs:
  - job_name: ic-healthd
    static_configs:
      - targets: ['<healthd-ip>:9153']
    # If --http-token is set:
    # authorization:
    #   credentials: <token>
```

Example alerts:

```yaml
groups:
  - name: ic-healthd
    rules:
      - alert: InstanceUnhealthy
        expr: checker_instance_health == 3
        for: 2m
        labels: { severity: warning }
        annotations:
          summary: "Instance {{ $labels.instance }} in project {{ $labels.project }} is unhealthy"

      - alert: EventStreamStale
        expr: time() - http_last_event_timestamp_seconds > 300
        for: 5m
        labels: { severity: critical }
        annotations:
          summary: "ic-healthd has not seen an Incus event for 5 minutes"

      - alert: ChecksStale
        expr: time() - checker_last_check_timestamp_seconds > 120
        for: 5m
        labels: { severity: warning }
        annotations:
          summary: "No health check completed for {{ $labels.instance }} in 2 minutes"
```

### HTTP bearer token

`--http-token` / `INCUS_COMPOSE_HEALTHD_HTTP_TOKEN` requires
`Authorization: Bearer <token>` on every HTTP endpoint (`/metrics`, `/health`,
`/ready`, pprof). Unset leaves them open. The same token must be set in the
incus-compose environment so `healthd status` and `up` can reach the sidecar.

_Since v1.5.2_

## Using Your Own healthd

You can run the daemon yourself and tell incus-compose to use it, with
`up --external-healthd` and `down --external-healthd`, or for good in the
compose file:

```yaml
x-incus-compose:
  healthd:
    external: true
```

incus-compose then neither creates nor looks for a sidecar. The flag cannot
switch off what the compose file sets.

[Running the daemon directly](developer/healthd.md#running-the-daemon-directly)
has its flags, how it chooses what to watch, and how to run it on the host.

_Since v1.0.0_. In the compose file since v1.1.0.

## Debugging ic-healthd

### 1. What does it say about the instance?

```bash
incus-compose incus config get web-1 user.healthcheck.status
```

| Status             | Means                                                                   |
| ------------------ | ----------------------------------------------------------------------- |
| `starting`         | Inside the start period. If it stays there, the test never passes       |
| `healthy`          | The last test passed                                                    |
| `unhealthy`        | The test failed `retries` times in a row                                |
| `stopped`          | The instance does not run, or is paused                                 |
| empty or `unknown` | No daemon has reported on it. Check the sidecar, and the keys in step 3 |

### 2. Does the sidecar run?

```bash
incus-compose healthd status
incus-compose healthd up               # creates it if it is missing
incus-compose healthd logs --follow
```

Only `up` and `healthd up` create the sidecar, `start` does not. For more detail
in the log, [recreate it with `--debug`](#changing-the-daemons-settings).

### 3. Does the instance ask to be watched?

`ic-healthd` reads the `user.healthcheck.*` keys of the instance, not your
compose file:

```bash
incus-compose incus config show web-1 | grep user.healthcheck
```

`user.healthcheck.enabled` has to be `"true"`. If a key is wrong or missing, run
`up` again.

### 4. Does the test work?

Run it by hand:

```bash
incus-compose exec web -- sh -c 'wget -q --spider http://localhost; echo exit: $?'
```

### 5. `up` hangs on a dependency

`up` waits for a dependency that is not `healthy`. Find out why with the steps
above. To start without waiting:

```bash
incus-compose up --no-deps      # keeps health checks, skips the wait
incus-compose up --no-healthd   # no health checks at all
```

## How it works

```mermaid
sequenceDiagram
    participant IC as incus-compose
    participant I as Incus
    participant H as ic-healthd

    IC->>I: mark the project user.healthcheck.scope
    IC->>I: create a trust token
    IC->>I: create the daemon if missing,<br/>inject token + API URL + marker
    I->>H: start
    H->>I: register its cert with the token (consumed)
    H->>I: discover instances, then open a<br/>lifecycle listener
    loop per watched instance
        H->>I: exec user.healthcheck.test
        I-->>H: exit code
        H->>I: write user.healthcheck.status
    end
```

`ic-healthd` uses its trust token once, to register a certificate that it keeps.
From then on it follows the events of Incus, so it notices new, changed and
deleted instances and projects by itself.

Everything it needs to know is on the instance, visible with
`incus config show`:

```text
user.healthcheck.enabled         true
user.healthcheck.test            '["CMD","wget","-q","--spider","http://localhost"]'
user.healthcheck.start_period    10s
user.healthcheck.start_interval  2s
user.healthcheck.interval        10s
user.healthcheck.timeout         5s
user.healthcheck.retries         3
user.healthcheck.restart         always | on-failure | unless-stopped
user.healthcheck.stopped         true after `stop` and `pause`
user.healthcheck.status          unknown | stopped | starting | healthy | unhealthy
```

`incus-compose` writes the settings, and `ic-healthd` writes the `status`.
Nothing else does, so the status is always what the daemon last saw. The one
exception is `up --no-healthd`, which creates instances as `unknown`.

## Upgrading from before v1.2.0

Run `incus-compose up` once in each project. Nothing is recreated and there is
no downtime.

- Instances from older versions do not carry `user.healthcheck.enabled`, so they
  are not watched. `up` adds it.
- Projects from older versions keep their own sidecar until then. `up` moves
  them to the shared daemon.

## See Also

- [CLI Reference](cli-reference/extensions/index.md#healthd) - the `healthd`
  commands
- [Compose Compatibility](compose-compatibility/services.md#health-checks) -
  which health check and restart settings are supported
- [ic-healthd Internals](developer/healthd.md) - how the daemon is built
