# ic-healthd Internals

How the daemon is put together, and how to run it by hand. What it does for a
project and how to configure it is in [Health Checking](../healthd.md).

ic-healthd is an [ievent](ievent/index.md) chain with one plugin of its own, the
`checker`:

```
incusd  ->  source  ->  enricher  ->  checker  ->  http
```

`--trace` adds a [log](ievent/log.md) position on either side of the enricher.
There is no [debounce](ievent/debounce.md) position, unlike in ic-dns.

| File                                 | What is in it                                                        |
| ------------------------------------ | -------------------------------------------------------------------- |
| `cmd/ic-healthd/main.go`             | Flags, start and shutdown order, the daemon's own health status      |
| `cmd/ic-healthd/chain.go`            | The chain, and which projects and instances are watched              |
| `cmd/ic-healthd/config.go`           | Defaults                                                             |
| `cmd/ic-healthd/checker/`            | The plugin: checks, restarts and status writes                       |
| `cmd/ic-healthd/checker/instance.go` | The state of one instance, and what each event and result does to it |

## One Listener For Everything

One websocket serves every project. A restricted certificate may open an
all-projects listener too: Incus filters the stream, and the project list, down
to the projects the certificate may see. So the daemon asks for everything and
gets exactly what it is allowed to watch.

What it then watches is decided in `chain.go`:

| Function         | Asked by                   | Decides                                                                   |
| ---------------- | -------------------------- | ------------------------------------------------------------------------- |
| `serves`         | The enricher, per project  | In `--project`, or carries the project marker                             |
| `instanceServes` | The enricher, per instance | `user.healthcheck.enabled` is true. Watching is opt-in                    |
| `serveable`      | The checker, per event     | The same as `serves`, on the project config the enricher put on the event |

An instance whose project is no longer served is forgotten the way a deleted one
is. See [Choosing what to watch](#choosing-what-to-watch) for the flags.

## Start And Shutdown

`run` in `main.go` owns every goroutine, so the order is written down in one
place:

1. Connect, retrying every second until Incus answers. A configuration without
   any credentials is refused at once.
2. Write `healthy` as the daemon's own status, with `--own-project` and
   `--own-name`.
3. Wire the chain. Nothing is dialed yet, so a chain that cannot work fails
   here.
4. Start the source and the plugins.

On `SIGTERM` or `SIGINT` the source stops first, so nothing new enters the
chain. Then each plugin is asked in turn to hand on what it holds, within 30
seconds. Last, the daemon writes `unhealthy` as its own status.

`SIGHUP` is a manual resync. It restarts the source alone; the reconnect makes
the enricher read the whole fleet again, and the checker keeps its state.

## The Checker

One goroutine, `Plugin.Run`, owns the map of watched instances. Nothing else
reads or writes it, so there is no lock.

```mermaid
flowchart TD
    S([Run]) --> RUN["runInstanceActions:<br/>fire what is due,<br/>reap what overran"]
    RUN --> T["arm the timer for the<br/>earliest due instance"]
    T --> SEL{select}

    SEL -->|ctx done| END([return])
    SEL -->|"command: finish"| DR["fold what is on the inbox,<br/>then answer"] --> END
    SEL -->|event| HE[handleInstanceEvent] --> RUN
    SEL -->|result| HR[handleInstanceResult] --> RUN
    SEL -->|timer| RUN
```

`handleInstanceEvent` and `handleInstanceResult` must never block. Checks and
restarts run on a pool worker and status writes on a goroutine of their own; all
of them report back through the `results` channel.

`Handle` runs on the enricher's goroutine and only puts the event on the inbox.
A full inbox drops the event, marked as dropped by the checker, instead of
holding up the chain.

### Worker Pools

Checks and restarts run on two `ants` pools, so the limits count over every
project. They are separate because a restart may hold its worker for up to 20
minutes, and a few slow ones must not starve the checks.

Both pools refuse work when they are full, instead of queueing it. The instance
stays idle and is due again 250 to 500 ms later. A submit that blocks would
stall the loop, and a check waiting for a worker would use up the timeout it is
judged by.

State, deadline and context are set only after the pool accepted. A refused
action looks like one that was never due.

### Instance State

```mermaid
stateDiagram-v2
    [*] --> idle: first read, running
    [*] --> parked: first read, stopped

    idle --> checking: due, action = check
    idle --> restarting: due, action = restart

    checking --> idle: result, or watchdog
    restarting --> idle: result, or watchdog
    restarting --> parked: stopped on purpose

    parked --> idle: started or resumed

    idle --> [*]: deleted, or stopped<br/>without a restart policy
```

`instanceState` is one value and not a set of booleans, so combinations that
cannot happen cannot be written down. An idle instance carries `action`, which
says what fires at `due`. It is a check or a restart, never both: an instance
waiting for a restart is stopped, and a stopped one has nothing to check.

**A start event** puts the instance back to what a fresh start looks like: due
for a check at once, failures cleared, start period running again. It also
discards a queued restart. Somebody else already started the instance, and
firing the restart anyway would force-stop it.

**A resume counts as a start.** `incus-compose pause` sets
`user.healthcheck.stopped`, and only a start event brings a parked instance
back.

**An instance with an action in flight is left alone** by start and stop events.
The result of that action says what happens next.

### Restarts

A stop event with a restart policy schedules a restart, whoever stopped the
instance. The restart itself then reads `user.healthcheck.stopped` and leaves an
instance alone that was stopped on purpose.

The first delay is `interval * retries`, at least 5 seconds. It doubles with
every restart up to 5 minutes, and one passed check resets it.

Failed checks lead to a restart too, once `retries` of them came in a row. As in
Docker, failures inside the start period do not count, and the first passed
check ends the start period early.

### Telling Results Apart

Each action gets a fresh context, and its result carries that context back. The
loop compares it with the one it still holds:

```go
if res.ctx != inst.actionContext {
    // The watchdog gave up on this one and something else has the slot now.
    return
}
```

This is needed because cancelling an abandoned action unblocks both arms of the
select it sends its result from. An abandoned action can therefore still
deliver.

The watchdog is part of `runInstanceActions`. It cancels an action past its
deadline and frees the instance. A check that overran is a failed check, as in
Docker. A restart that overran is a failed restart and doubles the delay.

### Status Writes

ic-healthd is the only writer of `user.healthcheck.status`. incus-compose writes
it once, when it creates an instance with `--no-healthd`, and never otherwise.

`reportStatus` writes on a change only. It records the new value before the
write lands, so two writes in flight cannot swap places, and forgets it again
when the write fails.

Incus holds an operation lock per instance, so a write can fail because
something else is going on. `retryBusy` waits for the instance to be free and
tries again, up to six times. See
[iclient - The instance lock](iclient.md#the-instance-lock).

## Running the daemon directly

`incus-compose up` creates the sidecar and configures it through environment
variables. You can also run `ic-healthd run` yourself and attach projects to it
with `up --external-healthd`, see
[Using your own healthd](../healthd.md#using-your-own-healthd).

| Flag                   | Variable                                   | Default                         | Description                                                                      |
| ---------------------- | ------------------------------------------ | ------------------------------- | -------------------------------------------------------------------------------- |
| `--incus`              | `INCUS_COMPOSE_HEALTHD_INCUS`              |                                 | URL of the Incus API                                                             |
| `--server-fingerprint` | `INCUS_COMPOSE_HEALTHD_SERVER_FINGERPRINT` |                                 | SHA-256 fingerprint of the server's certificate, required without `--use-remote` |
| `--token`              | `INCUS_COMPOSE_HEALTHD_TOKEN`              |                                 | One-time trust token                                                             |
| `--secrets-dir`        | `INCUS_COMPOSE_HEALTHD_SECRETS_DIR`        | `/run/secrets`                  | Where a token file is read from when `--token` is empty                          |
| `--data-dir`           | `INCUS_COMPOSE_HEALTHD_DATA_DIR`           | `/var/lib/ic-healthd`           | Where the enrolled certificate is kept, empty keeps none                         |
| `--client-cert`        | `INCUS_COMPOSE_HEALTHD_CLIENT_CERT`        |                                 | Certificate to use instead of enrolling, needs `--client-key`                    |
| `--client-key`         | `INCUS_COMPOSE_HEALTHD_CLIENT_KEY`         |                                 | Key for `--client-cert`                                                          |
| `--use-remote`         | `INCUS_COMPOSE_HEALTHD_USE_REMOTE`         | `false`                         | Use the Incus CLI configuration when there is no certificate and no token        |
| `--remote`             | `INCUS_REMOTE`                             |                                 | The remote for `--use-remote`, empty means the default one                       |
| `--project`            | `INCUS_COMPOSE_HEALTHD_PROJECTS`           |                                 | Projects to watch, empty means every marked one                                  |
| `--project-marker`     | `INCUS_COMPOSE_HEALTHD_PROJECT_MARKER`     | `user.healthcheck.scope=global` | Project config `KEY=VALUE` that opts a project in                                |
| `--own-project`        | `INCUS_COMPOSE_HEALTHD_OWN_PROJECT`        |                                 | Project the daemon's own instance is in                                          |
| `--own-name`           | `INCUS_COMPOSE_HEALTHD_OWN_NAME`           |                                 | Name of its own instance, empty means it does not report on itself               |
| `--workers`            | `INCUS_COMPOSE_HEALTHD_WORKERS`            | `128`                           | Health checks at once, over every project                                        |
| `--restart-workers`    | `INCUS_COMPOSE_HEALTHD_RESTART_WORKERS`    | `32`                            | Restarts at once, over every project                                             |
| `--http-address`       | `INCUS_COMPOSE_HEALTHD_HTTP_ADDRESS`       | `:9153`                         | Address for `/metrics`, `/health` and `/ready`, empty turns it off               |
| `--http-token`         | `INCUS_COMPOSE_HEALTHD_HTTP_TOKEN`         |                                 | Bearer token for the HTTP endpoints, empty leaves them open                      |
| `--metrics`            | `INCUS_COMPOSE_HEALTHD_METRICS`            | `true`                          | Serve Prometheus metrics on `/metrics`                                           |
| `--debug`              | `INCUS_COMPOSE_HEALTHD_DEBUG`              | `false`                         | Debug logging                                                                    |
| `--trace`              | `INCUS_COMPOSE_HEALTHD_TRACE`              | `false`                         | A log line per event, implies `--debug`                                          |

_Since v1.0.0_. `--project-marker`, `--workers`, `--restart-workers` and
`--trace` since v1.2.0, `--server-fingerprint` since v1.3.5, `--client-cert`,
`--client-key`, `--use-remote`, `--remote`, `--http-address` and `--metrics`
since v1.4.0, `--http-token` since v1.5.2.

### Connecting To Incus

The first of these that is there is used:

1. `--client-cert` and `--client-key`
2. The certificate an earlier run left in `--data-dir`
3. The trust token, from `--token` or the token file in `--secrets-dir`
4. A remote from the Incus CLI configuration, with `--use-remote`

A token is spent on the first run. The daemon creates a certificate, has Incus
trust it with the token, and writes it to `--data-dir` only after Incus accepted
it. Empty that directory to enroll again.

The token also carries the restriction: Incus takes the projects from the token
and ignores what the daemon asks for.

### Choosing what to watch

- **A list.** `--project blog --project shop` watches exactly these, marked or
  not.
- **The marker.** Without `--project`, every project is watched that carries the
  marker in its _project_ config. incus-compose sets
  `user.healthcheck.scope=global` on the projects it hands to the shared daemon,
  so projects with a sidecar of their own, and projects incus-compose has
  nothing to do with, are left alone.

`--project-marker user.mine=yes` selects another pair. A bare key means
`KEY=true`, and `KEY=a,b` accepts either value.

**The certificate is the outer limit.** A daemon with a token for two projects
never watches more than these two, whatever its flags say.

```bash
# a token for two projects
incus config trust add healthd --restricted --projects=blog,shop
```

Projects created, marked, renamed or deleted while the daemon runs are picked up
from the event stream.

### Local binary in the sidecar

`up` still manages the sidecar, but it runs your build:

```bash
CGO_ENABLED=0 go build -o ./bin/ic-healthd ./cmd/ic-healthd
incus-compose up --healthd-binary ./bin/ic-healthd
```

The sidecar is created from `images:alpine/edge` and the binary is pushed into
it.

### Standalone on the host

The fastest way to work on the daemon: run it on your machine and attach a
project to it.

1. Start the daemon. `--use-remote` connects with your own Incus configuration,
   so there is no token to create:

   ```bash
   ./bin/ic-healthd run --use-remote --data-dir "" --debug --project many-dependencies
   ```

2. In another terminal, bring the project up. `--external-healthd` keeps
   incus-compose from creating a sidecar:

   ```bash
   just run --project-directory examples/many-dependencies up --external-healthd
   ```

Changes to instances and their config arrive through the event stream. To force
a full resync, send `SIGHUP`:

```bash
kill -HUP "$(pidof ic-healthd)"
```

## Incus Behaviour Worth Knowing

These shape the code and would otherwise look like mistakes.

**Only empty projects can be renamed.** Incus refuses a rename when there is
anything but the default profile in the project, so a rename never loses a
watched instance.

**A rename does not refresh the certificate cache.** The database follows the
rename, but the cache Incus checks permissions with keeps the old name until
something else refreshes it. A daemon with a restricted certificate can get 403s
on the renamed project for a while. The project is empty at that point, so this
is logged and nothing more.

**A project event says little.** The new name is only in the event's `Project`
field, the old one only in `old_name` in the context, and the config is not in
it at all. That is why the enricher reads the project again.

## See Also

- [Health Checking](../healthd.md) - configuration, keys and the commands
- [ievent](ievent/index.md) - the chain, and the contract a plugin follows
- [enricher](ievent/enricher.md) - how the fleet is read and kept
- [iclient](iclient.md) - the Incus client the daemon uses
