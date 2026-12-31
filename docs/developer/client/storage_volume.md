# Storage Volume

A volume can be ensured, started, deleted, backed up and restored like any other
resource. This page is about what is special: it can be filled when it is
created, and it can hold locks.

| Config field    | What it does                                                         |
| --------------- | -------------------------------------------------------------------- |
| `Shifted`       | `security.shifted`, so instances with different ID maps can share it |
| `Owner`, `User` | Who owns its root. Else the user of `ImageResource`                  |
| `HostPath`      | Copy this local directory into it on start                           |
| `Prefetch`      | Fill it from this path in `ImageResource` when it is created         |
| `External`      | It has to exist, and is never deleted                                |
| `Extensions`    | Raw Incus config, wins over what is generated                        |

The owner is written once, when the volume is created. `Start` compares it with
what the image wants now, and a difference is `ErrVolumeMismatch`.

## SFTP

```go
sc, err := vol.SFTP(ctx)
```

You get the full `github.com/pkg/sftp` client and close it yourself. For a file
that others read, write a temporary one and move it with `PosixRename`, so
nobody sees half of it.

Close it when the work is done. An open connection keeps the volume mounted.
Opening another one is cheap, since Incus already runs the process that serves
it.

Deleting the volume does not wait for connections, they just break.

## Prefetch

A new volume starts with what the image has at a path, as in Docker:

```go
vol, err := c.Resource(client.KindStorageVolume, "data", &client.StorageVolumeConfig{
    ImageResource: image,
    Prefetch:      "/var/lib/postgresql/data",
    Shifted:       true,
})
```

The files come from a stopped instance of the image, see
[Image - Reading the image](image.md#reading-the-image).

- Files and directories are copied with mode and owner. The root of the volume
  takes those of the directory in the image.
- Symlinks, devices, sockets and fifos are skipped, and a warning names them.
- Hard links become separate files.
- When the copy fails, the volume is deleted and the ensure fails. An
  application on half of its data would look fine and not be.

The size is not known before, so progress shows what was copied so far.

## VolumeLock

```go
lock, err := vol.Lock(ctx, sc, "image/alpine", 2*time.Minute)
if err != nil {
    return err
}

defer func() { _ = lock.Unlock() }()
```

`Lock` waits until it has the lock or `ctx` ends. The connection is yours, and
it has to stay open until `Unlock`. For locks between incus-compose runs use
[`Global().Lock`](locking.md), which brings the volume and the connection.

The last argument is called `stale`:

| `stale` | A crashed holder                                            | Use it for                         |
| ------- | ----------------------------------------------------------- | ---------------------------------- |
| `0`     | Blocks everybody until somebody deletes the file            | Rare work that an operator watches |
| `> 0`   | Is taken over once the lock was not refreshed for that long | Frequent work that nobody watches  |

```mermaid
flowchart TD
    S(["Lock(ctx, sc, name, stale)"]) --> OP["create the file,<br/>O_CREATE and O_EXCL"]
    OP -->|created| OWN["write owner and time"]
    OP -->|exists| ST{"stale > 0 and the time<br/>in it older than stale?"}

    ST -->|no| WAIT["wait 250 ms"]
    ST -->|yes| REAP["delete the file"]
    REAP --> WAIT
    WAIT --> OP

    OWN --> HELD(["held, with stale > 0<br/>the time is rewritten<br/>every stale / 3"])

    HELD --> UL(["Unlock()"])
    UL --> CHK{"file still names<br/>this owner?"}
    CHK -->|yes| DEL["delete the file"]
    CHK -->|no| KEEP["leave it, somebody<br/>took over"]
```

**The server's kernel does the locking.** `O_EXCL` goes through SFTP unchanged
and ends in one `openat` on the server. The volume file API of Incus can only
overwrite or append, so a lock on top of it would be a guess.

**The file has two lines:** the owner as `host:pid:random`, and the time of the
last refresh in nanoseconds. The owner never decides who has the lock, only
whether `Unlock` may delete the file.

**The time comes from the clock of the holder.** Machines that share a server
should agree on the time to well within `stale`. The file's modification time is
used only when there is no time in it.

Two callers may take over a dead lock at the same moment. Both then try to
create the file, and one of them wins.

## See Also

- [Locking](locking.md) - the locks incus-compose takes
- `client/resource_storage_volume_lock_test.go` - every case above as a test
