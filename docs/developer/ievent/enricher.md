# enricher

An Incus event says that something happened to `web-1`, and little more. The
enricher reads the rest from Incus: the instance, its addresses, its networks
and the config of its project. It also keeps all of that, so it can tell what
changed.

What it reads is what the other plugins [want](index.md#wants).

```mermaid
flowchart TD
    IN(["event"]) --> KIND{"needs a read?"}
    KIND -->|"no, a delete"| PATCH
    KIND -->|yes| Q["take a place in the queue"]
    Q --> FL{"a read for this<br/>key running?"}
    FL -->|yes| JOIN["wait for that one"]
    FL -->|no| POOL["read on a pool worker"]
    JOIN --> PATCH
    POOL --> PATCH["update the state"]
    PATCH --> SAME{"different from what<br/>was said last?"}
    SAME -->|no| TRASH["skip it"]
    SAME -->|yes| REL["pass it on when all<br/>before it are done"]
    REL --> NEXT(["next plugin"])
```

`Run` owns the state and the queue. Pool workers only read from Incus and hand
back the answer, so nothing is locked.

## What An Event Causes

| Event about | What is read                                                         |
| ----------- | -------------------------------------------------------------------- |
| An instance | This instance                                                        |
| A network   | Nothing but the network, then every instance on it                   |
| A profile   | Every instance in the project, as the event does not say who uses it |
| A project   | The project, then every instance in it                               |
| A delete    | Nothing. It is removed from the state                                |

The instances in the lower rows are known from the state. Their events go
straight to the next plugin and not to the start of the chain, where
[debounce](debounce.md) would reduce them to one.

Two events for the same instance share a read. An `instance-started` replaces a
read that runs already, because it has to wait until the instance runs and has
an address.

## Rules

**Half an answer is no answer.** When an instance sits on a network that is not
known yet, nothing is stored and the read is repeated. Stored without that
network, the instance would stay incomplete: an event about the network only
reaches instances known to be on it.

**What did not change is not passed on.** The last event about each thing is
kept and compared, without `volatile.*` and the time. So the renewal of a DHCP
lease ends here, and a changed network causes one event for each instance that
really moved. The action is compared too, so a stop is never taken for the
update before it.

**The order stays.** An event leaves when its read is done and all events before
it have left. The queue has no limit, but the oldest read ends within
`ReadTimeout`.

**An event with missing information says so.** A project that was not read yet
leaves `EnrichedProject` unset, so nobody takes "not known" for "no labels".

## When A Read Fails

The event is passed on as failed at once, so nothing waits behind it. The key is
read again after 1 second, three times, and then every 5 seconds until it works.

A running instance without an address counts as failed too. Its lease usually
comes a moment later, and Incus sends no event for that.

## The Round

Events can get lost, and Incus does not report everything. So a goroutine reads
the whole fleet again and again:

```
projects    list the names, read each, forget those that are gone
networks    the same per project
              -> instances may be read from here on
instances   the same per project
end         raise enricher/sweep-end, which turns the chain warm
```

Each name goes the same way as an event. An instance that did not change costs a
read and no event.

**The first round has no pauses,** because nothing is answered before it is
done. Neither has the one after a reconnect. All others wait `ReadDelay` between
two reads, and `SweepInterval` between two rounds. So a change that nobody
announced is found after about `ReadDelay` times the number of instances.

**What is gone gets an event.** For an instance that Incus no longer lists, the
enricher sends an `instance-deleted` like the one that was missed. `dns` and
`checker` need no code for it.

**It only forgets what it asked about.** The names are noted before the list is
requested. An instance created in the meantime is not in the notes, so it stays.
A list that failed makes it forget nothing.

**Instances wait for the networks** in the first round. Without them, their
addresses could not be placed.

## Details Of Incus

- The kind is part of the action: `instance-updated`, `network-updated`. Always
  look at it, since a network can have the same name as an instance.
- Networks belong to `default`, unless a project has `features.networks`. Incus
  accepts `true`, `1` and `yes` there.
- A profile can only be deleted when nothing uses it. So this event causes no
  reads.

## Options

| Option          | Default | What it is                                                               |
| --------------- | ------- | ------------------------------------------------------------------------ |
| `Project`       |         | Function that says whether a project is served. Default is all           |
| `Instance`      |         | The same for an instance                                                 |
| `Workers`       | 16      | Reads at once, over all projects                                         |
| `ReadTimeout`   | 10 s    | Time for one read                                                        |
| `IPTimeout`     | 10 s    | How long to wait for an address after a start                            |
| `ReadDelay`     | 5 s     | Pause between two reads of a round                                       |
| `SweepInterval` | 6 h     | Pause between two rounds                                                 |
| `TTL`           | 0       | Read a thing again when its last read is older than this. 0 turns it off |
| `StoreFile`     |         | File to keep the state in, for a faster start. Empty keeps none          |
| `StoreInterval` | 5 s     | How often the file is written, if anything changed                       |
| `InboxSize`     | 1024    | Events waiting. When it is full, new ones are dropped                    |
| `Metrics`       | `false` | Prometheus metrics about the fleet and the rounds                        |

A project or an instance that is no longer served is treated as deleted.

## See Also

- [ievent](index.md) - wants, order and the state of the chain
- [ic-dns](../dns.md) - serves names from what this plugin says
- [ic-healthd](../healthd.md) - checks what this plugin says
