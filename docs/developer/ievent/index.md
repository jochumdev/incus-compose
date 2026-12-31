# ievent

What ic-dns and ic-healthd have in common: read the event stream of Incus, add
what an event does not say, and act on it.

_Since v1.4.0_

```
ic-dns       source  ->  debounce  ->  enricher  ->  dns  ->  http
ic-healthd   source  ->  enricher  ->  checker  ->  http
```

| Part                    | What it does                                                    |
| ----------------------- | --------------------------------------------------------------- |
| [source](source.md)     | Reads the stream and feeds the chain. Not a plugin              |
| [debounce](debounce.md) | Reduces a burst of events to the first and the last             |
| [enricher](enricher.md) | Reads what the event is about, and keeps the state of the fleet |
| [http](http.md)         | `/metrics`, `/health` and `/ready`                              |
| [log](log.md)           | Prints what passes by, at as many positions as you like         |

`dns` and `checker` belong to their daemons, see [ic-dns](../dns.md) and
[ic-healthd](../healthd.md). The daemon's `chain.go` decides the order.

## A Plugin

```go
type Plugin interface {
    Name() string
    Wants() []Want
    Setup(args SetupArgs) error
    Handle(ev *Event)
}
```

A plugin with a goroutine of its own also has `Run(ctx) error`.

**`Handle` must not block.** It runs on the goroutine of the plugin before it.
Put the event into an inbox and return. `Run` does the work and calls
`args.Next` to pass the event on. A plugin that does next to nothing, such as
`log`, calls `Next` right in `Handle`.

**State belongs to `Run`.** No other goroutine touches it, so there are no
locks.

**Every event is passed on, dropped and failed ones too.** They carry an error
and the name of the plugin that set it. An acting plugin skips them:

```go
func (p *Plugin) Handle(ev *iutil.Event) {
    if ev.Err() != nil {
        p.next(ev)

        return
    }

    // put it on the inbox
}
```

**Use a plugin twice by making two of them.** The same value listed twice is an
error.

## Wants

A plugin says beforehand which actions it needs, and what the enricher should
read for them:

```go
func (p *Plugin) Wants() []iutil.Want {
    return []iutil.Want{
        {Action: "instance-started", Enrich: iutil.EnrichedInstance},
        {Action: "instance-updated", Enrich: iutil.EnrichedInstance, Debounce: true},
        {Action: "instance-deleted"},
    }
}
```

The wants of all plugins become one table before anything starts, and every
plugin gets the same one:

| Field      | When plugins disagree                                                   |
| ---------- | ----------------------------------------------------------------------- |
| `Enrich`   | Everything that anyone asked for is read                                |
| `Debounce` | One `false` is enough, so a plugin that needs every event gets them all |

An action nobody wants does not enter the chain. That is most of what Incus
sends.

## Order

Events leave the enricher in the order they arrived, although their reads run in
parallel. A slow read holds up the events behind it, but not their reads.

Every plugin after the enricher can rely on it. Otherwise a `create` could
arrive after the `delete` that came later, and nobody could repair that.

## Commands

A plugin can also talk to the source, with a `Command` on `args.CommandOut`:

- **`Action`** becomes an event that enters the chain at its beginning, so every
  plugin sees it. Its name has a slash, such as `enricher/sweep-end`. Incus
  actions never have one.
- **`ChainState`** is stamped on every event from then on.

| Action                | Raised by | Says                                   |
| --------------------- | --------- | -------------------------------------- |
| `source/connected`    | source    | The event stream is open               |
| `source/disconnected` | source    | It is closed                           |
| `enricher/sweep-end`  | enricher  | The whole fleet was read once more     |
| `dns/ready`           | dns       | The first full answer set is published |

This is how plugins learn about each other without knowing each other.

**Cold and warm.** The chain is cold until the enricher has read the fleet once,
and warm after that. Check for `ChainWarm` and never for `ChainCold`, since an
event without a state means that nothing is known yet.

## Shutdown

The source stops first, so nothing new comes in. Then it asks each plugin in the
order of the chain, with `source/drain`. A plugin passes on everything it still
holds and sends the command back. Only then is the context cancelled.

A plugin has to answer commands it does not know, too.

## See Also

- `cmd/ic-dns/chain.go` and `cmd/ic-healthd/chain.go` - the two chains
- `ievent/iutil/` - the event, and the types on this page
