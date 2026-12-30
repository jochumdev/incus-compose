# LeafWiki

[LeafWiki](https://leafwiki.com/) - a self-hosted wiki as a single Go binary,
Markdown + SQLite on disk, no external database.

The page you see is a LeafWiki with a Git backup to
[jochumdev/incus-compose-docs](https://github.com/jochumdev/incus-compose-docs).

## The example

A single `wiki` service. Demonstrates:

- a bind-mounted SSH deploy key (`ssh.key`, a placeholder here) for LeafWiki's
  optional Git backup (`LEAFWIKI_GIT_BACKUP*` env vars)

All config comes from `.env`.

## Usage

```bash
incus-compose up
```

Open http://10.135.32.17:8080/
