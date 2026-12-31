# Gitea

[Gitea](https://about.gitea.com/), a lightweight self-hosted Git service, backed
by Postgres.

## The example

Two services: `database` (Postgres) and `gitea`, wired together with
`depends_on: condition: service_healthy`. Versions, credentials, and network
settings all come from `.env`.

## Usage

```bash
incus-compose up
```

Open http://10.136.32.17:3000/
