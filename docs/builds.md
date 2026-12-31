# Builds

incus-compose builds the services that have a `build:` block and imports the
result into Incus as an image.

A Dockerfile build needs `buildah`, `podman` or `docker` on the machine that
runs incus-compose. A [`nix2container`](#built-in-nix2container-builder) build
needs only `nix`.

```yaml
services:
  web:
    image: localhost/web:latest
    build:
      context: .
      dockerfile: Containerfile
```

```bash
incus-compose build              # build every service with a build: block
incus-compose build web worker   # build these two
incus-compose up                 # build what is missing, then start
incus-compose up --build         # build first, even if the image exists
incus-compose up --no-build      # never build, fail if an image is missing
```

`build: .` is short for `context: .`. Without `image:` the image is called
`localhost/<service>`, which is
[shared between projects](#the-cache-key-is-the-image-name), so set one.

_Since v1.0.0_

## Choosing the builder

The first match wins:

1. `build.x-incus-compose.builder` in the compose file, see
   [Custom Builders](#custom-builders-and-nix2container)
2. `--builder` on `build`, `up` and `run`, or its variable, such as
   `INCUS_COMPOSE_BUILD_BUILDER` and `INCUS_COMPOSE_UP_BUILDER`
3. `buildah`, `podman` or `docker`, in this order, whichever is in `PATH`

```bash
incus-compose build --builder podman
INCUS_COMPOSE_UP_BUILDER=docker incus-compose up --build
```

If there is none, the services with `build:` fail with an error.

_Since v1.0.0_. `buildah` since v1.1.0, `build.x-incus-compose.builder` since
v1.4.0.

## Image Caching

A built image goes into the shared image cache first and is copied into your
project from there, the same way as a pulled image.

```mermaid
flowchart LR
    B[builder<br/>or registry] -->|only on a cache miss| C[(image cache<br/>shared)]
    C -->|copy| P1[project A]
    C -->|copy| P2[project B]
    C -->|copy| P3[project C]
```

The cache is checked **before** the builder runs. The first `up` anywhere
builds, and every `up` after that copies, in the same project or another one,
from the same machine or another one. A machine without a builder can therefore
run an image that someone else built.

> **Warning:** Editing your Dockerfile or build context does **not** trigger a
> rebuild, because the image name stays the same. Pass `--build`, or bump the
> tag in `image:`. `docker compose` works the same way.

_Since v1.2.0_

### The cache key is the image name

The image name, together with the platform, is all that identifies an image in
the cache:

| Compose                    | Name in Incus                    |
| -------------------------- | -------------------------------- |
| `image: ghcr.io/me/app:v1` | `ghcr.io/me/app:v1`              |
| `image: myapp:latest`      | `docker.io/library/myapp:latest` |
| no `image:`, service `web` | `local/web:latest`               |

The project, the build context and the Dockerfile do not count. Two builds with
the same image name share one entry, and the last one to finish wins for both.
Two projects that each build a service called `web` without `image:` therefore
overwrite each other. Set `image:` on every service that builds, and use
different names for different content.

`no_cache: true` keeps a build out of the shared cache. It goes straight into
the project, and every project builds its own:

```yaml
services:
  web:
    build:
      context: .
      no_cache: true
```

`--image-cache ""` does the same for all images.

_Since v1.1.0_

## Reusing a built image across projects

Give the service an explicit `image:` name. Every project that uses the name
gets the cached image, with or without a `build:` block of its own:

```yaml
# the project that builds
services:
  myapp:
    image: ghcr.io/example/myapp:v1
    build:
      context: .
```

```yaml
# a project that only uses it
services:
  web:
    image: ghcr.io/example/myapp:v1
```

Leave out `build:` when the other project has no access to the build context, or
when a missing image should be an error instead of a build.

Use a new tag (`:v2`) when the content changes. Projects that already hold a
copy of `:v1` do not notice when it is replaced in the cache.

_Since v1.1.0_

## up build behavior

```mermaid
flowchart TD
    S([up]) --> B{"service has build:?"}
    B -->|no| PULL[the pull path]
    B -->|yes| NB{--no-build?}

    NB -->|yes| MISS{image present anywhere?}
    MISS -->|no| FAIL([fail])
    MISS -->|yes| USE([use it])

    NB -->|no| FB{--build?}
    FB -->|yes| BUILD[run the builder]
    FB -->|no| INP{already in the project?}

    INP -->|yes| USE
    INP -->|no| INC{alias in the shared cache?}
    INC -->|yes| COPY[copy cache to project]
    INC -->|no| BUILD

    BUILD --> IMP["import into the cache,<br/>unless no_cache: true"]
    IMP --> COPY
    COPY --> USE
```

| Command                       | Behavior                                                                  |
| ----------------------------- | ------------------------------------------------------------------------- |
| `incus-compose up`            | Builds only when neither the project nor the cache has the image          |
| `incus-compose up --build`    | Always builds, replaces the image and recreates the instances that use it |
| `incus-compose up --no-build` | Never builds, fails if a built image is missing                           |

## What --build recreates

An instance is created from an image, so replacing the image leaves the running
instance on the old one. `--build` therefore recreates the instances of every
service whose image it built - including a service that only _consumes_ an image
another service builds:

```yaml
services:
  app:
    image: localhost/app:latest
    build:
      context: .
  worker:
    image: localhost/app:latest # recreated as well
  db:
    image: docker.io/postgres:16-alpine # left alone
```

Nothing else is touched: services without a built image keep running, and so do
volumes, networks and the ic-healthd sidecar. Naming services (`up --build app`)
narrows it further, to the built services in that scope. `--recreate` is the
bigger hammer, recreating the whole project whether it was built or not.

_Changed in v1.2.0_: `--build` used to rebuild the image and leave the instances
on the old one until `--recreate` was passed too.

## Supported build options

| Option              | Support                                                                                                                                                                                                                                                                                         |
| ------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `context`           | Build context directory. Relative paths are resolved by compose-go. Defaults to `.` when `x-incus-compose.builder` is set.                                                                                                                                                                      |
| `dockerfile`        | Alternate Dockerfile or Containerfile path, resolved relative to `context` (absolute paths are used as given). Defaults to `Dockerfile`; when the context has no `Dockerfile` but has a `Containerfile`, the `Containerfile` is used. This applies to an explicit `dockerfile: Dockerfile` too. |
| `dockerfile_inline` | Inline Dockerfile content. incus-compose writes it to a temporary file before invoking the builder.                                                                                                                                                                                             |
| `args`              | Build arguments, passed as `--build-arg KEY=VALUE` (or environment variables for custom builders). Args without values are ignored.                                                                                                                                                             |
| `no_cache`          | Passed as `--no-cache` to the builder; also skips the shared image cache for this build (see [Image Caching](#image-caching)).                                                                                                                                                                  |
| `pull`              | Passed as `--pull`.                                                                                                                                                                                                                                                                             |
| `target`            | Multi-stage build target, passed as `--target`.                                                                                                                                                                                                                                                 |
| `platforms`         | A single platform is supported. Multiple platforms are rejected.                                                                                                                                                                                                                                |
| service `platform`  | Used as the build platform when `build.platforms` is not set.                                                                                                                                                                                                                                   |
| `x-incus-compose`   | Custom builder configuration (`builder` and `args`); see [Custom Builders and nix2container](#custom-builders-and-nix2container).                                                                                                                                                               |

_Changed in v1.5.0_: a `Containerfile` is found without `dockerfile`.

## Custom Builders and nix2container

Set `x-incus-compose` inside a service's `build:` block to build an image with
`nix2container` or an external builder binary instead of a Dockerfile builder.
When `builder` is set and `context` is omitted, `context` defaults to `.`.

_Since v1.4.0_

### Built-in `nix2container` builder

When `builder: nix2container` is set, incus-compose evaluates the flake target
passed in `args[0]` with `nix build --json` and assembles the OCI rootfs and
image configuration in-process - no `docker`, `podman`, `buildah` or `skopeo` is
needed:

```yaml
services:
  cache:
    image: ghcr.io/nix-containers/images/valkey:latest
    build:
      x-incus-compose:
        builder: nix2container
        args:
          - github:nix-containers/images#valkey

  api:
    image: nix2container-api:latest
    build:
      context: ./api
      x-incus-compose:
        builder: nix2container
        args:
          - .#api
```

Target architectures (`x86_64` -> `x86_64-linux`, `aarch64` -> `aarch64-linux`)
are mapped automatically when rewriting flake outputs for the target Incus
server architecture.

Further `args` are passed to `nix build` as they are. A flake builds the
revisions in its `flake.lock`; to build the latest commit of an input on every
build, without changing the lock, override it:

```yaml
services:
  site:
    image: localhost/site:latest
    build:
      context: .
      x-incus-compose:
        builder: nix2container
        args:
          - .#server
          - --refresh
          - --override-input
          - site-src
          - github:example/site
```

`--refresh` skips Nix's download cache, which otherwise reuses a branch lookup
for an hour.

_Changed in v1.5.3_: further `args` are passed to `nix build`. Before, they were
ignored.

### External custom builders

Any other `builder` value is resolved as an executable name or path and invoked
with `args` in the build `context` directory. incus-compose passes the following
environment variables to the builder process:

- `TARGETPLATFORM` (e.g. `linux/amd64`)
- `TARGETOS` (`linux`)
- `TARGETARCH` (e.g. `amd64` or `x86_64`)
- `IMAGE_NAME` (resolved Incus image alias)
- `INCUS_PROJECT` (target Incus project name)
- Every `KEY=VALUE` entry from `build.args`

The builder must write a JSON object to stdout naming the generated rootfs
tarball and OCI image config JSON file (temporary files are cleaned up by
incus-compose after import):

```json
{
  "rootfs": "/tmp/my-builder-xxx/rootfs.tar",
  "config": "/tmp/my-builder-xxx/config.json"
}
```

## Platform handling

Built images must match an architecture supported by the target Incus server.

Without a `platform` in the compose file, the first architecture the server
reports is the target: a server reporting `x86_64, i686` gets a `linux/amd64`
build. The architectures map like this:

| Incus architecture | Builder platform |
| ------------------ | ---------------- |
| `x86_64`           | `linux/amd64`    |
| `i686`             | `linux/386`      |
| `aarch64`          | `linux/arm64`    |
| `armv7`, `armv7l`  | `linux/arm/v7`   |
| `armv6`, `armv6l`  | `linux/arm/v6`   |
| `ppc64le`          | `linux/ppc64le`  |
| `s390x`            | `linux/s390x`    |
| `riscv64`          | `linux/riscv64`  |

If a service requests a platform that Incus does not report as supported, the
build fails before invoking the builder.

## Build command options

```bash
incus-compose build [SERVICE...]
```

| Option       | Description                                                                                                                                                                               |
| ------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--builder`  | Builder to use, a name or an absolute path; see [Choosing the builder](#choosing-the-builder)                                                                                             |
| `--no-cache` | Skip the builder's layer cache and the shared image cache, like `build.no_cache: true`                                                                                                    |
| `--pull`     | Pull policy for the images this build depends on: `always`, `missing`, `never` or `policy`. To refresh the base image, set `build.pull: true`, which the builder gets as its own `--pull` |

## Unsupported build options

The following Compose build options are currently not implemented:

- `additional_contexts`
- `cache_from`
- `cache_to`
- `entitlements`
- `extra_hosts`
- `isolation`
- `labels`
- `network`
- `privileged`
- `provenance`
- `sbom`
- `secrets`
- `shm_size`
- `ssh`
- `tags`
- `ulimits`

`tags` are ignored on purpose: the project finds its image by the name in
`image:`, and extra tags would not change what runs.

## See Also

- [CLI Reference](cli-reference/images.md#build) - `build` command flags and
  `up` build behavior
- [Compose Compatibility](compose-compatibility/index.md) - overall feature
  support
- [Getting Started](getting-started/index.md) - first project walkthrough
