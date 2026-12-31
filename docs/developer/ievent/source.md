# source

Opens the event stream of Incus and feeds it into the chain. It is not a plugin,
the daemon's `main` holds it:

```go
src, err := source.New(logger, conn, plugins)
if err != nil {
    return err
}

err = src.Run(ctx)
```

`New` wires the chain. It collects the wants of all plugins, then calls `Setup`
from the last plugin to the first. It opens no connection, so a chain that
cannot work fails before anything runs.

## The Stream

One listener covers every project the certificate may see. Which of them are
served is up to the [enricher](enricher.md).

`Run` opens the listener again whenever it closes, after 1 to 60 seconds. The
delay is reset once a listener really opened. Incus accepts the connection of a
certificate it does not trust, and refuses only the stream, so a successful
connection says nothing.

Each session starts with `source/connected` and ends with `source/disconnected`,
which also turns the chain cold. An Incus that is down is no error: `Run` keeps
trying.

## Events

An event is parsed and not judged. The action stays the string Incus sent. Four
details:

- The name is in different places for instances and for everything else.
  `iclient` hides that.
- The project comes from the envelope of the event, because project and profile
  events have none inside. An event without a project is ignored.
- A rename has the old name in `old_name`.
- The time is when the event was read, so the age in a log is the time spent in
  the chain.

An action that is in nobody's [wants](index.md#wants) ends here.

## Commands

Events and commands enter through the same `select`, so what a plugin raises
cannot overtake the event it was about. Commands are served between two sessions
too.

A plugin that sends a command waits until the source takes it. That is short,
since the source never does anything but pass things on.

## Shutdown

`Run` returns when its context ends. Then call `Drain`. It asks one plugin after
the other to hand on what it holds, in the order of the chain, so each still
gets what the one before it had.

Commands to a plugin have a channel of their own, because at that moment its
inbox may be full. Call `src.Finished(plugin)` when the `Run` of a plugin
returned, so `Drain` does not wait for it.

## See Also

- [ievent](index.md) - the contract between source and plugins
- [iclient](../iclient.md#streams) - the listener underneath
