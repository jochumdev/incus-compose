# Errors

Errors in the client package are sentinels with context added to them, so a
caller can check what happened and a user can read where.

```go
err := client.RunAction(ctx, web, client.ActionEnsure)
if errors.Is(err, client.ErrNotFound) {
    // not there
}
```

## The Resource Is Added For You

Every action ends in the after hook of the client, and that one names the
resource: a `*client.Error` gets `.WithResource(r)`, anything else becomes
`ErrUnknown.WithResource(r).Wrap(err)`. So code inside a resource does not add
it.

Joined errors each get the resource. Text around a `*client.Error`, as in
`fmt.Errorf("pre_start failed: %w", err)`, is kept.

## Sentinels

| Error                                  | Meaning                                                                             |
| -------------------------------------- | ----------------------------------------------------------------------------------- |
| `ErrNotFound`                          | The resource does not exist                                                         |
| `ErrNotEnsured`                        | The action needs an ensured resource                                                |
| `ErrDependencyNotEnsured`              | A resource this one needs is not ensured                                            |
| `ErrRunning`, `ErrNotRunning`          | Already running, or not running                                                     |
| `ErrPaused`, `ErrNotPaused`            | Already paused, or not paused                                                       |
| `ErrCreate`, `ErrDelete`               | Creating or deleting failed                                                         |
| `ErrOperation`                         | An Incus operation failed                                                           |
| `ErrAborted`                           | A hook stopped the action                                                           |
| `ErrUnsupportedAction`                 | The resource does not have this action                                              |
| `ErrUnknownResource`                   | Unknown kind of resource                                                            |
| `ErrUnknownConfig`                     | The config does not belong to this kind                                             |
| `ErrInvalidFormat`                     | A value that cannot be parsed                                                       |
| `ErrNilPointer`                        | Something required was nil                                                          |
| `ErrUnknown`                           | Wraps any error that is not a `*client.Error`                                       |
| **Connection**                         |                                                                                     |
| `ErrDisconnected`                      | The client is not connected                                                         |
| `ErrConnectionFailed`                  | Connecting failed                                                                   |
| `ErrServerNotListening`                | `core.https_address` is not set, and the image cache needs it                       |
| `ErrServerTooOld`                      | Incus is older than the supported versions                                          |
| `ErrRestricted`                        | A restricted certificate was asked to change a project or to create a sidecar token |
| **Images**                             |                                                                                     |
| `ErrImageRequired`                     | The instance has no image                                                           |
| `ErrImageSource`                       | The source of the image cannot be used                                              |
| `ErrNoPlatform`                        | The image does not exist for this architecture                                      |
| `ErrPlatformConflict`                  | Two services want the same image for two architectures                              |
| `ErrNoSuchUser`                        | The image does not have this user or group                                          |
| **Devices, volumes, networks**         |                                                                                     |
| `ErrDeviceConflict`                    | Two devices with the same name                                                      |
| `ErrBadDeviceConfig`                   | A device config that cannot work                                                    |
| `ErrVolumeMismatch`                    | The volume was created for another UID or GID                                       |
| `ErrVolumeInUse`                       | An instance still uses the volume                                                   |
| `ErrNotExternal`                       | The network is not external                                                         |
| `ErrACLInternalNetwork`                | An ACL rule points at an internal network                                           |
| **Backups**                            |                                                                                     |
| `ErrBackupFailed`, `ErrBackupNotFound` | A backup failed, or does not exist                                                  |
| `ErrRestoreFailed`                     | A restore failed                                                                    |

`errors.As` gives you the `*client.Error`, `errors.Unwrap` the error it wraps.

Some of these are warnings: `Severity()` returns `slog.LevelWarn` for the
running, paused, not-ensured and volume-in-use ones. `client.Severity(err)`
returns the highest one of joined errors. `c.IgnoreError(action, err)` drops one
for the rest of the session, which is how `down` accepts what is already gone.
Errors joined to it are kept.

## Adding Context

Each `With...` method returns a new error with the same sentinel, so `errors.Is`
keeps working:

```go
return ErrNotFound.WithKindName(KindInstance, "web")
return ErrOperation.WithAction(ActionEnsure)
return ErrInvalidFormat.WithText("expected host:port")
return ErrOperation.WithText("stopping instance").Wrap(incusErr)
```

> **Only wrap a real error.** `Wrap(nil)` is an error without a cause, not
> `nil`. Wrapping without checking turns a success into a failure.

## See Also

- [Hooks](hooks.md) - where the resource is added
- [iclient - Errors](../iclient.md#errors) - the sentinels one layer below
