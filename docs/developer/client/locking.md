# Locking

Several incus-compose runs, on one machine or on many, can work against the same
Incus server at the same time. Locks keep them from getting in each other's way
where they share something: the image cache, the helper volume, the shared
network and the global project.

A lock is a file on the storage volume `locks` in the global project, taken with
`O_EXCL` over SFTP. The server decides who gets it, so it works between machines
too. How the file works is in
[Storage Volume - VolumeLock](storage_volume.md#volumelock).

The CLI sets the global project from `--global-project`, `incus-compose` by
default. As a library, `ClientGlobalProject` and `ClientLocksVolume` set the
names.

## Taking One

```go
release, err := c.Global().Lock(ctx, "tools/copy/blog", 2*time.Minute)
if err != nil {
    return err
}

defer release()
```

The last argument says how long a lock may go without a sign of life before
somebody else takes it over. A holder that lives refreshes it, a crashed one
does not.

Locks in use:

| Name                | Protects                                              |
| ------------------- | ----------------------------------------------------- |
| `global`            | The global project itself                             |
| `image/<alias>`     | One image in the cache, see [Image](image.md#locking) |
| `network/icompose0` | The ACLs and DNS settings of the shared network       |
| `tools/copy/<name>` | A project's copy of the helper volume                 |

## Three Methods

| Method              | Waits for `global` first | Use it for                                 |
| ------------------- | ------------------------ | ------------------------------------------ |
| `Lock`              | Yes                      | Everything                                 |
| `LockGlobalProject` | It is `global`           | Changing the global project or its content |
| `LockDirect`        | No                       | The building block of the other two        |

`Lock` takes `global`, releases it at once, and then takes the lock you asked
for:

```mermaid
sequenceDiagram
    participant A as up, upgrades the global project
    participant L as locks volume
    participant B as up, pulls an image

    A->>L: lock global
    B->>L: lock global
    Note over B: waits
    A->>L: release global
    L-->>B: has global
    B->>L: release global
    B->>L: lock image/...
    Note over B: pulls
    B->>L: release image/...
```

`global` is a gate. The locks volume is inside the global project, and an
upgrade deletes that project. Whoever passes the gate knows that no upgrade is
running. As it is released at once, normal work does not queue up behind it.

`LockDirect` creates the global project and the volume when they are missing.
`LockGlobalProject` repeats a failed setup five times, 250 ms apart, because the
project may be on its way out just then. Waiting for a lock that somebody holds
has no limit other than `ctx`.

## Upgrading The Global Project

Global projects from before OVN support have a bridge network. On a server with
OVN, `upgradeGlobalProject` in `cmd/incus-compose/sidecar.go` replaces them:

1. Return if the network was set by hand, the server has no OVN, or there is
   nothing old. That is the normal case, and it takes no lock.
2. Take `global` and look again, since another run may have been faster.
3. Release it, because the volume it is on goes away with the project.
4. Delete the certificates of the sidecars, the project, and an `icompose0` in
   the `default` project.
5. Start over. Now nothing old is left, and the caller creates everything new.

## See Also

- [Storage Volume](storage_volume.md) - the lock file
- [Image](image.md) - the most frequent user
