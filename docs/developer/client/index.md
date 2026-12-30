# Client

`client/` is the layer between the compose translation in `project/` and Incus.
It turns instances, networks, volumes, images and profiles into resources with
one interface, and runs actions on many of them in parallel.

| Page                                | About                                                   |
| ----------------------------------- | ------------------------------------------------------- |
| [Errors](errors.md)                 | Sentinel errors, and the context added to them          |
| [Hooks](hooks.md)                   | Code that runs before and after every action            |
| [Image](image.md)                   | Pulling, building, and the image cache                  |
| [Instance](instance.md)             | Devices, UID/GID, and how an instance is created        |
| [Storage Volume](storage_volume.md) | SFTP access, filling a volume, and the lock built on it |
| [Locking](locking.md)               | Locks between several incus-compose runs on one server  |

## Core Types

### GlobalClient

One per process. It holds the connection and hands out project clients:

```go
gc := client.New(ctx, client.ClientLogger(logger))
err := gc.Connect()

c, err := gc.EnsureProject("myapp", client.EnsureProjectWithCreate())
```

Without `EnsureProjectWithCreate`, a missing project is `ErrNotFound`.

For a command that only looks, call `gc.SetReadOnly()` before `Connect`. An
`Ensure` without `OptionCreate` then fetches and changes nothing.

### Client

One per project. It creates resources and remembers them:

```go
image, err := c.Resource(client.KindImage, "nginx:alpine", &client.ImageConfig{})
web, err := c.Resource(client.KindInstance, "web", &client.InstanceConfig{Image: "nginx:alpine"})
```

Nothing happens on the server yet. Asking twice for the same Incus name returns
the same object. With a `nil` config, `Resource` only looks up what is there.

### Resource

```go
type Resource interface {
    Kind() Kind
    Name() string      // as in the compose file
    IncusName() string // sanitized
    Priority() int
    IsEnsured() bool
    Created() bool     // created by the last Ensure, not found
}
```

What a resource can do is a separate interface per action:

| Interface                   | Implemented by                   |
| --------------------------- | -------------------------------- |
| `EnsureAble`, `DeleteAble`  | Every resource                   |
| `StartAble`                 | Instance, Network, StorageVolume |
| `StopAble`                  | Instance                         |
| `PauseAble`, `UnpauseAble`  | Instance                         |
| `BackupAble`, `RestoreAble` | StorageVolume                    |

## Actions

```go
err := client.RunAction(ctx, web, client.ActionEnsure, client.OptionCreate())
err = client.RunAction(ctx, web, client.ActionStart)
err = client.RunAction(ctx, web, client.ActionStop, client.OptionForce())
err = client.RunAction(ctx, web, client.ActionDelete)
```

`ActionEnsure` fetches the resource. It creates a missing one only with
`OptionCreate()`, and is `ErrNotFound` otherwise. An action the resource does
not have is `ErrUnsupportedAction`.

## Stack

A stack runs one action on many resources:

```go
stack := client.NewStack(c, client.StackWorkers(4))
stack.Add(profile, image, network, web)

err := stack.Run(ctx, client.ActionEnsure, client.OptionCreate())
err = stack.ForAction(client.ActionStart).Run(ctx, client.ActionStart)
```

`ForAction` returns a new stack with only the resources that have the action.
Without it, `Run` reports `ErrUnsupportedAction` for the others.

To stop or delete, the order has to be the other way round. `ForAction` does not
do that for you:

```go
down := client.NewStack(c, client.StackWorkers(4), client.StackSortDescending())
down.Add(profile, image, network, web)

err := down.ForAction(client.ActionStop).Run(ctx, client.ActionStop)
err = down.ForAction(client.ActionDelete).Run(ctx, client.ActionDelete)
```

`Run` collects the errors of all resources. With `StackFailFast()` it stops at
the first group that failed.

## Priorities

Resources with the same priority run in parallel on a WorkerPool, and one group
finishes before the next one starts:

| Kind          | Priority | Config                |
| ------------- | -------- | --------------------- |
| Profile       | 512      | `ProfileConfig`       |
| Image         | 1024     | `ImageConfig`         |
| Network       | 2048     | `NetworkConfig`       |
| StorageVolume | 4096     | `StorageVolumeConfig` |
| Instance      | 8192     | `InstanceConfig`      |

`InstanceConfig.Priority` overrides it for one instance, which is how the
sidecars start before the services. Services start in parallel and wait for each
other through `InstanceConfig.Dependencies`.

```mermaid
flowchart LR
    subgraph asc["ensure, start: ascending"]
        direction LR
        A1["Profile<br/>512"] --> A2["Image<br/>1024"] --> A3["Network<br/>2048"] --> A4["StorageVolume<br/>4096"] --> A5["Instance<br/>8192"]
    end

    subgraph desc["stop, delete: descending"]
        direction LR
        D1["Instance<br/>8192"] --> D2["StorageVolume<br/>4096"] --> D3["Network<br/>2048"] --> D4["Image<br/>1024"] --> D5["Profile<br/>512"]
    end
```

## See Also

- [Architecture](../index.md) - where the client fits
- [iclient](../iclient.md) - the Incus client underneath
- [Progress](../progress.md) - what an action reports while it runs
