# iclient

`iclient` talks to the Incus API. It is a fork of
`github.com/lxc/incus/v7/client` (Apache-2.0), and everything in this repository
reaches Incus through it.

_Since v1.3.0_

## Why A Fork

incus-compose works on many resources in parallel, and the upstream client
cannot be shared between goroutines:

- All event listeners of a connection share one socket, and the filter of the
  first one applies to all. A listener for lifecycle events hides the operation
  events from everybody else, and waiting for an operation then never ends.
- Whether events are skipped is a field that is written and read without a lock.

An `iclient.Connection` holds nothing that changes, and every event listener has
a socket of its own. One connection serves everything.

## Connecting

```go
config, err := iclient.ReadConfig("")        // the Incus CLI configuration
info, err := config.RemoteInfos("my-remote") // what is needed to reach it
conn, err := iclient.NewConnection(info)
```

An empty remote is the default one. Only `ReadConfig` reads files. The config
does not change afterwards, so it can be shared.

There is no `Close`. An abandoned connection drops its idle sockets after 90
seconds. `WithMaxIdleConns(n, perHost)` returns a copy with a pool of its own.

The transport differs from Go's defaults and from upstream:

| Setting                      | Why                                                           |
| ---------------------------- | ------------------------------------------------------------- |
| No `http.Client.Timeout`     | It would cut off event streams and transfers. Use the context |
| Keep-alive, 32 idle per host | Upstream makes a new TLS connection for every request         |
| No `MaxConnsPerHost`         | Event listeners keep connections, others would wait for them  |
| No HTTP/2                    | Events, exec and console need an HTTP/1.1 upgrade             |
| One hour for the headers     | Waiting for an operation sends none until it is done          |

## The Project Is A Parameter

A connection is to a server, not to a project. Calls name the project after
`ctx`:

```go
web, etag, err := conn.GetInstance(ctx, "blog", "web-1", nil)
err = conn.DeleteNetwork(ctx, "blog", "blog-frontend")
```

An empty project is `default`. The `project:` of a remote is not used.

## Operations Are Channels

A call that starts an operation returns a channel. It delivers every update and
closes when the operation is over:

```go
updates, err := conn.UpdateInstanceState(ctx, "blog", "web-1", put, "")
if err != nil {
    return err
}

op, err := iclient.WaitOperation(ctx, updates)
```

The event listener opens before the request goes out, so an operation that ends
at once is not missed. Read the updates yourself to show progress, see
[Progress](progress.md).

> **Never wait for a token.** `CreateCertificateToken` returns an operation that
> runs until the token is used. Read the first value, which has the token, and
> cancel the context.

## Arguments Are Structs

Upstream has a method for every variant, up to
`GetInstancesFullAllProjectsWithFilter`. Here the variants are fields, and `nil`
is fine:

```go
all, err := conn.GetInstances(ctx, "blog", &iclient.GetInstancesArgs{Full: true})
```

All projects at once is a method of its own, because Incus treats it as another
request: `GetInstancesAllProjects`, `ListenEventsAllProjects`. They return what
the certificate may see.

## Errors

| Sentinel                     | Meaning                                             |
| ---------------------------- | --------------------------------------------------- |
| `ErrConfigRemoteNotFound`    | The configuration has no such remote                |
| `ErrConnectionNoAddress`     | The remote has no address                           |
| `ErrConnectionUnsupported`   | This remote cannot do that                          |
| `ErrInstanceBusy`            | Another operation has the instance                  |
| `ErrVolumeInUse`             | Something still uses the volume                     |
| `ErrRegistryProtocol`        | `NewRepository` got a remote that is not a registry |
| `ErrRegistryAddrCredentials` | The address of a registry has a login in it         |
| `ErrCredHelper`              | The credentials helper of a remote failed           |

Everything else is an `api.StatusError`, so `api.StatusErrorCheck(err, 404)`
works.

### The instance lock

Incus allows one operation per instance at a time. It accepts the second request
and lets its operation fail, so `ErrInstanceBusy` usually comes from
`WaitOperation`. A retry has to include the wait. Changing the config is the
exception and fails right away.

`WaitInstanceBusy(ctx, project, name)` waits until no operation holds the
instance. It cannot see everything, such as an autostart, so callers add a short
delay.

## Images

The server pulls images. You tell it from where:

```go
updates, err := conn.CreateImage(ctx, "blog", api.ImagesPost{
    Aliases: []api.ImageAlias{{Name: alias}},
    Source: &api.ImagesPostSource{
        ImageSource: api.ImageSource{Server: "https://docker.io", Protocol: "oci"},
        Type:        "image",
        Mode:        "pull",
        Fingerprint: "library/alpine:latest",
    },
}, nil)
```

With `ImageCreateArgs` it uploads tarballs instead, which is how a built image
gets to the server. `CopyImage` copies between two connections.

### Reading A Registry

Incus does not keep the whole OCI config of an image: entrypoint and command
become one, and the volumes are lost. So the client reads it from the registry:

```go
info, err := config.RemoteInfos("docker.io")
repo, err := iclient.NewRepository(info, "library/redis:alpine")

desc, body, err := repo.FetchReference(ctx, repo.Reference.Reference)
```

This is a `Repository` of [oras-go](https://oras.land). It uses the address,
login, pinned certificate and user agent of the remote, and the proxy variables
of the environment. Layers are never fetched.

### Registry Logins

The login comes from the `credentials_helper` of the remote, or from its
address. The helper follows the
[docker protocol](https://github.com/docker/docker-credential-helpers), as in
the Incus CLI, and is asked once per remote and run.

A login in an address is moved to `Username` and `Password`, since addresses end
up in logs. It becomes part of a URL again only for the pull, because the Incus
API has no other field for it. Incus writes that URL to its own log.

## Streams

| Call                           | What you get                                                   |
| ------------------------------ | -------------------------------------------------------------- |
| `ListenEvents`                 | A channel of events of one project                             |
| `ListenEventsAllProjects`      | The same for every project the certificate may see             |
| `ExecInstance`                 | Output in your writers. The channel closes after the last byte |
| `ConsoleInstance`              | The console in your writer, until the context ends             |
| `GetInstanceFileSFTP`          | An SFTP client. Close it yourself                              |
| `GetStoragePoolVolumeFileSFTP` | The same for a volume                                          |

Incus pings every 10 seconds. A socket silent for 30 seconds is considered dead,
and its channel closes.

## Not Implemented

- Simplestreams servers as a connection. Incus can still pull from one.
- Exec with a terminal or with input, and input for the console
- Copying images by push or relay
- A cluster target for config changes, since the config is the same on every
  member

## Testing

Unit tests run against an `httptest` server and check what is sent: path, query
and headers. A real Incus also answers when the project is missing in a request,
so it would not notice. Everything else is tested against a real one, see
[Testing](testing.md).

## See Also

- [Client](client/index.md) - the resources built on it
- [ievent](ievent/index.md) - the event chain built on `ListenEventsAllProjects`
