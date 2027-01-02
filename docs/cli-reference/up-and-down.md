# Up and Down

## up

Create and start the services.

```
incus-compose up [SERVICE...]
```

Without `--detach`, `up` shows the logs of the services until you press Ctrl-C,
which stops them.

| Option                 | Description                                                                                                    |
| ---------------------- | -------------------------------------------------------------------------------------------------------------- |
| `-d`, `--detach`       | Return as soon as the services are started                                                                     |
| `--no-start`           | Create the instances only, implies `--detach`                                                                  |
| `--recreate`           | Recreate all instances, changed or not. Without service names also the networks and the project's own sidecars |
| `--no-deps`            | Leave [linked services](index.md#linked-services) alone, and do not wait for them                              |
| `--scale`              | Number of instances, `web=3` (repeatable)                                                                      |
| `--remove-orphans`     | Remove instances of services that are no longer in the compose file. _Since v1.5.0_                            |
| `--timeout`            | Timeout for stopping and starting a service (default: 2m)                                                      |
| `--dependency-timeout` | How long to wait for `service_healthy` (default: 5m, `0` waits forever)                                        |

**Images**

| Option       | Description                                                                                                                           |
| ------------ | ------------------------------------------------------------------------------------------------------------------------------------- |
| `--pull`     | `always` asks the registry, `missing` or `policy` (default) only for images the server does not have, `never` fails if one is missing |
| `--build`    | [Build](../builds.md) again, and [recreate](../builds.md#what-build-recreates) the instances that use the image                       |
| `--no-build` | Never build, fail if an image is missing                                                                                              |
| `--builder`  | Preferred builder, a name or an absolute path                                                                                         |

**Sidecars, network and storage**

| Option                  | Description                                                                                                                    |
| ----------------------- | ------------------------------------------------------------------------------------------------------------------------------ |
| `--no-healthd`          | Do without [ic-healthd](../healthd.md): no health checks, no restarts                                                          |
| `--external-healthd`    | Use a [healthd of your own](../healthd.md#using-your-own-healthd)                                                              |
| `--healthd-scope`       | `global` (default) or `project`, see [Scope](../healthd.md#scope-one-daemon-or-one-per-project). _Since v1.2.0_                |
| `--healthd-incus`       | URL ic-healthd reaches Incus at                                                                                                |
| `--healthd-network`     | Network ic-healthd is attached to                                                                                              |
| `--healthd-binary`      | Run a local ic-healthd binary in the sidecar, for development                                                                  |
| `--no-dns`              | Do without [ic-dns](../dns.md). _Since v1.4.0_                                                                                 |
| `--network-driver`      | `auto` (default), `ovn` or `bridge`. _Since v1.4.0_                                                                            |
| `--network-uplink`      | Uplink for OVN networks, for example `incusbr0`. _Since v1.4.0_                                                                |
| `--allow-local-storage` | Allow more than one replica on a cluster [without shared storage](../extras.md#cluster-local-storage-override). _Since v1.4.0_ |

_Since v1.0.0_

### When an instance is recreated

`up` leaves an instance alone unless something about it changed:

- **Its image.** After a `pull`, a `--pull always` or a build, the image can be
  another one than the instance was created from. So `pull` followed by `up`
  rolls out a moved tag. A new image in the registry alone changes nothing.
- **Its service in the compose file.** Every instance carries a hash of its
  service. When the hash differs, the instance is recreated, and until then `ps`
  shows `(config changed)`.

`--recreate` recreates everything.

The hash covers the service after interpolation, with its `x-incus` and
`x-incus-compose` blocks, and the contents of its configs and secrets. It does
**not** cover:

- `build`, `pull_policy`, `scale`, `depends_on`, `profiles`, and `replicas`,
  `update_config` and `rollback_config` in `deploy`
- anything outside the service: the top-level `x-incus-compose` block and the
  definitions of networks and volumes
- where the project lives. Moving the directory recreates nothing

`incus-compose config --hash '*'` prints the hash of every service. The one an
instance was created from is in its `user.label.incus-compose.config-hash`.

_Since v1.4.0_. Instances from older versions have no hash and count as
unchanged.

_Changed in v1.4.2_: an image that was replaced counts after a `pull` too, not
only with `--pull always`.

_Changed in v1.5.2_: the contents of configs and secrets count, their paths do
not.

### Image override

Sometimes an instance should run another image than its service, for example
after an updater ran `incus rebuild` on it. Two keys tell `up` to accept that:

| Key                                    | Value                                                                  |
| -------------------------------------- | ---------------------------------------------------------------------- |
| `user.incus-compose.image-override`    | The image the instance runs                                            |
| `user.incus-compose.image-override-of` | The service image it replaces, as in the instance's `user.image_alias` |

```bash
incus-compose incus rebuild <fingerprint of the new image> web-1
incus-compose incus config set web-1 \
  user.incus-compose.image-override=docker.io/library/busybox:1.37-glibc \
  user.incus-compose.image-override-of=<user.image_alias of web-1>
```

The override holds as long as both keys are set and the compose file names the
same image as `image-override-of`. Then:

- a `pull`, or `up --pull always`, does not recreate the instance
- a change to the rest of the service recreates it on the override, with both
  keys kept. The image is fetched as `--pull` allows. If that fails, the
  instance keeps running and `up` fails, or skips the batch when
  `failure_action` is `continue`

The instance goes back to the image in the compose file with `--recreate`, when
`--build` built a new image for its service, or when the compose file names
another image. You can also remove both keys with `incus config unset` and run
`up`.

incus-compose never sets these keys itself.

_Since v1.5.0_

## down

Stop and remove the instances and networks. Volumes and images stay.

```
incus-compose down [SERVICE...]
```

| Option               | Description                                                                                             |
| -------------------- | ------------------------------------------------------------------------------------------------------- |
| `--volumes`, `-v`    | Delete the volumes too                                                                                  |
| `--images`           | Delete the project's images too, including old ones an instance still ran. The shared image cache stays |
| `--rmi`              | `local` or `all`, both the same as `--images`                                                           |
| `--project`          | Delete the whole Incus project, volumes included                                                        |
| `--remove-orphans`   | Remove instances of services that are no longer in the compose file. _Since v1.5.0_                     |
| `--timeout`          | Timeout for stopping (default: 2m)                                                                      |
| `--no-deps`          | Leave [linked services](index.md#linked-services) alone                                                 |
| `--no-networks`      | Leave the networks alone                                                                                |
| `--no-healthd`       | Leave the project's own ic-healthd alone. _Since v1.1.0_                                                |
| `--external-healthd` | The project uses a [healthd of your own](../healthd.md#using-your-own-healthd)                          |
| `--no-dns`           | Leave the project's own ic-dns alone. _Since v1.4.0_                                                    |
| `--scale`            | Number of instances, if it differs from the compose file. _Since v1.1.0_                                |

`--project` removes everything in the Incus project, including instances,
volumes and images you added by hand. It cannot be combined with service names.

Without an Incus project `down` says so and succeeds. `down --project` then
still removes what a project deleted by hand leaves behind: the certificates of
its sidecars, its bridge networks and its DNS setup.

`down` never touches the shared sidecars.

Volumes that
[an image declares](../compose-compatibility/volumes.md#image-volumes) are found
through the instance. After a plain `down` there is no instance left, so a later
`down --volumes` misses them. They are used again on the next `up`, and
`down --project` deletes them.

_Since v1.0.0_. `-v` since v1.5.2.

## Environment variables

Every option except `up --recreate`, `down --project` and `down --volumes` can
also be set with a variable, named `INCUS_COMPOSE_<COMMAND>_<FLAG>`. See
[Environment Variables](../environment-variables.md#cli-configuration) for the
ones that several commands share.
