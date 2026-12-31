# Hooks

Hooks are functions that run around every resource action. The progress display,
the resource name in an error and the DNS watcher are all hooks.

| Hook      | Registered with    | Runs                     | Order              |
| --------- | ------------------ | ------------------------ | ------------------ |
| Before    | `AddHookBefore`    | Before each action       | First added, first |
| After     | `AddHookAfter`     | After each action        | Last added, first  |
| Connected | `AddHookConnected` | Once, in `Client.Open()` | First added, first |
| Done      | `AddHookDone`      | In `Client.Done()`       | Last added, first  |

```mermaid
flowchart LR
    S([RunAction]) --> B1["before hook<br/>added 1st"]
    B1 --> B2["before hook<br/>added 2nd"]
    B2 --> ACT[the action]
    ACT --> A2["after hook<br/>added 2nd"]
    A2 --> A1["after hook<br/>added 1st"]
    A1 --> R([error returned to the caller])

    B1 -.->|returns an error| ABORT(["aborted, the action never runs"])
    B2 -.->|returns an error| ABORT
```

## Before And After

```go
func(ctx context.Context, action Action, r Resource, args Options, err error) error
```

A **before hook** that returns an error aborts the action. The before hooks
after it do not run:

```go
c.AddHookBefore(func(_ context.Context, action client.Action, _ client.Resource, _ client.Options, err error) error {
    if action == client.ActionDelete && !confirmed {
        return errors.New("deletion not confirmed")
    }

    return err
})
```

An **after hook** gets the error of the action, or what the after hook before it
returned. It can change the error or drop it:

```go
c.AddHookAfter(func(_ context.Context, action client.Action, _ client.Resource, _ client.Options, err error) error {
    if action == client.ActionDelete && errors.Is(err, client.ErrNotFound) {
        return nil // already gone
    }

    return err
})
```

The client registers the first after hook itself, so it runs last. It adds the
resource to the error, see [Errors](errors.md#the-resource-is-added-for-you).

### Rules

- **Pass the error through.** When the failure is not yours, return `err` and
  not `nil`.
- **Join, don't replace,** when the hook itself fails:
  `errors.Join(err, myErr)`.
- **Return early** for actions the hook has nothing to do with.
- **Never wrap `nil`.** `Wrap(nil)` is an error, so it turns a success into a
  failure.
- **Give a hook that does real work a sentinel of its own**, so the error says
  which hook it came from. The DNS watcher does this:

  ```go
  ips, ipErr := inst.WaitIPs(ctx, timeout)
  if ipErr != nil {
      return ErrDNSWatcher.Wrap(ipErr)
  }
  ```

### They Run In Parallel

Before and after hooks run on the workers of the [Stack](index.md#stack), for
several resources at once. State they share needs a lock:

```go
var mu sync.Mutex
counts := map[client.Kind]int{}

c.AddHookAfter(func(_ context.Context, _ client.Action, r client.Resource, _ client.Options, err error) error {
    mu.Lock()
    defer mu.Unlock()

    counts[r.Kind()]++

    return err
})
```

## Connected And Done

These run once per client and not per action, so they get only an error:

```go
func(err error) error
```

`Open()` runs the connected hooks. Call it after registering all hooks and
before the first action. `Done()` ends the client's work:

```go
c.AddHookConnected(func(_ error) error { return renderer.Start() })
c.AddHookDone(func(err error) error {
    renderer.Stop()

    return err
})

err := c.Open()
if err != nil {
    return err
}

defer func() { _ = c.Done() }()
```

A connected hook that fails aborts `Open()`, and the ones after it do not run.
Done hooks always all run, so cleanup is never skipped.

`Done()` first releases what resources still hold, such as the temporary
instance an image was read from, and then runs the done hooks. Call it once.

Both run on the goroutine that calls them, so they need no lock.

## Scope

A project client copies the before and after hooks of the `GlobalClient` when it
is created. Hooks added to the `GlobalClient` later do not reach it, and hooks
added to a project client stay there:

```go
gc.AddHookBefore(logger) // every project opened after this

blog, err := gc.EnsureProject("blog")
blog.AddHookBefore(audit) // only this project
```

Connected and done hooks exist on the project client only.

## See Also

- [Errors](errors.md) - sentinels and the context added to them
- [Progress](../progress.md) - progress inside one action
