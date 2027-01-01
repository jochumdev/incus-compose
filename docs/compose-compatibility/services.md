# Services

Supported keys, with a link where there is more to say:

| Topic       | Keys                                                                                                                                                  |
| ----------- | ----------------------------------------------------------------------------------------------------------------------------------------------------- |
| Image       | `image`, `platform`, [`build`](../builds.md)                                                                                                          |
| Process     | [`command`, `entrypoint`](#entrypoint-and-command), [`user`](#user), `group_add`, `working_dir`, `privileged`, [`sysctls`](#sysctls)                  |
| Environment | [`environment`, `env_file`](#environment), `secrets`, `configs`                                                                                       |
| Metadata    | [`labels`](#labels), `label_file`, `container_name`, `profiles`                                                                                       |
| Network     | `ports`, `networks`, `mac_address`, [`dns`, `dns_search`, `domainname`](#dns)                                                                         |
| Storage     | `volumes`, `tmpfs`, `shm_size`                                                                                                                        |
| Lifecycle   | `depends_on`, [`restart`](#restart-policies), [`healthcheck`](#health-checks), [`pre_start`, `post_start`](#lifecycle-hooks-pre_start-and-post_start) |
| Resources   | [`deploy`](#deploy-and-resource-limits), `cpus`, `mem_limit`                                                                                          |

See [Networks](networks.md), [Volumes](volumes.md) and
[Secrets and configs](secrets-and-configs.md) for those, and
[Extras](../extras.md) for the options of Incus.

_Since v1.0.0_, except:

- v1.1.0: `configs`, `dns`, `dns_search`, `domainname`
- v1.2.0: `entrypoint`, `sysctls`, `cpus`, `mem_limit`
- v1.3.4: `working_dir`
- v1.4.0: `pre_start`, `post_start`
- v1.4.2: `mac_address`
- v1.5.0: `group_add`

## Labels

Labels are stored on the instance, with `user.label.` in front:

```yaml
services:
  app:
    image: docker.io/nginx:alpine
    labels:
      caddy: whoami.example.com
```

```bash
incus-compose incus config get app-1 user.label.caddy
```

`incus-compose.project` and `incus-compose.service` are always added.

> Tools that read labels from the Docker socket, such as Traefik or
> caddy-docker-proxy, do not see them. A tool has to ask the Incus API, as
> dnsweaver and [incus-templated](https://incus-compose.org/templated/) do. The
> latter writes a Caddyfile or any other config file from labels.

_Changed in v1.0.0-rc.2_: labels moved from `user.<key>` to `user.label.<key>`.

## User

`user` takes numbers and names, `user` or `user:group`:

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    user: "1000:1001"
  netbox:
    image: docker.io/netboxcommunity/netbox:v4.6-5.0.2
    user: "netbox:root"
```

Names are looked up in the image, and one it does not have is an error. Without
a group, a name gets its own group, and a number gets group 0.

For the lookup an instance is created from the image for a moment. With numbers
this is not needed.

_Since v1.0.0_

_Changed in v1.3.0_: names work too.

## Entrypoint and Command

As with docker, `command` replaces the image's command and keeps its entrypoint.
`entrypoint` replaces both:

| `entrypoint` | `command`        | What runs                          |
| ------------ | ---------------- | ---------------------------------- |
| not set      | not set          | the image's entrypoint and command |
| not set      | set              | the image's entrypoint + `command` |
| set          | not set, or `[]` | `entrypoint`                       |
| set          | set              | `entrypoint` + `command`           |
| `[]`         | set              | `command`                          |
| `[]`         | not set          | an error, there is nothing to run  |

For the second row incus-compose has to know the image's entrypoint. Incus does
not tell, so it asks the registry when the image is pulled. If your machine
cannot reach the registry, you get a warning, and `command` runs without the
entrypoint. Set `entrypoint` as well to be independent of that.

_Since v1.0.0_. `entrypoint` since v1.2.0.

_Changed in v1.3.0_: `command` replaces the image's command. Before, it was
appended.

## DNS

`dns`, `dns_search` and `domainname` go into the `/etc/resolv.conf` of the
instance:

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    dns:
      - 8.8.8.8
    dns_search:
      - example.com
    domainname: example.com
```

`dns_opt` is not supported.

> A service with its own `dns` servers does not ask [ic-dns](../dns.md), so the
> names of other services resolve only if those servers know them.

_Since v1.1.0_

## Sysctls

```yaml
services:
  vpn:
    image: docker.io/nginx:alpine
    sysctls:
      net.ipv4.conf.all.src_valid_mark: 1
```

They are set as `linux.sysctl.*` on the instance and apply on every start. The
instance does not start if the kernel refuses one in a container.

_Since v1.2.0_

## Environment

`environment` and `env_file` work as usual, and so does interpolation:

| In the compose file | When `VAR` is not set      |
| ------------------- | -------------------------- |
| `${VAR}`            | empty                      |
| `${VAR:-default}`   | `default`                  |
| `${VAR?message}`    | an error with your message |

Where the values come from is in
[Environment Variables](../environment-variables.md#variables-in-your-compose-file).

## Health Checks

`healthcheck` is run by the sidecar [ic-healthd](../healthd.md). Without one,
the `HEALTHCHECK` of the image is used, and `disable: true` turns both off.
`incus-compose list` shows the result.

_Since v1.0.0_. The `HEALTHCHECK` of the image and `disable: true` since v1.3.2.

## Deploy and Resource Limits

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    deploy:
      mode: replicated
      replicas: 3
      placement:
        constraints:
          - node.role == database
          - node.labels.env == prod
        preferences:
          - spread: node.failure_domain
        max_replicas_per_node: 1
      resources:
        limits:
          cpus: "2"
          memory: 512M
      restart_policy:
        condition: on-failure
      update_config:
        parallelism: 1
        delay: 5s
        failure_action: pause
```

### Mode and Replicas (`deploy.mode`, `deploy.replicas`)

- `replicated` (default) creates `replicas` instances, or as many as `--scale`
  says.
- `global` creates one on every cluster member that is online and allowed by the
  constraints and the [affinity rules](../extras.md#affinity-and-anti-affinity).
  On a single server that is one.

_Since v1.4.0_. `replicas` since v1.0.0.

### Cluster Placement (`deploy.placement`)

`constraints` choose the cluster members, with `==` and `!=`:

| Constraint                 | Compares                                                                |
| -------------------------- | ----------------------------------------------------------------------- |
| `node.hostname`, `node.id` | the name of the member                                                  |
| `node.role`                | its roles                                                               |
| `node.group`               | its cluster groups                                                      |
| `node.failure_domain`      | its failure domain                                                      |
| `node.architecture`        | its architecture as Incus names it, `x86_64` or `aarch64`               |
| `node.description`         | its description                                                         |
| `node.labels.<key>`        | a label, set with `incus cluster set <member> user.label.<key>=<value>` |

`preferences` spread the replicas, first over the first one listed:
`node.failure_domain`, `node.group`, `node.hostname` or `node.labels.<key>`.
`max_replicas_per_node` limits how many run on one member.

To place a service near to or away from another one, use
[affinity](../extras.md#affinity-and-anti-affinity).

> **Storage.** With a pool that exists on each member separately (`zfs`,
> `btrfs`, `dir`, `lvm`), a service with one replica runs on the member you are
> connected to, and more replicas are rejected.
> [`--allow-local-storage`](../extras.md#cluster-local-storage-override) allows
> them, each with a volume of its own.

_Since v1.4.0_. `node.architecture` and `node.description` since v1.5.0.

_Changed in v1.5.0_: `node.labels.<key>` reads `user.label.<key>` of the member.
Before, it was `user.<key>`.

### Resource Limits (`deploy.resources.limits`)

| Compose        | Incus                                                     |
| -------------- | --------------------------------------------------------- |
| `cpus: "2"`    | `limits.cpu.allowance: 200ms/100ms`, the time of two CPUs |
| `memory: 512M` | `limits.memory`                                           |

`cpus` and `mem_limit` on the service do the same. For every other limit, or to
pin CPUs with `limits.cpu`, use [`x-incus`](../extras.md#instances). It wins
over both.

_Since v1.0.0_. `cpus` and `mem_limit` since v1.2.0.

### Rolling Updates (`deploy.update_config`)

When `up` has to
[recreate](../cli-reference/up-and-down.md#when-an-instance-is-recreated)
several instances of a service, `update_config` does it in batches:

| Key              | Default | Description                                                 |
| ---------------- | ------- | ----------------------------------------------------------- |
| `parallelism`    | `1`     | Instances per batch, `0` for all at once                    |
| `delay`          | none    | Pause after a batch has started                             |
| `failure_action` | `pause` | `pause` stops the update, `continue` goes on with a warning |

`order` is always `stop-first`.

_Since v1.4.0_

## Restart Policies

`restart` wins over `deploy.restart_policy.condition`.

| `restart`        | `condition`  | After a failure | After a reboot of the server |
| ---------------- | ------------ | --------------- | ---------------------------- |
| `no` (default)   | `none`       | stays stopped   | stays stopped                |
| `on-failure`     | `on-failure` | restarted       | started                      |
| `always`         | `any`        | restarted       | started                      |
| `unless-stopped` | -            | restarted       | as it was before             |

The restarts are done by [ic-healthd](../healthd.md#restart-without-a-test),
also for a service without a health check.

_Since v1.0.0_. `deploy.restart_policy` since v1.4.0.

## Lifecycle Hooks (pre_start and post_start)

|             | `pre_start`                                                | `post_start`                                 |
| ----------- | ---------------------------------------------------------- | -------------------------------------------- |
| Runs        | before the service starts                                  | right after it started, before health checks |
| Where       | in an instance of its own, with the volumes of the service | in the instance of the service               |
| Good for    | migrations, permissions                                    | commands that need the running service       |
| If it fails | the service does not start                                 | `up` fails                                   |

### pre_start

```yaml
services:
  app:
    image: docker.io/node:20-alpine
    volumes:
      - app-data:/app/data
    pre_start:
      - command: ["npm", "run", "migrate"]
      - image: docker.io/alpine:edge
        command: ["sh", "-c", "chown -R 1000:1000 /app/data"]
        privileged: true

volumes:
  app-data:
```

The hooks run one after the other.

| Field                   | Description                                                                |
| ----------------------- | -------------------------------------------------------------------------- |
| `command`, `entrypoint` | What to run                                                                |
| `image`                 | Another image than the service's. `pull` fetches it too                    |
| `user`                  | User to run as                                                             |
| `privileged`            | Run as root in a privileged container                                      |
| `working_dir`           | Working directory                                                          |
| `environment`           | Variables, added to those of the service                                   |
| `per_replica`           | `true` runs it for every replica, `false` (default) once, before the first |

- The instance is named `{service}-pre-start-{index}`, or
  `{service}-{replica}-pre-start-{index}` with `per_replica`. It publishes no
  ports.
- It is removed when the hook succeeds. When it fails, it stays, stopped, so you
  can look at it: `incus-compose incus console --show-log app-pre-start-0`.
- [Seeded](../extras.md#volume-seeding) files are copied before the hooks run,
  so a hook can use or move them.

_Since v1.4.0_

### post_start

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    user: "1000"
    post_start:
      - command: ["nginx", "-t"]
      - command: ["touch", "/var/run/web.ready"]
        privileged: true
```

| Field         | Description                                                                                 |
| ------------- | ------------------------------------------------------------------------------------------- |
| `command`     | What to run                                                                                 |
| `user`        | User to run as, a number or a name as for [`user`](#user) (default: the one of the service) |
| `privileged`  | Run as root                                                                                 |
| `working_dir` | Working directory                                                                           |
| `environment` | Variables                                                                                   |

_Since v1.4.0_
