# Image

An image passes through up to three places:

| Place   | What it is                                                                    |
| ------- | ----------------------------------------------------------------------------- |
| Source  | A registry, a native Incus remote, or the local builder                       |
| Cache   | The Incus project `incus-compose-cache`, shared by all projects on the server |
| Project | The compose project's own copy, which its instances are created from          |

Compose projects have `features.images=true`, so each one has an image store of
its own. `down` removes the project's copy, and the cache stays. The next `up`
then needs no registry.

## The Store

The whole flow turns on one idea:

```
store = cache, or the project when caching is off (--image-cache "")
```

`Ensure` is two hops, and each is skipped when the image is already there:

```mermaid
flowchart LR
    subgraph on["caching on (default)"]
        direction LR
        S1[source] -->|hop A| C1[(cache project<br/>= store)]
        C1 -->|hop B| P1[compose project]
    end

    subgraph off["caching off (--image-cache '')"]
        direction LR
        S2[source] -->|hop A| P2[compose project<br/>= store]
    end
```

## Ensure

### Pulled Images

```mermaid
flowchart TD
    S([Ensure]) --> P{in the project?}
    P -->|yes| DONE([ensured])
    P -->|"no, without OptionCreate"| NF([ErrNotFound])
    P -->|"no, with OptionCreate"| LK["lock the alias"]
    LK --> ST{in the store?}
    ST -->|yes| UL["unlock"]
    ST -->|"no, --pull never"| NF
    ST -->|no| PULL["hop A: Incus pulls it,<br/>the OCI config becomes<br/>image properties"]
    PULL --> UL
    UL --> CP["hop B: copy to the project"]
    CP --> DONE
```

**A stored image is used without asking anybody.** The source is contacted only
when the store does not have it. A newer image behind the same tag is the
caller's business, see [Refresh](#refresh).

A create that failed reads the project once more and takes what is there, so
losing a race against another run is not an error.

### Built Images

A service with `build:` has the builder as its source:

```mermaid
flowchart TD
    S([Ensure]) --> F{--build?}
    F -->|no| P{in the project<br/>or the store?}
    P -->|yes| DONE(["ensured,<br/>copied if needed"])
    P -->|no| B
    F -->|yes| B["run the builder,<br/>without a lock"]
    B --> LK["lock the alias"]
    LK --> UP["replace the stored one,<br/>unlock"]
    UP --> CP["copy to the project"]
    CP --> DONE
```

This is what makes "build once, use many" work: the first `up` anywhere builds,
and every project after it copies. A client without a builder can use an image
that somebody else built.

Only the import holds the lock, so a slow build holds up nobody.

A build can only target an architecture the connected server runs, because that
server has to import it. `no_cache: true` builds straight into the project.

For the user's view see [Builds](../../builds.md).

## One Alias Per Platform

An alias points at one image, and on a cluster the cache serves members of
different architectures. So the alias in the cache carries the platform:

```
docker.io/library/alpine:3.20/amd64
docker.io/library/alpine:3.20/arm64
```

It comes from `ImageConfig.Platform`, else from the connected server. The copy
in the project has the plain reference, and is replaced when it turns out to be
for another architecture.

**An OCI pull asks for a digest, not for the tag.** The client reads the index
from the registry, picks the manifest for the platform and has Incus pull
`reference@sha256:...`. Given a tag, Incus would take the architecture of
whichever cluster member does the pull.

Other sources cannot be asked for one architecture. The image is checked after
it arrived, and removed again with `ErrNoPlatform` when it is the wrong one.

## References

| Reference                       | Remote      | Alias                             |
| ------------------------------- | ----------- | --------------------------------- |
| `nginx:alpine`                  | `docker.io` | `docker.io/library/nginx:alpine`  |
| `docker.io/library/alpine:3.18` | `docker.io` | `docker.io/library/alpine:3.18`   |
| `ghcr.io/myorg/myapp:v1.0`      | `ghcr.io`   | `ghcr.io/myorg/myapp:v1.0`        |
| `alpine`                        | `docker.io` | `docker.io/library/alpine:latest` |
| `localhost/myapp:dev`           | `local`     | `local/myapp:dev`                 |
| `images:alpine/edge`            | `images`    | `images:alpine/edge`              |

A prefix that is a remote in the Incus configuration makes it a native
`remote:image` reference. Everything else is read the Docker way.

The alias is `Image.IncusName()`, so `nginx:alpine` and
`docker.io/library/nginx:alpine` are one resource.

The registries in `client.WellKnownRegistries` work without setup. Any other has
to be an Incus remote, and a remote wins over a well-known one of the same name:

```bash
incus remote add --protocol oci registry.example.com https://registry.example.com
```

Incus does the pull. The client reads manifests and configs from the registry,
but never the layers.

## Config

```go
img, err := c.Resource(client.KindImage, "nginx:alpine", &client.ImageConfig{
    CacheProject: "my-image-cache",
    Platform:     "linux/arm64",
})
```

| Field          | What it does                                                       |
| -------------- | ------------------------------------------------------------------ |
| `CacheProject` | Project to cache in, created when missing                          |
| `CacheClient`  | A project client to cache in, wins over `CacheProject`             |
| `Platform`     | OCI platform, empty means the server's architecture                |
| `Build`        | Makes it a built image. `Build.Platform` then wins over `Platform` |
| `Services`     | The services that use it, for the log output                       |

Without a cache here, `ClientCacheProject` decides for all images of the client.

`Image.State()` is what the last fetch read: the alias, the size, and the OCI
config (user, entrypoint, command, working directory, volumes, health check).

## The OCI Config

Hop A writes the image's OCI config into its Incus properties, and hop B copies
them along. After that nobody has to ask the registry again.

`USER` can be a name, but `oci.uid` only takes a number, and just the image's
own `/etc/passwd` knows it. The name is stored as it is in
`user.incus-compose.oci.user` and resolved per project.

### ResolveUser

`ResolveUser` turns `user[:group]`, from the compose file or the image, into
numbers.

| Value                  | Result                                     |
| ---------------------- | ------------------------------------------ |
| `1000:1000`            | Taken as it is, the image is not read      |
| `1000`                 | GID 0                                      |
| `postgres`             | UID and GID from the image's `/etc/passwd` |
| A name the image lacks | `ErrNoSuchUser`                            |

### Reading The Image

An image has no file API. `Image.SFTP` creates a stopped instance from it and
reads that one over SFTP. It is made on first use, shared by all callers, and
removed by `Client.Done`. It is named `ic-seed-*` and has
`user.incus-compose.temp=true`, so one that a killed run left behind can be
found.

`ResolveUser` uses it, and the [prefetch](storage_volume.md#prefetch) of
volumes.

## Locking

Hop A, the import of a build and a delete from the cache hold a lock on
`image/<alias>`:

```go
func (r *Image) lockStore(ctx context.Context) (func(), error) {
    if r.cache == nil {
        return func() {}, nil
    }

    return r.client.Global().Lock(ctx, "image/"+r.cacheAlias(), imageLockStale)
}
```

So two runs do not pull the same image twice: the second one waits, and then
finds it in the store. Hop B needs no lock, each project copies into its own
store. Without a cache there is nothing shared and nothing to lock.

See [Locking](locking.md).

## Delete

`Delete` removes the project's copy. `OptionCache()` removes the cached one too:

```go
err := client.RunAction(ctx, img, client.ActionDelete)
err = client.RunAction(ctx, img, client.ActionDelete, client.OptionCache())
```

The cache is shared with every project on the server, so only a refresh uses
`OptionCache()`. An image this process never ensured is left alone.

## Refresh

`up --pull always` and `pull` fetch images again when their tag moved. `Ensure`
does not do that by itself. `refreshImages` in `cmd/incus-compose/pull.go` does:

1. Ensure with `OptionResolveSource()`. It compares the stored manifest digest
   with the one in the registry and sets `ImageState.SourceChanged`. For a
   native remote it compares fingerprints.
2. Delete the changed images with `OptionCache()`. Left in the cache, the old
   image would simply be copied back.
3. The next Ensure misses the store and pulls.

A source that cannot be reached counts as unchanged. A client that cannot see
the registry its server pulls from keeps the image it has.

## See Also

- [Builds](../../builds.md) - builders, caching and `no_cache` for users
- [Air-gapped](../../air-gapped.md) - working from the cache alone
- [Instance](instance.md) - what the OCI config ends up as
