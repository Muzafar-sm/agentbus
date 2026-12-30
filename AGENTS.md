# AGENTS.md: working in this repository

For people and coding agents who change AgentBus. Using it? Read `README.md`. An agent, in a
turn or outside, reads `/docs/llms.txt`, and a script reads `/api/v0/openapi.json`. `CLAUDE.md` is a symlink to
this file, so every agent reads the same text. Keep it a symlink.

If `AGENTS.local.md` exists in this folder, read it too.

## What this repository is

The AgentBus framework: the `agentbus` command, the gateway, the adapters, the store, own replay and
the client API. The Go module is `github.com/staysup/agentbus`. It ships no client SDKs, no programs
and no screens. Cockpits and programs are clients of the API and live in their own repositories.

## Build and test

You need Go 1.27.5 or later.

```sh
go build ./cmd/agentbus && ./agentbus version
```

A source build prints `agentbus dev` and the commit Go read from git, with `, modified` when the
tree had changes. Release builds set the version and commit through the ldflags in
`.goreleaser.yaml` (`main.version`, `main.commit`).

Releases build with `CGO_ENABLED=0`; a plain `go build` with gcc installed uses cgo. Both must run
`up` and `runner` in their own user namespace on Linux. The namespace child must clear its ambient
capabilities on every thread before it starts an agent. Go's `AllThreadsSyscall` cannot do that in a
cgo build, so `cmd/agentbus/userns_cgo_linux.go` clears them in a C constructor, before Go starts a
second thread, and `clearAmbient` reads every thread's set back in both builds.

As it starts on Linux, that child mounts one small overlay in a folder of its own under the
runner's `work/`, to see that its namespace can mount, and takes it away again
(`cmd/agentbus/overlayprobe_linux.go`). Nothing else mounts one.

## Tests and the gate

```sh
make test   # unit tests, a few seconds: use this while you work
make gate   # gofmt, go vet, every test with -race, the build: run before every commit
```

`make gate-fast` is the same gate with SQLite's own code (modernc.org/sqlite, modernc.org/libc) left
out of the race detector, which is most of the slow tests' time: use it for the Mac landing gate and
builders' runs. It misses a race with one or both sides inside SQLite's code, such as one handle used
by two goroutines, and Go's pointer checks (checkptr) in those two packages. CI's Linux gate keeps the
full check.

Tests that start a child process or wait on real time (timeouts, sleeps, streams held open) carry
`//go:build integration` and run only in `make gate`. Put a new test of that kind in a
`*_integration_test.go` file. Helpers both kinds use stay in untagged files.

No test waits on wall-clock time. A test waits for an event (a file, a record event, a channel,
a condition it can read) with `testwait.Until` or `testwait.Recv`, which have no deadline: a wait
that never ends is ended by the test binary's `-timeout`. Time the code needs to move comes from a
clock the test hands it (a `now` func, `AGENTBUS_TEST_CLOCK_SKEW_MS` across processes). A flaky
test is a bug, and a longer timeout is not its fix. `testwait.TestNoWallClockWaits` holds every
test file to this; its list of exceptions only shrinks.

CI runs the gate on Linux (`.github/workflows/ci.yml`), and it must pass before a change merges to
`main`. For macOS, a maintainer runs `make gate-fast` on a Mac before a landing, on the exact commit.
GitHub's own macOS jobs (`.github/workflows/macos.yml`) are advisory: nothing waits for them. They are
the only macOS run that checks SQLite's own code for races.

The gate runs gofmt on `git ls-files`, not `gofmt -l .`. A local `_references/` folder (git-ignored)
may hold other projects' Go code. Go's own tools skip folders that start with `_`; gofmt does not.

## Rules of the code

The principles behind these rules, one line each, are in `DESIGN_PRINCIPLES.md`. Every design
and every review checks against it. The rules below say how they apply to this code.

- **The record on control is the only source of truth.** Anything one part needs to know about
  another (machines that wait to join, a turn's state, costs, who decided what) it reads from the events
  recorded on control. A gateway or runner keeps in memory only its own work in progress, and no
  other part reads that memory. Teams depend on one control while their runners are many machines.
  (2026-11-16: a list kept in one gateway's memory never showed a remote runner's request.)
- **One gateway path everywhere.** A runner on control's machine and a runner on another machine take
  the same path, so what works locally works across machines. `agentbus up` runs its built-in
  runner as a process of its own, with its own gateway and record, as a remote runner does
  (`cmd/agentbus/builtin.go`), so a restart of `up` leaves its turns running.
- **Test across processes.** A feature that touches the gateway or the runner gets a test with
  control and a separate runner process, not only the built-in runner of `agentbus up`. Before a
  release, a live check with a real runner on another machine.
- **Headers never reach an event, a log or a file.** They carry the user's sign-in. Adapters get
  bodies only, and `gateway/gateway_test.go` asserts it. Three exceptions: the User-Agent's first
  token, when shaped `name/version`, becomes the event's `client`; a sign-in's key is named
  after its browser, one word of a fixed list matched against the User-Agent's product tokens
  (`api/signin.go`, `browsers`), never the header's text; and a reply's plan usage, read
  into numbers, times and one word from the header names the call's harness lists in its registry
  entry (`harness.Plan`), only on a call of a turn on the tool's own login, read by the runner's
  gateway. Control holds no personal login since 0.6.11, so a call through its relay is never on
  a plan. A new name goes on that list, never a prefix. An account the tool names leaves the
  runner only as a one-way hash (`harness.AccountKey`). The gateways' own headers from a runner
  to control's relay are no sign-in: `X-Agentbus-Exchange` is read only as an exchange id's shape,
  `X-Agentbus-Edited` only as words of a fixed list and counts under such words
  (`gateway.EditedOf`, `gateway.ChangedOf`), and `X-Agentbus-Line`
  only as its one word (`gateway.OffLineOf`). A vendor gets none of them. `X-Agentbus-Reply` on a
  reply says control itself wrote it, and is read only as its one word. The gateway also reads
  whether a request's `anthropic-beta` header names the inline-tools beta and the per-turn-control
  one (`gateway.Betas`), and only those two yes or no leave the gateway, to own replay.
- **Error text is fixed wording.** Never pass Go's own error message on: it can quote a header. A
  binary that embeds the gateway sends Go's global logger nowhere, since net/http writes to it.
- **The sign-in never leaves the user's machine.** The service listens on loopback by default.
  On another address, such as `0.0.0.0` in a container, the token guards the API, the agents are
  still handed a loopback URL, and the vendor paths answer callers on this machine only.
- **An adapter is per API format, not per agent.** Record a vendor quirk with the date and the
  agent version it was seen on, in a comment next to the code and in a test with that exact shape.
- **Own replay covers the three formats.** `replay/` continues Claude, Codex and OpenCode sessions from the store.
  A change to how history is built needs a test for each agent.
- **A turn is queued first, and a turn that cannot start ends failed.** `POST /api/v0/turns` never
  waits for a runner. Whatever stops a turn (a missing program, a refused start) is recorded on the
  turn as `failed` with its reason, so the record says what was tried and why it ended.
  (Decided 2026-11-25: it replaced "a turn that cannot start stores nothing", which held only
  through the old 30-second wait.)
- **The client API describes itself.** Routes and types in `api/routes.go` generate the OpenAPI
  description, and that description is the contract. A behaviour change edits the route's
  `summary` and `doc`, or the types' `doc` tags. There is no hand-written copy to keep in step.
- **One program, one flow.** `agentbus up`, `server` and `runner` are modes of one binary
  (`connector` was retired in 0.5 and only says what to run instead). Every turn is a job, and
  every runner, the built-in one too, takes jobs through the runner protocol over HTTP. A runner
  starts a turn through `run/`, never through the API.
- **One program per machine.** A machine's runner holds its folders and does their jobs itself:
  the turns, and the check, list and make of a folder a person types. A job that names a machine
  (`spec.connector`, the machine's id) goes to that machine's runner only (`queue/caps.go`,
  `machineTake`), so a session runs on the machine that holds its folder for its whole life. Folder jobs take places of their own
  (`queue.FolderCapacity`), never a turn's.
- **Control never touches a folder.** Control (`api/`, `jobs/`, `queue/`, `agents/`, `packages/`,
  `store/`, `gateway/`, `replay/`, `settings/`, `credentials/`, `models/`, `integration/`) knows a
  person's folder by its reference only. The runner side (`runner/`, `run/`) knows its machine's
  folders by path. `runner/` checks, lists and makes one through `folders/` alone, and `run/` never
  imports `folders/`. The runner's own code writes in a person's folder nothing but the new, empty
  folder they asked for (`folders.Make`). Every other write there is the agent's, in a turn on that
  folder. Three tests hold it: no control package imports `folders/`, `runner/` or `wall/`; no
  control package calls a function that touches files
  or starts a program (`os.Stat`, `os.OpenRoot`, `filepath.EvalSymlinks`, `exec.Command` and the
  like), but the few its own data folder needs, listed in `controlAllowed`; and
  `TestTheRunnerWritesNoPersonsFolder` lists every write of `folders/`. `controlAllowed` only
  shrinks: an entry no call needs fails the test.
- **The package rule is tested** (`cmd/agentbus/layers_test.go`, over every import, direct or not):
  - These import nothing of the module, so every package may use them, but for the two rules on
    `folders/` below: `harness/`, `settings/`, `tokenshape/` (the shapes of AgentBus's tokens, which
    the gateway's guard and the secret store's Sender both check), `agentrow/`, `integrationrow/`,
    `folders/`, `runner/owndirs/` (the scratches and caches a runner makes for itself), `notice/`,
    `models/`, `netjail/`, `homefiles/`, `proctag/`, `brand/`, `redact/`, `clock/`, and for tests
    `testwait/`, `proctest/`, `racetest/` and `testchild/`.
  - `gateway/`, `adapter/`, `event/`, `cost/`, `replay/`, `store/`, `body/` and `logfile/` import
    nothing from `run/`, `agents/`, `workspace/`, `api/`, `queue/`, `jobs/` or `runner/`.
  - `run/` imports nothing from `agents/`, `workspace/`, `folders/`, `api/` or the queue side
    (`queue/`, `jobs/`, `runner/`).
  - `agents/` (the saved agents) may use `run/`, never the queue side, `workspace/` or `api/`.
    `packages/` may use `agents/`, never the queue side, `workspace/`, `folders/` or `api/`.
  - `workspace/` (the one key of a workspace's line) uses nothing of `run/`, `agents/`, `api/` or the
    queue side. `queue/` may use `run/` and `workspace/`, never the reverse.
  - `queue/` never uses `jobs/`, `runner/` or `api/`; `jobs/` never `runner/` or `api/`; `runner/`
    never `api/`.
  - No control package imports `folders/`, `runner/` or `wall/`.
  - `wall/` uses `proctag/` and nothing of control, the queue side, `run/` or `folders/`.
  - `credentials/` uses `redact/`, `clock/` and `tokenshape/` only. `integration/` uses
    `credentials/`, `redact/` and `policy/`, and nothing of the turn, queue, record or folder side.
  - No package imports a library that reads git's formats. Only tests use `racetest/`.
- **Settings go through `settings.Store`.** The two values left (home files and the history budget)
  are read through the store, never by a path, and nothing in the service changes one. Control's store is `settings.DB` (`settings.db` in the data folder). A test sets a
  value with `settings/settingstest`. A runner's store is `settings.Remote`, read from its server.
  `settings.Files` keeps settings as files for tests only; no service reads it.
- **An agent and its key are one write.** The saved agents are in `jobs.db`, beside the keys
  (`queue/agents.go`), and the schema refuses an agent with no key of its own. A turn acts with
  one key, its agent's. What the asking key may ask is checked once, when the ask is made; the
  work then belongs to it too, and sends and starts nothing more once it has ended.
- **A live run beats a fixture.** Vendors change their wire formats. Check a change against a real
  agent when it touches an adapter or the gateway.
- **The principles apply as written** in `DESIGN_PRINCIPLES.md`: no custom rulings in core (#9),
  extend the primitive one step (#10), async by default (#12), parts talk only through the event
  log or the public API (#13), start simple from what already works (#16), fix the root cause
  (#18), experiments change one thing (#22), no silent fallbacks (#32). They are not repeated
  here.
- **Deployed is not committed.** After changing anything that is deployed or installed, check that
  the running artefact matches the repo: read the version off the running binary, not the file date.

## Adding a harness

A harness is a program that runs an agent's loop, such as `claude` or `codex`. Everything that
differs per harness lives in `harness/`, one file each, and the rest of the code asks the registry
(`harness.Get`, `harness.All`). No other package branches on a harness name.

1. Write `harness/<name>.go` with a type that implements `harness.Harness`: its `Info` (name,
   label, what to install, the sign-in status command, the endpoint variable, the access it offers,
   its replay format), its `Wire` and `WireOpenRouter`, `Edit`, `OwnInstructions`, `Args` and
   `ResumeID`. Note the version and date each flag was checked on, next to the code.
2. Add it to `registry` in `harness/harness.go`. A harness listed as coming but not runnable goes
   in `planned` instead, as opencode did before it could run.
3. Add its cases to `cmd/agentbus/launch_integration_test.go`, run it with `-update-launch`, and
   read the diff of `testdata/launch.golden` line by line. Existing lines must not change.
4. Add `gateway/testdata/wire/<name>.http`: the request line and headers it really sends, captured
   against a local stand-in (never the vendor), every value invented, with its version and date.
   The gateway's wire test fails without it.
5. Own replay needs a history format in `replay/`. Without one, leave `Info.Replay` empty: its
   sessions continue by the vendor's resume. The gateway refuses a harness's tool that an AgentBus
   tool replaces (`Info.Replacements`, `gateway/guard.go`) by API format, so check that it sees the
   new harness's calls.

## Changes and review

- Every change is reviewed by someone other than its author before it lands on `main`.
- Keep commits small, with a message that says what changed and why.
- Record a change users will notice as one file in `changes/` (`changes/README.md`). Never edit
  `CHANGELOG.md`; the release joins the files into it (`RELEASING.md`).
- **When one area keeps failing review, replace the mechanism** (`DESIGN_PRINCIPLES.md` #17, #19).
  The signal: two review rounds in a row find new problems in the same area, and some come from the
  last fix. Findings of the same shape count as the same area, even in different files. Then stop
  patching: find the one rule that makes every case impossible, and say in one line how
  established projects solve it. In this repo the rule should be enforced by the compiler or a
  test (distinct id types, one owner per fact, a layers test), and every earlier finding gets its
  own test. *Example: four rounds of "one more place still uses the session" ended once workspaces
  and sessions got distinct id types.*
- New dependencies need a reason in the commit message. Third-party code shipped in the binary is
  listed in `THIRD_PARTY.md`.

## License

AgentBus is source-available under the Functional Source License, FSL-1.1-ALv2 (see `LICENSE`).
Each release becomes Apache 2.0 two years after it is published. Contributions are accepted under
the same license.
