# Volumes

Supported:

- named volumes, as Incus storage volumes
- [external volumes](#external-volumes)
- volumes an [image declares](#image-volumes)
- bind mounts: directly when Incus runs on your machine, or
  [copied](../extras.md#volume-seeding) to any server. For a path on the server
  itself see [Remote bind mounts](../extras.md#remote-bind-mounts)
- `read_only`
- `tmpfs`, with an optional `size`
- the storage pool, with [`x-incus-compose.pool`](../extras.md#volume-pool)
- any Incus option, with [`x-incus`](../extras.md#volumes)

Not supported: `driver_opts`, `subpath` and `labels`.

Files in a volume
[belong to the user of the image](differences.md#volume-permissions).

## Volume Names

The Incus volume is named `vol-` plus the name in the compose file. `name:`
replaces the second part. Uppercase letters, underscores and special characters
are converted.

```yaml
services:
  app:
    image: docker.io/library/alpine:latest
    volumes:
      - photos:/data

volumes:
  photos:
    name: family-photos # the Incus volume is vol-family-photos
```

`incus-compose list` shows both names.

_`name:` since v1.5.0_

## External Volumes

With `external: true` a volume that exists in Incus is used. incus-compose never
creates or deletes it, and `up` fails when it is missing.

```yaml
services:
  app:
    image: docker.io/library/alpine:latest
    volumes:
      - photos:/data

volumes:
  photos:
    external: true
    name: family-photos # when the Incus volume has another name
```

An external volume has no `vol-` prefix. It has to be in the Incus project of
the compose project, and in the storage pool the service uses. To create it
there before the first `up`:

```bash
incus-compose incus storage volume create default family-photos
```

Its files keep the owner they have.

> **Warning:** `down --project` deletes the Incus project and everything in it,
> external volumes included. [Back up](../cli-reference/extensions/backup.md)
> what you want to keep.

_Since v1.0.0_

## Image Volumes

A path that the image declares as `VOLUME` gets a storage volume, so its data
survives:

```yaml
services:
  store:
    image: ghcr.io/isso-comments/isso:latest # declares /config and /db
```

The volume is named after the service and the path, here `vol-auto-store-db`,
and all replicas share it. To choose the pool or the size, or to not keep the
data, mount something at that path yourself:

```yaml
services:
  store:
    image: ghcr.io/isso-comments/isso:latest
    volumes:
      - db:/db
      - type: tmpfs
        target: /config # empty on every start
```

`down --volumes` deletes these volumes only together with their instances. After
a plain `down` they stay, the next `up` uses them again, and `down --project`
deletes them.

To turn this off for a project:

```yaml
x-incus-compose:
  auto-volumes: false
```

> **Only volumes last.** What a service writes outside a mount is gone when its
> instance is
> [recreated](../cli-reference/up-and-down.md#when-an-instance-is-recreated).

_Since v1.3.0_

## Prefetching

A new, empty volume is filled with what the image has at that path, as with
docker:

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    volumes:
      - conf:/etc/nginx/conf.d # starts with the image's default.conf

volumes:
  conf:
```

This happens once, when the volume is created, and never for bind mounts. To
keep the volume empty:

```yaml
volumes:
  - type: volume
    source: conf
    target: /etc/nginx/conf.d
    volume:
      nocopy: true
```

Files and directories are copied with their mode and owner. Symlinks, devices,
sockets and pipes are skipped, with a warning.

_Since v1.3.0_
