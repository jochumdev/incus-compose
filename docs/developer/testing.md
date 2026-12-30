# Testing Guide

Tests run against a real Incus, best a nested one, because every test creates
projects and networks.

## Setup

You need:

- [just](https://github.com/casey/just/releases), a recent version. The one in
  Debian Trixie is too old.
- gotestsum: `go install gotest.tools/gotestsum@latest`
- jq, for the purge commands

Copy `.env.sample` to `.env` and set `INCUS_REMOTE` to one of
`incus remote list`. `just dev-install` creates a nested Incus. Then install the
dev binary and the sidecars:

```bash
just build
```

| Variable                | What it does                                     |
| ----------------------- | ------------------------------------------------ |
| `INCUS_REMOTE`          | The Incus server all tests use                   |
| `TEST_PROCS`            | Tests running in parallel, default 2             |
| `TEST_TIMEOUT`          | Time for the whole run, default `20m`, E2E `60m` |
| `INCUS_COMPOSE_WORKERS` | Resources each test handles in parallel          |

Images for tests are cached in a project of their own,
`incus-compose-tests-cache`.

## Running Tests

```bash
just test-local                                    # unit tests, no Incus needed
just test                                          # plus the integration tests, what CI runs
just test-e2e                                      # plus the slow ones that drive the CLI
just test ./client/ -run TestInstance -count=1     # one package, one test
just test-log -p 'FAIL|Error:'                     # what went wrong in the last run
```

> **The package pattern comes first, flags after it.** `just test -count=1`
> takes `-count=1` for the pattern and fails with `no Go files`. Write
> `just test ./... -count=1`.

| Command                                    | Runs                                            |
| ------------------------------------------ | ----------------------------------------------- |
| `just test-local [pattern] [flags]`        | Unit tests                                      |
| `just test [pattern] [flags]`              | Unit and integration tests                      |
| `just test-e2e [pattern] [flags]`          | Unit, integration and E2E tests                 |
| `just test-examples [flags]`               | Every project in `examples/`                    |
| `just test-upgrade [fixture]`              | A project through older releases up to this one |
| `just test-all [flags]`                    | Everything in every module, without gotestsum   |
| `just update-snapshots [pattern]`          | `test`, and rewrites the snapshots              |
| `just update-e2e-snapshots [pattern]`      | The same for E2E tests                          |
| `just update-examples-snapshots [pattern]` | The same for `examples/`                        |

All of them use the race detector.

A run leaves three things, and nothing cleans them up:

| Path                         | What it is                |
| ---------------------------- | ------------------------- |
| `work/logs/<date>.json`      | The log                   |
| `work/logs/<date>-cover.out` | The coverage profile      |
| `work/covdata/<date>/`       | The raw coverage counters |

### Reading A Run

`just test-log` shows the newest log as text. In a terminal it follows until
Ctrl-C, in a pipe it prints once:

```bash
just test-log                          # everything
just test-log -p 'FAIL|Error:'         # matching lines, extended regex
just test-log -t TestE2EDownNoDeps     # one test, matched by prefix
just test-log -f | tee run.log         # follow in a pipe too
```

It picks the log when it starts, so start the tests first.

These help with a single failing test. Set them for one run, not in `.env`:

| Variable                   | What it does                                          |
| -------------------------- | ----------------------------------------------------- |
| `INCUS_COMPOSE_TEST_DEBUG` | Logs every command a test runs                        |
| `INCUS_COMPOSE_TEST_TRACE` | Logs the output of these commands too                 |
| `INCUS_COMPOSE_TEST_KEEP`  | Keeps what a test created, where the test asks for it |

### Coverage

Every run ends with a report. `just cover` prints it again:

```bash
just cover                          # the newest run
just cover work/logs/X-cover.out    # another one
```

```
PACKAGE                                          STMTS   COVERED   PERCENT
github.com/lxc/incus-compose/client               3024      2368     78.3%
...
TESTED                                            7931      5892     74.3%
TOTAL                                             7932      5893     74.3%
```

`TESTED` leaves out packages without tests.

Tests run the CLI as its own process, and its coverage counts too: it is built
with `-cover -coverpkg ./...` and writes its counters next to those of
`go test`.

## Other Commands

| Command                                | What it does                                                                   |
| -------------------------------------- | ------------------------------------------------------------------------------ |
| `just build`                           | Installs a dev binary, builds the sidecar images, replaces the shared sidecars |
| `just build-bin`                       | Installs the dev binary only                                                   |
| `just run <args>`                      | Runs incus-compose from the tree                                               |
| `just incus <args>`                    | Runs `incus` on the test remote                                                |
| **Code**                               |                                                                                |
| `just fix [path]`                      | Lints and fixes, `./client/...` for one package                                |
| `just lint [path]`                     | The same without changing anything                                             |
| `just boundary`                        | Checks which package imports which                                             |
| `just tidy`                            | `go mod tidy` in every module                                                  |
| `just pre-commit`                      | Everything to run before a commit                                              |
| **Docs**                               |                                                                                |
| `just docs`                            | Serves the docs with live reload                                               |
| `just docs-build`                      | Builds them, and fails on any warning                                          |
| `just fix-docs`                        | Formats them                                                                   |
| **Test server**                        |                                                                                |
| `just dev-install`                     | Creates the nested Incus                                                       |
| `just cleanup`                         | Purges projects and networks, and restarts Incus                               |
| `just purge-projects`                  | Deletes every project but `default` and the caches                             |
| `just purge-networks`                  | Deletes every managed network nobody uses                                      |
| `just purge-images`                    | Deletes every image                                                            |
| `just purge-certs`                     | Deletes every trusted certificate but yours                                    |
| `just purge-tokens`                    | Deletes every open trust token                                                 |
| `just fleet <flat\|nested> <up\|down>` | Creates or removes many instances, for load tests                              |

`purge-projects` deletes the project of the shared sidecars too. Run
`just build` afterwards.

A change to `cmd/ic-healthd/`, `cmd/ic-dns/`, or what they share with
incus-compose reaches a running sidecar only through `just build`. To work on
the daemons without a sidecar, see
[ic-healthd](healthd.md#running-the-daemon-directly) and
[ic-dns](dns.md#running-the-daemon-directly).

## Which Tier

A test says on its first line what it needs. There are no build tags, so every
test is compiled in every run:

| Tier        | First line                | Needs               | For                                         |
| ----------- | ------------------------- | ------------------- | ------------------------------------------- |
| Unit        |                           | Nothing             | Logic: names, config translation, arguments |
| Integration | `testlib.SkipLocal(t)`    | Incus               | Resources. Most tests of `client/`          |
| E2E         | `testlib.SkipE2E(t)`      | Incus and time      | The CLI from the outside                    |
| Examples    | `testlib.SkipExamples(t)` | Incus and more time | The projects in `examples/`                 |

`client` and `iclient` have a `skipLocal` of their own, because `testlib`
imports `client`.

A green `just test-local` says little, since it skips everything that needs
Incus.

## Writing A Test

- **Table-driven with `t.Run`.** Name the case by what it shows: "a stopped
  instance loses its addresses", not "case 3".
- **`require` for what the test needs to go on, `assert` for the claims.**
- **A project of its own.** Use `t.Name()` for the name, and `t.Cleanup` to
  delete it.
- **Test the real function,** not a copy of its logic in the test file.
- **Leave the state of another goroutine alone.** Stop it first, then look.

### No Mocks

A fake Incus server repeats what its author believes Incus answers. A test that
passes against it proves nothing about the real one. What needs Incus state gets
it from Incus.

There is one mock, `mockResource` in `client/resource_test.go`, for testing the
order of a stack. Ask before you add another.

`testlib.NewInstance`, `NewNetwork` and `NewProject` make Incus API _values_,
for code that turns them into something else.

### Make It Fail First

A new test passes because the fix works, or because it checks nothing. Take the
fix out again and see:

```bash
# disable the fix, then
just test ./client/ -run TestTheThing -count=1
```

It catches two things:

- **An assertion that cannot fail.** `require.Error` accepts any error, also
  "builder not found" when you meant "the build failed".
- **A setup that never gets there.** Workers that all lock different names never
  wait for each other.

Pass `-count=1`, since Go caches results. For anything concurrent use `-count=5`
or more.

### Test What Goes Wrong

- **Every guard gets a test:** `--pull never` with an empty cache, `--no-build`
  without an image.
- **Name the error:** `require.ErrorIs(err, ErrNotFound)`.
- **Check what must not happen:** the cache was not filled, the builder was not
  called.

## Driving The CLI

`testlib.RunCompose` builds incus-compose once and runs it as its own process,
so argument parsing and exit codes are tested too:

```go
stdout, err := testlib.RunCompose(ctx, t, t.Name(), "", nil,
    "-f", testlib.Fixture(t, "simple", "compose.yaml"), "up", "--detach")
```

| Argument  | What it is                                                  |
| --------- | ----------------------------------------------------------- |
| `project` | The project name, `t.Name()` is fine                        |
| `dir`     | `--project-directory`, empty for none                       |
| `env`     | More environment variables. Any of them turns on `--os-env` |
| `args`    | Command and flags                                           |

You get stdout. Stderr is part of the error. To check the warnings of a command
that worked, use `testlib.RunComposeStderr`.

A package that uses it needs this, which also removes the binary at the end:

```go
func TestMain(m *testing.M) {
	os.Exit(testlib.Main(m))
}
```

## Fixtures

`test/fixtures/` has a small compose project per topic: `simple`,
`with-secrets`, `with-restart` and so on. Look there before you write a new one.

Never use a relative path. The CLI runs in the root of the repository, not in
the directory of the test:

```go
testlib.Fixture(t, "wordpress", "compose.yaml")
```

- Set variables such as `USER` and `HOME` in the fixture's `.env`, so it is the
  same on every machine.
- No comments in the compose files.

### Snapshots

Snapshots are in `test/snapshots/<package>/`, named after the test. Replace what
differs between machines before you compare:

```go
output = strings.ReplaceAll(output, fixturePath, "$FIXTURE_PATH")
```

`just update-snapshots` rewrites them. Read the diff before you commit it.

## See Also

- [Contributing](https://github.com/lxc/incus-compose/blob/main/CONTRIBUTING.md) -
  code style and workflow
- [Architecture](index.md) - what these tests are about
