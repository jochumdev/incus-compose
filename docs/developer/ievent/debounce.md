# debounce

Reduces a burst of events about one instance to two: the first and the last.

It comes before the [enricher](enricher.md), because the enricher reads from
Incus for every event it gets. A script that edits ten devices causes ten
`instance-updated`, and two reads instead of ten.

```
events in    1  2  3  4  5  .  .  .  .
                              \_ window, 250 ms of silence
events out   1                   5
```

The first event passes at once, so a single change is never late. The last one
passes when the key was quiet for the window. Those in between are marked as
dropped and passed on, so [log](log.md) still shows them.

A burst that never stops has at least reported its first event. The enricher's
[round](enricher.md#the-round) covers the rest.

## What Is Debounced

The key is project and name. An event is held only when all of this is true:

- Nothing dropped it or failed on it before.
- The chain is warm. Before that, every event counts.
- Every plugin that wants the action set `Debounce`, see
  [Wants](index.md#wants).

Any other event for the same key closes the window first. What was held goes out
before it, so the order stays.

## Limits

| Option      | Default | What it is                                            |
| ----------- | ------- | ----------------------------------------------------- |
| `Window`    | 250 ms  | How long a key has to be quiet                        |
| `InboxSize` | 1024    | Events waiting. When it is full, new ones are dropped |

On a drain it closes all windows and hands on what they held. A cancelled
context drops it.
