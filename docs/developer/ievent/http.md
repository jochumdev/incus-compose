# http

Serves `/metrics`, `/health` and `/ready`.

| Path           | Fails when                                                           |
| -------------- | -------------------------------------------------------------------- |
| `/health`      | No event passed for the time in `Silence`. By default it never fails |
| `/ready`       | The event stream is closed, or the fleet was not read once           |
| `/metrics`     |                                                                      |
| `/debug/pprof` |                                                                      |

**A lost Incus is not ready, but still healthy.** What restarts a daemon looks
at `/health`, and a restart would not bring Incus back. It would throw away
everything the daemon knows.

**A quiet fleet is normal,** so set `Silence` only where something always
happens.

## How It Knows

It is part of the chain and reads the events that pass, with no reference to any
other plugin. `source/connected` and `source/disconnected` tell it about the
stream, and the state of the chain whether the fleet was read. See
[Commands](index.md#commands).

Metrics need nothing at all. Every plugin registers them with the default
registry of Prometheus.

`Handle` stores three atomic values and passes the event on, so it needs no
inbox.

## Options

| Option    | Default | What it does                                                             |
| --------- | ------- | ------------------------------------------------------------------------ |
| `Listen`  |         | The address. Empty serves nothing                                        |
| `Token`   |         | Asks for `Authorization: Bearer <token>` on every path                   |
| `Metrics` | `false` | Serves `/metrics`                                                        |
| `Silence` | 0       | How long without an event is unhealthy, 0 means never                    |
| `Pprof`   | `false` | Serves `/debug/pprof`, and turns off the write timeout for long profiles |

Do not use `Pprof` in production. It shows the command line and the memory of
the process.
