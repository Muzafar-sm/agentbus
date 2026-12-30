<!--
For people who edit this README. It is for the person who uses AgentBus:
what it does for them and how to start, in the fewest true words. Details live
in docs/ and the API reference, one link away. One header level. One command
per copy block. No section that only says "see elsewhere".
-->
<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/agentbus-logo-dark.svg">
  <img alt="AgentBus" src="assets/agentbus-logo-light.svg" width="360">
</picture>

**Control every AI agent in a single place.**

[![GitHub stars](https://img.shields.io/github/stars/staysup/agentbus?style=flat)](https://github.com/staysup/agentbus/stargazers)
[![Latest release](https://img.shields.io/github/v/release/staysup/agentbus)](https://github.com/staysup/agentbus/releases)
[![CI](https://github.com/StaysUp/agentbus/actions/workflows/ci.yml/badge.svg)](https://github.com/StaysUp/agentbus/actions/workflows/ci.yml)

[Quickstart](#quickstart) &nbsp;&bull;&nbsp; [Demo](https://github.com/StaysUp/agentbus/releases/tag/v0.6.16) &nbsp;&bull;&nbsp; [Docs](#docs) &nbsp;&bull;&nbsp; [Principles](DESIGN_PRINCIPLES.md) &nbsp;&bull;&nbsp; [Cockpit](https://github.com/StaysUp/agentbus-cockpit) &nbsp;&bull;&nbsp; [Releases](https://github.com/staysup/agentbus/releases)

</div>

This page is for you, the person who uses AgentBus. An agent, in a turn or outside with a key, reads `/docs/llms.txt`, a
script reads `/api/v0/openapi.json`, and anyone changing the code reads
[CONTRIBUTING.md](CONTRIBUTING.md).

[![AgentBus 0.6.16: a founder agent hires a team from one brief, Claude and Gemini build at the same time, Codex checks the work until it finds nothing, and the map shows who asked whom and what it cost. Click to watch the 90-second demo.](assets/founder-0616.png)](https://github.com/StaysUp/agentbus/releases/tag/v0.6.16)

AgentBus runs the coding agents you already have: Claude Code, Codex, Antigravity, OpenCode or any
OpenRouter model. It sits between them and the model vendors, and it records every step.

- **Your agents work together.** Claude can ask Codex, or any agent from any vendor, to answer a
  question, take on a task or check its work. The answer comes back into the same session. The
  map shows who asked whom, live.
- **Talk to a busy agent.** A message reaches it while it works, at its next step. You don't wait
  for the turn to end. Antigravity reads it at its next turn, and so does any agent when the
  message is long.
- **You see every model call** and what it cost: exactly what each model was sent, piece by piece,
  and what it answered.
- **Automations do the routine work.** Write the steps once, and they run on a schedule, after
  another agent finishes, or when you press Run. Each step asks an agent, runs a command or calls a
  service such as GitHub.
- **The record stays on your machine.** Your sessions, every model call and reply, and the vendor
  keys and tokens you save are kept in AgentBus's data folder. Each harness's login stays where the
  harness keeps it.

Want AgentBus hosted for your team? [Ask for early access](https://staysup.io/teams).

## Install

You need macOS or Linux, and a harness, the program that runs an agent: `claude`, `codex`, `agy`
or `opencode`. Install AgentBus in **one** of these ways:

**Install script** (puts the binary in `~/.local/bin`):

```sh
curl -fsSL https://raw.githubusercontent.com/staysup/agentbus/main/install.sh | sh
```

**Homebrew** (macOS or Linux). On Homebrew 7+, trust the formula first:

```sh
brew trust --formula staysup/tap/agentbus
```

```sh
brew install staysup/tap/agentbus
```

**From source** (Go 1.27.5 or later). A source build has no cockpit, and not what the box needs
to run. `agentbus up` then prints the one command that installs the full release.

```sh
go install github.com/staysup/agentbus/cmd/agentbus@latest
```

Check the install with `agentbus version`. The script never edits your shell profile. If
`~/.local/bin` is not on your PATH, it prints the line to add for zsh, bash or fish. Set
`AGENTBUS_INSTALL_DIR` for another folder, or `AGENTBUS_VERSION` for another release.

## Quickstart

From nothing to two vendors talking about the same work. You need `claude` and `codex` installed,
and a Claude and a ChatGPT subscription.

1. **Start AgentBus.** Run `agentbus up -open`. It opens the cockpit in your browser. If the link
   has expired, run `agentbus open`.
2. **Add your agents.** A new AgentBus has no agents. Press **+ New** at the top of the Agents
   column, pick **Claude Code** in **From**, and press **Create agent**. Do the same for
   **Codex**, under **Harnesses**.
3. **Log in to your harnesses.** If you have not yet, run `claude auth login` and `codex login` on
   this machine. AgentBus uses each harness's own login, so you do this once per machine. The
   Machines page shows whether each is logged in.
4. **Ask Claude something.** Press **+ New** at the top of the Sessions column, pick Claude Code,
   type the full path of a project folder, or press **Browse**, and press **Start**. Send a first message, such as "what
   does this project do?".
5. **Ask Codex about it.** In the same session, send "ask Codex what it thinks of your answer".
   Claude asks Codex, and Codex's answer comes back into the session.

Every turn and every model call is now in the record, with its cost.

## Where an agent works

**With no folder.** An agent and a prompt are enough to start work through the
API. The session gets a scratch folder on the machine that runs it. The scratch
goes when you archive the session.

**Asked by another agent.** An agent that another agent asks gets an empty
scratch of its own, unless the ask names a place. It does not see the asker's
files or work the asker has not pushed. To share that work, the asker names the
folder, shares its own scratch, or pushes a branch.

**On a folder of yours.** An agent works in your folder itself, and its edits
land there at once. An agent that needs a place of its own works in a scratch.
It hands its work over by pushing a branch.

**The box.** AgentBus runs the whole agent inside a wall. It can write where it
works, its own temp folder, its agent's cache, and its harness's own state files. The box
is a guard against mistakes. It does not hide your secrets: the agent reads what
your terminal reads.
An agent saved with **Runs in a box** off runs with no wall, like your terminal.
Its key must allow that. Use it only for an agent you trust fully.

[Where agents work, in detail](docs/MODES_AND_AGENTS.md) has the full table.

## Have work checked

Ask for it in the session: "ask Reviewer to check your last change". A model from
another vendor is the best reader, since it does not share the first one's blind
spots. Name what to read: a folder, a branch or a pull request. What it finds
comes back into the session.

## Automations

An automation is a file of steps, and each step is one call of one tool. A step
can use what an earlier one ended with. It starts on a schedule, when a turn
ends, when an agent runs it, or when you press **Run**. Add one from your own
file under Library, **Automations**, or a ready-made one from **Packages**.
**Check** shows its steps and what your key must allow before anything is added.

Two are ready-made, for a GitHub repository. Read them first, in Packages: press
the name, and it says which agents it needs and what to set up.

- **Daily gap scan** reads what your agents had to work around, and files issues
  for it.
- **Daily PRs and issues** goes over open pull requests and new issues, comments
  where it helps, and reports to you.

Once added, they run every day by themselves, and **they publish on GitHub
without asking you first**. Their text says how to make them only report.

## Packages

**Packages** in the cockpit lists what you can add: agents, automations, tools
and integrations. A package is a ready-made definition. Adding one runs nothing
right away. An automation with a schedule, or one that waits for a turn to end,
then starts by itself. Claude, Codex, Antigravity and OpenCode are general agents with no
role. Builder, Reviewer and others come with one. Builder hands its work over by
pushing a branch and opening a pull request on GitHub, and it never merges.

A tool is what an agent, or a step of an automation, calls. As a package it is a
name, its inputs and one call. Every install starts with three such tools:
`ask_agent`, `run_command` and `run_automation`. The packages are in the public
[registry](https://github.com/StaysUp/agentbus-registry), and each release
carries its own copy.

## Agents can run AgentBus too

Everything the cockpit does goes through one API, and every agent gets it as a
tool. An agent can start work, ask other agents, have work reviewed, stop turns
and read the record.

**The lines on its key say what an agent may do there.** An agent made without
lines may do all that the key that made it may. Made by you, that includes
managing agents, keys, secrets, integrations, automations, tools and machines. A
package can bring its own lines.

**A few rules hold whatever the lines say.** An agent sends work only to its own
session and to those that belong to its key: the ones it opened, and the ones
opened by work it asked for. One that works with no folder sends none to a
session on a folder. No agent can archive a session.

An assistant outside AgentBus can use it too. Give it a key and the tool server
(MCP), `http://127.0.0.1:8787/api/v0/mcp`, with the header `Authorization:
Bearer <key>`. `read_api` reads, and `call_api` makes any call. Both point it to
one guide, `/docs/llms.txt`. It also gets the tools of the integrations its key
may use, except those that run on a runner.

## Archive a session

Archive a session when its work is done. The sessions it opened by asking other
agents go with it. Those it opened with `report: none`, and those an automation
opened, stay. The files of the ones archived are removed: session homes and
scratch, **with any work in a scratch that was not pushed**. A scratch that
another open session uses stays. Your folder is not touched, and the history
stays.

## Logins and keys

- **Your harnesses' logins.** A turn on a subscription uses the harness's own login on the machine
  that runs it (`claude auth login`, `codex login`, or `agy`). The Machines page shows each login.
- **Vendor keys.** An agent can use an API key instead, from OpenRouter, Anthropic, OpenAI, Gemini
  or xAI. Set it once under **Keys**, **Models**. With an OpenRouter key, Claude Code, Codex and
  OpenCode can run on the models OpenRouter offers.
- **AgentBus API keys,** for scripts and assistants that call the API. The first `agentbus up` makes
  your first key and saves it in the data folder's `token` file. Make and remove others under
  **Keys**, **API keys**. A key may do what its lines allow. The first key may do everything, so
  keep it as you keep a password.
- **What a key makes belongs to it:** keys, agents, automations and their work. Revoke it and they
  end with it. A turn that is already running may finish, but sends and starts nothing more through
  AgentBus. Its model calls on a harness's own login go on, so stop the turn to end those.
- **The sign-in link.** `agentbus up` prints a one-time link to the cockpit. For a new one, run
  `agentbus open`. It also gets you back in if you revoke every key.

Agents can also run on other machines (early): see `agentbus join --help`.

To keep a Linux runner running, a systemd user unit, in
`~/.config/systemd/user/agentbus-runner.service`. `ExecStart` is the command
`agentbus join` printed, with `-finish-within 3h` added and the full path of
`agentbus`, and `PATH` names the folders your harnesses are in:

```ini
[Service]
Environment=PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin
ExecStart=%h/.local/bin/agentbus runner -server https://your-control.example -finish-within 3h
# A restart or stop lets running turns finish, for at most 3 hours: only the runner gets SIGTERM.
KillMode=mixed
TimeoutStopSec=185min
# When you log out for good or the machine shuts down, the turns are stopped at once.
ExecStop=/bin/sh -c 'systemctl --user is-system-running | grep -qx stopping && kill -INT "$$MAINPID"; exit 0'
Restart=on-failure
# The kernel may stop a turn's process for memory; keep the runner and the other turns.
OOMPolicy=continue

[Install]
WantedBy=default.target
```

Then `systemctl --user enable --now agentbus-runner`, and `loginctl enable-linger` so it runs
while you are logged out.

`systemctl --user restart agentbus-runner`, after an upgrade say, lets the turns running finish
first: the runner takes no new turn, the machine stays on the Machines page with its turns, and
turns sent meanwhile wait for the new runner. `stop` waits the same way. To stop the turns at
once, run `kill -INT $(systemctl --user show -p MainPID --value agentbus-runner)`. A turn still
running after 3 hours is stopped. Without `-finish-within`, as in a container, SIGTERM stops the turns at
once.

## Upgrading

Read the two notes below first. Then install again the way you installed, and restart
`agentbus up`:

- **Install script:** run the same `curl ... | sh` line. It replaces the binary.
- **Homebrew:** `brew upgrade staysup/tap/agentbus`.

Your sessions and settings stay as they are. If you run runners on other
machines, upgrade them too: control gives no work to a runner older than 0.7.7,
and the machine's row says so.

**If you used Copy, finish with your copies on 0.7.6.** Copy is gone in 0.7.7.
Let the turns that work in a copy end, and let running Applies finish. Then apply
or discard what each copy holds. After the upgrade AgentBus cannot do either, and
a session that worked in a copy takes no more turns. The old copies stay on disk,
in `~/.local/share/agentbus-runner/work/copies` on each machine (or `work/copies`
in your `AGENTBUS_RUNNER_HOME`). AgentBus does not touch them. An agent saved in
Copy mode does no work on a folder: make a new one from **Packages**.

**From before 0.7.6:** install 0.7.6 first, with its own install script, and run its upgrade program,
`upgrade076`, on your data folder. This release refuses an older folder and changes nothing in it.
The [release notes](release-notes/v0.7.6.md) have each step, and how to go back.

```sh
curl -fsSL https://raw.githubusercontent.com/staysup/agentbus/v0.7.6/install.sh | AGENTBUS_VERSION=0.7.6 sh
```

From before 0.7.1: each runner keeps its own folder, `~/.local/share/agentbus-runner` (or
`AGENTBUS_RUNNER_HOME`). `agentbus up` starts only once the machine's id and sign-in are moved there.
Without them, `agentbus runner` asks you to join again, and joining makes it a new machine.
The [0.7.1 release notes](release-notes/v0.7.1.md) give the steps.

From before [0.6.11](https://github.com/StaysUp/agentbus/releases/tag/v0.6.11): Connect is gone. Log in to your harnesses on each machine that runs turns on a subscription.

## Known limits

- **Windows** is not supported yet.
- **Ubuntu 24.04 and later:** Without AgentBus's AppArmor profile, the wall may not
  start, so turns in the box do not run. This install puts the profile in place:
  `curl -fsSL https://raw.githubusercontent.com/staysup/agentbus/main/install.sh | sudo AGENTBUS_INSTALL_DIR=/usr/local/bin sh`
- **Nothing hides your secrets from an agent.** It reads what your terminal reads: `~/.aws`,
  `~/.ssh`, git credentials, a `.env`.
- **A key's lines cover what an agent does through AgentBus, not what its own shell does.** The box
  limits what it writes, not the network: an agent's shell can still reach the internet, and use a
  login it finds on the machine. A wall for that is planned.
- **Saved vendor keys and tokens are not encrypted on disk.** They are files in the data folder that
  only your user can read.
- **On an address other than this machine's, AgentBus speaks plain HTTP.** Put TLS or a tunnel in
  front of it before you join other machines.
- **Antigravity and OpenCode do not get an agent's role yet,** only AgentBus's tools. Say in the
  message what you want from them. Antigravity also keeps its own subagents on, and OpenCode makes
  no edits when its folder is below a git repository's root.
- **In the box, a tool that writes outside its own folders is refused.** A cache
  or state folder AgentBus does not know yet fails with a refused write. Install
  plugins and tools from your own terminal.
- **Docker is a way past the box.** An agent can ask it to write any folder you
  can reach, also when the agent works in a scratch.
- **No command waits for you, and AgentBus refuses none by what it says.** The box limits what an
  agent can write. Lines on its key limit what it does through AgentBus.
- **OpenCode runs on an OpenRouter or xAI key, for now.** Its own login does not work through
  AgentBus yet.
- **In the box, a Claude turn can stop because Claude's sign-in ran out.** Claude may not be able
  to save a renewed one from inside the wall. The failed turn says what to do. On your own login, run
  `claude` once in a terminal on that machine, then send again. On a Mac, an agent with a Claude
  sign-in of its own needs this after about 8 hours, each time: run the line the turn shows. This
  stays so until 0.7.8.
- **After an upgrade, new turns wait for the running ones.** The runner on the old build finishes
  the turns it is running, takes no new ones, then hands over to the new build. Upgrade when no
  long turn is running.

Every deeper case of the wall is in [SECURITY.md](SECURITY.md#limits-of-the-wall).

## Docs

The running service describes its own API, without the token or the internet:

- `http://127.0.0.1:8787/docs`: the API reference, as a page.
- `http://127.0.0.1:8787/api/v0/openapi.json`: the same, as OpenAPI 3.1. It is the contract.
  Generate a client from it in any language.
- `http://127.0.0.1:8787/docs/llms.txt`: the guide, one page for agents in a
  turn and for assistants outside with a key.

Where agents work, the box and what each agent gets:
[docs/MODES_AND_AGENTS.md](docs/MODES_AND_AGENTS.md).

Running agents on more than one machine is described at `/api/v0/runner/openapi.json`. Third-party
code in the binary is listed in [THIRD_PARTY.md](THIRD_PARTY.md).

To contribute, read [DESIGN_PRINCIPLES.md](DESIGN_PRINCIPLES.md) first, then
[CONTRIBUTING.md](CONTRIBUTING.md) and the [ROADMAP.md](ROADMAP.md). See [SECURITY.md](SECURITY.md)
for reporting a vulnerability.

## License

Free to use, change and run, including inside your business. You can't sell it as a competing product or service. Each release becomes Apache 2.0 two years after it is published.

Licensed under the [Functional Source License](https://fsl.software) (FSL-1.1-ALv2). See [LICENSE](LICENSE).
