# log

Prints a line for every event that passes, also for dropped and failed ones.

Put it at several positions to follow an event through the chain:

```go
log.New(logger, log.At("arrival"), log.Level("DEBUG"))  // what Incus sent
log.New(logger, log.At("enriched"), log.Level("DEBUG")) // after the enricher
```

The line has the position in its name, `log/arrival`, and the `age` of the event
since it was read. The difference between two positions is the time in between.

- **It never prints what a read found,** only that there was one. The plugin
  that asked for it can log that.
- **It asks for nothing.** Actions that no other plugin wants do not reach it.
- **It has no inbox.** With one, its lines would be in another order than the
  events.
- **A failed event is at least a warning,** whatever `Level` says. The default
  is `DEBUG`.

## CoreDNS

`log.Hook` sends the log of CoreDNS to slog. CoreDNS writes everything to the
standard logger with a prefix such as `[ERROR] plugin/forward: `. The hook turns
the first part into a level and the second into the field `plugin`.

Call it once, before anything logs. With `slog.LevelDebug` it also turns on
CoreDNS's debug output, which is off otherwise.
