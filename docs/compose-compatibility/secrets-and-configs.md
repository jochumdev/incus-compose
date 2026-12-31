# Secrets and configs

Both put a file into the instances of a service. They differ in the defaults:

|                  | `secrets`             | `configs`                        |
| ---------------- | --------------------- | -------------------------------- |
| Content from     | `file`, `environment` | `file`, `content`, `environment` |
| Default `target` | `/run/secrets/{name}` | `/{name}`                        |
| Default `mode`   | `0400`                | `0444`, never writable           |

```yaml
services:
  app:
    image: docker.io/nginx:alpine
    secrets:
      - db_password
    configs:
      - app_config
      - source: app_config
        target: /etc/app/config.txt
        uid: "1000"
        gid: "1000"
        mode: 0o440

secrets:
  db_password:
    environment: DB_PASSWORD

configs:
  app_config:
    file: ./app_config.txt
```

The file belongs to the user the instance runs as, so a service that does not
run as root can read its secrets. Set `uid` and `gid` for another owner. If you
set only one, the other is 0.

Changing the content
[recreates the instance](../cli-reference/up-and-down.md#when-an-instance-is-recreated)
on the next `up`.

_Since v1.0.0_. `configs` since v1.1.0.

_Changed in v1.5.2_: changing the content recreates the instance.

## Overwriting Image Files

A secret or config replaces a file the image has at that path:

```yaml
services:
  web:
    image: docker.io/library/caddy:2-alpine
    configs:
      - source: caddyfile
        target: /etc/caddy/Caddyfile

configs:
  caddyfile:
    file: ./Caddyfile
```

It can also go into a volume, next to what is there. Here the volume gets the
image's `default.conf`, and your `site.conf` is written on every start:

```yaml
services:
  web:
    image: docker.io/nginx:alpine
    volumes:
      - conf:/etc/nginx/conf.d
    configs:
      - source: site
        target: /etc/nginx/conf.d/site.conf
```

A target in a `tmpfs` or in a directly mounted bind mount is skipped, with a
warning.

_Changed in v1.3.0_: targets in a volume are written to the volume.

_Changed in v1.2.0_: files of the image are replaced. Before, they were left as
they were.
