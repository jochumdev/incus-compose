# Instance

The instance is where everything else comes together: it needs an image, sits on
networks, mounts volumes and has to know which user it runs as.

## Config

The fields you meet most, see `InstanceConfig` in `client/resource_instance.go`
for all of them:

| Field                   | What it does                                                             |
| ----------------------- | ------------------------------------------------------------------------ |
| `Image`                 | The image to create it from, required                                    |
| `Resources`             | Resources that must be ensured before it is created                      |
| `Dependencies`          | Instances to wait for on start, with the health status each has to reach |
| `Devices`               | Networks, ports, volumes, binds and tmpfs, see below                     |
| `ExtraDevices`          | Raw Incus devices from `x-incus-compose.devices`                         |
| `Extensions`            | Raw Incus config keys. They win over what incus-compose sets             |
| `Files`                 | Files pushed into the instance, such as configs and secrets              |
| `User`, `Owner`         | Who it runs as: the compose `user:`, or numbers already resolved         |
| `Entrypoint`, `Command` | Compose `entrypoint:` and `command:`                                     |
| `PreRun`, `PostRun`     | The `pre_start` and `post_start` hooks                                   |
| `NoAutoVolumes`         | Leaves the paths the image declares as volumes alone                     |
| `Target`                | Cluster member or `@group`                                               |
| `ConfigHash`            | Hash of the service, to notice later that it changed                     |

## Devices

An `InstanceDevice` has a name and a config, and the config a type:

```go
// Port: "8080:80"
InstanceDeviceConfig{
    DeviceType: InstanceDeviceTypeProxy,
    Proxy: InstanceDeviceProxyConfig{
        ListenType: "tcp", ListenAddr: "0.0.0.0", ListenPort: 8080,
        ConnectType: "tcp", ConnectAddr: "127.0.0.1", ConnectPort: 80,
    },
}

// Named volume. A bind mount is the same without StorageVolumeConfig, and with
// a host path as the source.
InstanceDeviceConfig{
    DeviceType: InstanceDeviceTypeDisk,
    Disk: InstanceDeviceDiskConfig{
        StorageVolumeConfig: &StorageVolumeConfig{},
        Source: "data", Path: "/data", Shift: true,
    },
}

// Network
InstanceDeviceConfig{DeviceType: InstanceDeviceTypeNic, Network: network}

// tmpfs
InstanceDeviceConfig{
    DeviceType: InstanceDeviceTypeTmpfs,
    Tmpfs: InstanceDeviceTmpfsConfig{Path: "/tmp"},
}
```

`Extensions` on a device adds raw keys, which win over the generated ones. For
any other device type it is the whole config.

A proxy with `ListenPort: 0` gets a free port from `ListenRange` when the
instance is created. Incus could pick one itself, but records it nowhere, and a
NAT proxy cannot use one at all.

## Ensure

An instance is created with one request, all devices included:

```mermaid
flowchart TD
    S([Ensure]) --> EX{exists?}
    EX -->|yes| ADD["add config keys<br/>it does not have yet"]
    ADD --> DONE([ensured])
    EX -->|"no, without OptionCreate"| NF([ErrNotFound])
    EX -->|"no, with OptionCreate"| DEP{"Resources and image<br/>ensured?"}

    DEP -->|no| DEPERR([ErrDependencyNotEnsured])
    DEP -->|yes| USR["resolve the user:<br/>Owner, else User,<br/>else the image's USER"]
    USR --> VOL["volumes for the paths<br/>the image declares"]
    VOL --> DEV["claim free ports,<br/>build the device map"]
    DEV --> CR["CreateInstance"]
    CR --> DONE
```

`Ensure` does not ensure what the instance needs. The [Stack](index.md#stack)
did that before, because those resources have a lower priority.

An existing instance only gets keys it does not have. A changed value needs a
new instance, which is what the config hash is for.

The numeric user is known before anything is created. It goes into the volumes
as `initial.uid` and `initial.gid`, and into the instance as `oci.uid` and
`oci.gid` when it differs from the image's own. See
[Image - ResolveUser](image.md#resolveuser) for names.

A root disk is added when neither the devices nor a profile have one.

## Image Volumes

The `VOLUME` paths of an image are in `ImageState.Volumes`. Each gets a volume
of its own, unless a device already covers it, so the compose file wins wherever
it says something:

```
for each path the image declares
  a device at, above or below it?   -> leave it alone
  otherwise                         -> volume auto-<service>-<path>, mounted at it
```

The volume starts with what the image has at that path, see
[Prefetch](storage_volume.md#prefetch). The `auto-` prefix keeps its name apart
from the volumes in the compose file.

Nothing is nested: with a device above or below a declared path, the path is
skipped. Docker mounts it anyway.

The device is named `imgvol-<path>`. That is how `Ensure` finds these volumes
again on an instance another process created, and how `Delete` with
`OptionVolumes` removes them. The replicas of a service share them, so every
delete but the last finds the volume in use, which is ignored.

## Bind Mounts

The client passes a disk device without `StorageVolumeConfig` to Incus as it is.
The rules are one level up, in `instanceVolumeDevices` in `project/instance.go`,
because they are about the compose file:

| The volume                                                      | What happens                                                                 |
| --------------------------------------------------------------- | ---------------------------------------------------------------------------- |
| A plain bind mount                                              | Refused with `not on the same host` unless Incus runs on this machine        |
| With `x-incus-compose.seed: true`                               | A directory is copied into a volume, a file is pushed. Works with any server |
| With `x-incus-compose.remote: true`, or `--allow-remote-mounts` | The path goes to Incus unchecked, and has to exist on the server             |

Incus opens the source path on its own filesystem, so a path from another
machine would not be there. `GlobalClient.SameHost()` answers yes for a unix
socket, and otherwise compares the addresses of the remote with the local
interfaces, so it works over HTTPS too.

## Start And Stop

`Start` waits for the `Dependencies`, runs `pre_start`, starts the instance,
pushes files, runs `post_start`, and then waits for the health check if there is
one. An instance that already runs is `ErrRunning`.

`Stop` asks for a shutdown within `OptionTimeout`. Incus reports a failure when
the time is up and leaves the instance running, so `Stop` then kills it, as
Docker does. `OptionForce` kills right away.

`Pause` and `Unpause` freeze and thaw. `Frozen()` and `Running()` are never true
together.

`Stop` and `Pause` set `user.healthcheck.stopped` before they act, `Start` and
`Unpause` clear it. It tells ic-healthd that the instance is down on purpose.
Without it, the restart policy would bring it back.

## See Also

- [Storage Volume](storage_volume.md) - the volumes an instance mounts
- [Image](image.md) - where the user, entrypoint and volumes come from
- [ic-healthd Internals](../healthd.md) - who reads the health keys
