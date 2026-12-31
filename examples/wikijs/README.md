# WikiJS

[Wiki.js](https://js.wiki/), a modern wiki app, backed by Postgres.

## The example

Two services: `database` (Postgres) and `wiki`, wired together with
`depends_on: condition: service_healthy`. Versions and credentials come from
`.env`.

## Usage

```bash
incus-compose up
```

Open http://10.133.32.17:3000/

## Notes

- `init: true` on `wiki` isn't implemented by incus-compose yet; left in
  `compose.yaml` as documentation of intent.
