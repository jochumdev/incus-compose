# Progress

How `up`, `down` and `pull` show what is going on. The client reports, and a
renderer turns that into lines.

_Since v1.5.0_

```mermaid
flowchart LR
    subgraph cl["client"]
        OP["Incus operation"] -->|updates| PG["Progress"]
        WAIT["waiting for<br/>a dependency"] --> PG
        ACT["action"] --> HK["before and<br/>after hooks"]
    end

    subgraph cm["cmd/incus-compose"]
        REN["renderer"]
    end

    PG -->|progress handler| REN
    HK -->|working, done, failed| REN
```

A line gets its state from two places. The [hooks](client/hooks.md) say that an
action started and how it ended. The progress handler says what happens in
between. Most actions are too short for that, so it may never be called.

## Client

```go
gc.SetProgressHandler(func(action client.Action, r client.Resource, _ client.Options, p client.Progress) {
    // show it
})
```

```go
type Progress struct {
    Percent int    // 0 to 100, or -1 when nobody knows
    Text    string // what Incus says, may be empty
}
```

The handler is called from several workers at once.

| Source                   | `Percent` | `Text`                               |
| ------------------------ | --------- | ------------------------------------ |
| Native image             | Known     | The speed                            |
| OCI image                | -1        | `Retrieving OCI image from registry` |
| Upload of a built image  | Known     | Bytes sent                           |
| Waiting for a dependency | -1        | `Waiting for dependency db`          |

For OCI images Incus runs skopeo, which reports nothing. Show a spinner for -1.

Code that waits for something other than an Incus operation calls
`emitProgress`, so the line does not look stuck.

## Renderer

`internal/progress` draws, and `cmd/incus-compose/progress.go` connects it to
the client:

```go
progress := newProgressRenderer(args.Writer, progressMode(ctx), noColor, "up")
progress.Start(ctx, c)
defer progress.Stop(c)
```

`--progress` selects the output:

| Mode    | Output                                                                               |
| ------- | ------------------------------------------------------------------------------------ |
| `auto`  | `tty` in a terminal, `plain` in a pipe, with `CI` set or with `TERM=dumb`            |
| `tty`   | A block of lines that is redrawn ten times a second, cut to the size of the terminal |
| `plain` | One line per change                                                                  |
| `json`  | One JSON object per change, with the fields `docker compose` uses                    |
| `quiet` | Nothing                                                                              |

Each resource has one line for the whole command, so `up` turns the same line
from `Ensuring` to `Started`. A warning, see
[Errors](client/errors.md#sentinels), marks the line but not the command as
failed.

In `tty` and `json` mode, log messages go through the renderer too. In a
terminal they are printed above the block, in JSON they become objects of their
own.

## See Also

- [Hooks](client/hooks.md) - how the renderer learns that something is done
- [Image](client/image.md) - where the pull and upload progress comes from
