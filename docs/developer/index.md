# Developer

How incus-compose is built, for everybody who wants to change it. To use it, see
[Getting Started](../getting-started/index.md).

The design in five points:

- **Everything is a resource.** Profiles, images, networks, volumes and
  instances share one interface.
- **Configure first, then run.** Building the resources touches nothing on the
  server.
- **Order is a number.** Each kind of resource has a priority. There is no
  dependency graph to solve.
- **What can run in parallel does.** Resources of the same priority run at the
  same time.
- **Hooks around every action,** for progress, logs and errors.

## Packages

| Package              | What it does                                                        |
| -------------------- | ------------------------------------------------------------------- |
| `cmd/incus-compose/` | The CLI: flags, commands, and wiring the rest together              |
| `cmd/ic-healthd/`    | The [health check daemon](healthd.md)                               |
| `cmd/ic-dns/`        | The [DNS daemon](dns.md)                                            |
| `cmd/ic-sleep/`      | A small helper that instances of `run` start with                   |
| `project/`           | Reads the compose file, and turns services into resources           |
| `client/`            | The [resources](client/index.md), and running actions on them       |
| `iclient/`           | The [Incus API client](iclient.md), a fork of the upstream one      |
| `ievent/`            | The [event chain](ievent/index.md) both daemons are built on        |
| `incustrust/`        | How the daemons get and keep a trusted certificate                  |
| `shared/`            | Code that the CLI and the daemons use                               |
| `internal/`          | The [progress](progress.md) renderer and [test helpers](testing.md) |

```mermaid
flowchart LR
    CMD[cmd/incus-compose] -->|loads the compose file| PRJ[project]
    CMD -->|runs the stack| CLI[client]
    PRJ -->|creates resources| CLI
    CLI --> IC[iclient]
    DAEMONS["cmd/ic-healthd<br/>cmd/ic-dns"] --> EV[ievent]
    EV --> IC
    IC --> INCUS([Incus])
```

`just boundary` checks that `client`, `iclient` and `shared` never import what
is built on them.

## From Compose File To Instance

1. The CLI connects and creates a `GlobalClient`, and a `Client` for the
   project.
2. `project` loads the compose file with
   [compose-go](https://github.com/compose-spec/compose-go) and calls
   `client.Resource()` for everything in it.
3. The CLI puts these resources in a stack and runs an action on it.

What a compose key means is decided in `project`, how Incus does it in `client`.

### Two-Phase Resource Pattern

A resource is configured in memory, and created on the server later:

```go
// configure
web, err := c.Resource(client.KindInstance, "web", &client.InstanceConfig{Image: "nginx:alpine"})

// run
err = client.RunAction(ctx, web, client.ActionEnsure, client.OptionCreate())
```

That is why `config` works without a server, and why `up` can sort everything
before it starts. See [Client](client/index.md).

### Resources

```mermaid
flowchart TD
    GC["GlobalClient<br/>the connection"]
    GC --> CACHE[("image cache<br/>incus-compose-cache")]
    GC --> C["Client<br/>one per project"]

    C --> PR[Profile]
    C --> IM[Image]
    C --> NW[Network]
    C --> SV[StorageVolume]
    C --> IN[Instance]
```

An image comes from the registry into the cache project, and from there into the
compose project. See [Image](client/image.md).

## Name Sanitization

Incus allows fewer characters than compose, so names are converted. Whatever is
too long becomes a hash.

| Name         | Rule                                           | Example                           |
| ------------ | ---------------------------------------------- | --------------------------------- |
| Project      | Lower case, hyphens for everything else        | `My_Project!` is `my-project`     |
| Instance     | A valid DNS name, 63 characters                | `web_app` is `web-app-1`          |
| Network      | 13 characters, as Linux limits interface names | `app-backend`, or `ic-a1b2c3d4e5` |
| Network peer | Project and network, 63 characters             |                                   |

## Connecting

The first of these that is set decides:

1. `--remote`, a remote of the Incus CLI
2. `--server-url` with `--client-cert-file`, `--client-key-file` and
   `--server-fingerprint`
3. `INCUS_REMOTE`
4. The default remote of the Incus CLI

As a library, give `client.New` a connection:

```go
cfg, err := iclient.ReadConfig("")
info, err := cfg.RemoteInfos("ci")
conn, err := iclient.NewConnection(info)

gc := client.New(ctx, client.ClientProvideConnection(conn))
```

One connection serves all projects and all workers. The upstream client cannot
be shared between goroutines, which is why there is [iclient](iclient.md).

## Pages

- [Client](client/index.md) - resources, stacks, and one page per topic
- [iclient](iclient.md) - the Incus API client
- [ievent](ievent/index.md) - the event chain, and one page per plugin
- [ic-healthd](healthd.md) and [ic-dns](dns.md) - the daemons
- [Progress](progress.md) - from an Incus operation to the terminal
- [Testing](testing.md) - run, write and debug tests

Found a bug, or want to discuss something?
[Open an issue](https://github.com/lxc/incus-compose/issues).
