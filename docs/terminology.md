# Terminology

You write Compose, Incus runs it, and `incus-compose` adds a few words of its
own in between. This page says what is what.

## From Compose to Incus

| In your compose file       | On the Incus server                    | Good to know                                                                                                         |
| -------------------------- | -------------------------------------- | -------------------------------------------------------------------------------------------------------------------- |
| service                    | one instance per replica               | Named `web-1`, `web-2`, or after `container_name`                                                                    |
| project                    | project                                | Named after the directory, `name:` or `-p`, [sanitized](developer/index.md#name-sanitization) for Incus              |
| network                    | OVN network or managed bridge          | Named `{project}-{network}`, or [a hash](compose-compatibility/differences.md#network-naming) if that is too long    |
| named volume               | custom storage volume                  | Named `vol-{volume}`, with file ownership [shifted](compose-compatibility/differences.md#volume-permissions) for you |
| bind mount                 | disk device                            | A path on the server; [`seed`](extras.md#volume-seeding) copies your files there                                     |
| `image:`                   | image                                  | Pulled once into the [cache](getting-started/index.md#image-caching), then copied into the project                   |
| `ports:`                   | proxy device                           | Or [kernel NAT](compose-compatibility/differences.md#port-publishing), per port                                      |
| `secrets:` and `configs:`  | files inside the instance              | See [Secrets and configs](compose-compatibility/secrets-and-configs.md)                                              |
| `healthcheck:`, `restart:` | the [`ic-healthd`](healthd.md) sidecar | Checks and restarts your instances                                                                                   |
| service names              | the [`ic-dns`](dns.md) sidecar         | `db` answers with the addresses of all its replicas                                                                  |

## Same word, two meanings

- **Container:** Incus calls everything it runs an _instance_, which is either a
  container or a virtual machine. Where `docker compose` says container, these
  docs mostly say instance.
- **Project:** the Compose project is your compose file and its directory. The
  Incus project is the space on the server that holds the instances, volumes and
  images made from it. `incus-compose` creates one for each Compose project.
- **Profile:** a Compose profile is a group of services you switch on with
  `--profile`. An Incus profile is a reusable set of instance options and
  devices. They have nothing to do with each other.
- **Image:** an OCI image, such as `docker.io/nginx:alpine`, holds an
  application. A native Incus image, such as `images:debian/trixie`, holds a
  whole Linux system with its own init. `image:` takes both.
- **Remote:** an Incus server you talk to, or a place images come from. The
  common registries are [built in](compose-compatibility/differences.md#images).

## Incus words

- **System container:** a container that boots a Linux system and is maintained
  like a machine.
- **Storage pool:** where volumes live, for example on ZFS or Btrfs. Pick one
  per volume with [`x-incus-compose.pool`](extras.md#volume-pool).
- **Proxy device:** forwards a port on the host into an instance.
- **OVN:** virtual networks that can span the members of a cluster. Used
  [when the server has it](compose-compatibility/networks.md#network-drivers-ovn-and-bridge),
  bridges otherwise.

## incus-compose words

- **Stack:** everything in one compose file.
- **Sidecar:** `ic-healthd` or `ic-dns`. One of each serves all projects, unless
  a project asks for its own with `scope: project`.
- **Global project:** the Incus project `incus-compose`, home of the shared
  sidecars.
- **Image cache:** the Incus project `incus-compose-cache`. It keeps pulled
  images for all projects and survives `down --project`.
- **Backup project:** the Incus project `{project}-backup`, where
  [`backup`](cli-reference/extensions/backup.md) keeps its copies.
- **One-off:** the instance [`run`](cli-reference/exec-run-and-cp.md) starts for
  a single command.
- **Init container:** an instance that runs a
  [`pre_start`](compose-compatibility/services.md#pre_start) command before the
  service starts.
- **[`x-incus`](extras.md#x-incus):** hands options to Incus as they are.
- **[`x-incus-compose`](extras.md#x-incus-compose):** switches on features of
  `incus-compose` itself.
- **[`compose.incus.yaml`](extras.md#the-incus-override-file):** the companion
  to `compose.yaml` for Incus settings, loaded automatically.

## Contributor words

You meet these in the code and the [developer docs](developer/index.md).

- **Resource:** the common interface of images, instances, networks, profiles
  and volumes.
- **Ensure:** looks a resource up on the server, and creates it when asked to.
  It runs before start, stop and delete. See the
  [Two-Phase Resource Pattern](developer/index.md#two-phase-resource-pattern).
- **Priority:** orders the kinds of resources: images, then networks, volumes
  and instances. The order between services comes from the `depends_on` graph.
- **Stack:** in the code, the resources one action works on, in order. Not the
  stack from above.
- **WorkerPool:** runs resources of the same priority in parallel, as many as
  `--workers` allows.
- **Hook:** code that runs before or after an action on a resource. See
  [Hooks](developer/client/hooks.md).
- **Operation:** a task Incus runs in the background, such as a start or a copy.
  The client waits for it to finish.
- **ETag:** a version token Incus returns with a resource. Sending it back with
  an update prevents overwriting someone else's change.

## See Also

- [Getting Started](getting-started/index.md) - install and run your first
  project
- [Behavioral Differences](compose-compatibility/differences.md) - what works
  differently from `docker compose`
- [Why Incus?](why-incus.md) - what Incus brings and which tasks `incus-compose`
  fits
