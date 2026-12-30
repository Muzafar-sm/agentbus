# Security

This page is for anyone who wants to know what AgentBus protects, what it does
not, and how to report a problem. It describes AgentBus 0.7.7.

To report a vulnerability, email **security@staysup.io**. Please do not open a
public issue for one. [What to send](#report-a-vulnerability).

## What AgentBus protects, and from whom

AgentBus runs coding agents on your machine, with your files and your logins. An
agent can make a mistake. It can also follow instructions someone planted in a
file or a web page it reads. AgentBus protects these things from that agent,
from other users of the machine, and from callers with no key:

- **Your files, from an agent in the box.** The wall refuses every write outside
  the place the agent works in, its own temp and cache folders, and the state
  files of the agent tools. An agent that works with no folder writes in a
  scratch, and not in any folder of yours.
- **Control of AgentBus.** Nobody can read your work or act through the API
  without a key, a turn's own token or the token of a machine you approved. What
  a turn may do is what the lines on its agent's key allow.
- **The keys and tokens you store.** AgentBus adds them to a call itself. The
  agent gets a stand-in for a model key, and nothing for an integration's token.
  No route gives a stored value back.
- **The record.** The gateway writes down each model call that passes through
  it. So it is not the agent's own account of what it did. The logins and keys
  AgentBus handles are hidden in it.

The security boundary is the wall. It is early work, and we are still hardening
it. Its exceptions are under [Known limits](#known-limits).

## What AgentBus does not protect

- **Anything, from an agent with `box: none`.** It has no wall. It acts as you.
- **The folder you start an agent on.** In the box it still writes that folder
  at once.
- **AgentBus, from an agent whose key is wide.** It may do in AgentBus what its
  key may do. That is all you can do, unless you narrow the key: it could save an
  agent with `box: none` and ask it.
- **Your secrets, from an agent that can read your disk.** Every agent can read
  what your terminal reads, such as `~/.ssh`, `~/.aws` and a `.env`, and the
  network is open. The wall limits writes. It does not stop an agent from
  sending out what it read.
- **What a command does elsewhere.** A push, a post or a deploy made with your
  credentials is real, in the box or not. Nothing undoes it.
- **You, from code an agent wrote.** Read a change before you merge or run it.
- **Your data, from your own OS user.** The record and your stored keys are
  plain files that only your OS user can read. They are not encrypted.

**AgentBus reads no command to allow or refuse it, and no call waits for you.** A
`git push` or an `rm` runs when the box and your own credentials let it. The box
limits what a turn can write. A key's lines limit what it does through AgentBus.

## What a key can do

**Your first key is the root key, and it holds your full authority.** Anyone
with it controls your agents, and an agent with `box: none` can do on your
machine what you can. Any other key may do what the key it was made from may do, less what its
own policy takes away. Made with no policy, it may do all of it.

**One check decides.** Every request passes only if every key up the chain, from
the root key to the one that acts, lets it. So a key is never wider than the key
above it, whatever its own policy says. AgentBus also refuses to make a key, or
change one, with a line the keys above do not cover. A key may narrow itself,
never widen itself. A key above it may give back what it took away. A key ends
itself and those below it, never one above or beside it. The same holds for what
belongs to a key: an agent, an automation or an on is changed or removed with a
key it belongs to, or one above it.

**A turn acts with one key: its agent's.** Whoever asks is checked once, when
they ask: may their key start that agent. After that no line of the key that
asked decides anything. Only its end does (see Revoking a key). So a narrow key that may start an
agent gets work done that it could not do itself: let it start only agents you
would trust it with. A reply that comes back, and a retry, are not asked again.
A trigger asks with its own key each time it fires.

**A change reaches the next turn.** A turn keeps the lines its agent's key had
when it started. Press Stop to end it now. While it finishes under a key that
has ended, it makes no key and no agent, and starts no turn.

The table shows what each may do by default, with a key nobody narrowed. A turn
works in a folder of yours, or in a scratch when its session has no folder.

| | An API key | A turn in a folder | A turn in a scratch |
|---|---|---|---|
| Start turns and ask agents | yes | yes, in its own session and those that belong to its key | the same, but in none that works in a folder |
| Read sessions, turns and costs | all | all | all |
| Stop turns, rename sessions | yes | yes | yes |
| Have a session's replies delivered | yes | yes | only to a session in its own scratch |
| Make a workspace on a folder | yes | yes | no |
| See and check the folders of a machine | yes | yes | no |
| Change agents, secrets and machines, and list the names of secrets | yes | yes | yes |
| Add or remove an integration | yes | yes | yes |
| Make and revoke keys | yes | yes | yes |
| Archive a session, which removes its files | yes | no (a guard: it acts as you) | no |

**The lines on its key take a "yes" away.** `forbid permissions` takes the
changes to agents, secrets, machines, integrations and keys. The four general
packages (Claude, Codex, Antigravity and OpenCode) bring that line. To keep an
agent from other sessions, write lines, such as `forbid read on Session::**`. A
line cannot say "all but its own" yet, so that one also takes away its own
session.

**An agent can ask a stronger agent.** A turn acts with the key of the agent that
runs it, not of the one that asked. So an agent whose key is narrow, but may
start one whose key is wide, can have that one do what it may not, such as make a
key. To stop it, forbid the start: `forbid startTurn on Agent::**`, except
the agents it may ask.

A turn never gets an API key from AgentBus. It gets a token of its own.

**What a policy is not.** It decides what goes through AgentBus's API. It does
not hold an agent's own processes: that is the wall, and a turn with
`box: none` has none. Whether an agent may ask for none is its key's:
`{"action": "box", "on": "Box::none"}`, read as each turn starts.
In this release a line on `Model::` or `Folder::` is kept, with a warning, and
not applied.

**Names are weak.** Policies name agents and keys by name. A renamed agent no
longer matches the lines that named it, and the rename says which. Two keys may
have the same name; name a key by its id when it matters. `Agent::*` does not
match a name with a `/` in it; `Agent::**` matches every name.

**Refusals are recorded.** Each one, a refused read too, answers 403 with the
line that refused and writes an `action.refused` event. The same refusal again
within a minute is counted, not written: the next one says how many were left
out, in `repeats`. A refused refresh of a models list, and a save of a secret
that may not add its integration, answer 200 without that part, and are recorded
too.

**The event stream shows a key what it may read.** An event of a session goes to
a key that may read the session. Any other event goes to a key that may read
what it holds: a key's policy to one that may read that key, a stored key's name
to one that may list them. The rest is left out, with no notice. A change of the
key's policy holds on a stream that is open already. A revoke closes it.

**A policy that cannot be read allows nothing.** That holds for a key, and for
the lines a turn started with.

**Making a key.** AgentBus shows a key once and keeps only its hash. `GET
/api/v0/keys` lists each key's name, its policy and the key it was made from.
The record names the key on the turns it starts and the keys it makes. The service log has a line for every call it makes,
reads included.

**The tree of keys.** Every key names the key that made it. Your first key is the
root, and every other key leads up to it.

**A cockpit sign-in is a login of a key, not a key.** A browser that signs in
holds a sign-in of the key that made its link, or of the root key from a link
`agentbus up` or `agentbus open` made. It has no policy and owns nothing: what
it does is done by its key, and the record names the key, with the sign-in
beside it. `GET /api/v0/keys/{id}/signins` lists a key's sign-ins. Ending one
signs that browser out and ends nothing else. Ending the key ends them all.

**An agent's key.** Every agent has a key of its own, made with it. The agent's
turns act with it. It has no value, so nobody can use it from outside. What an
agent's turn makes, a key or another agent, is below that agent's key. `GET
/api/v0/keys` lists it with the agent's id.

**Revoking a key.** `DELETE /api/v0/keys/{id}` works on any key. The key, and
every key made below it, is refused from its next use, and so is a sign-in code
it made. An agent whose key ended takes no new turn: one that waited is
cancelled, and its homes are removed from its machines.
Removing an agent ends its key in the same way. Revoking the root key ends every
key and every agent.

**What a key makes belongs to it.** A turn belongs to its agent's key, and to
every key of whoever asked for it: the API key, or all the keys of the turn that
asked. When A asks B and B asks C, C's turn belongs to the keys of A, B and C.
So do the commands, folder jobs, triggers and runs it makes. A run also belongs
to the key its automation belongs to, and all below the run to the same. Once
one of a turn's keys has ended, or a key above it:

- **A turn that runs is not stopped, but sends nothing more through AgentBus:**
  no call of an integration, no git, no model call on an API key. It may finish
  and hand in its work.
- **It starts, makes, changes and ends nothing:** no turn, no job on your folder,
  no key, no agent, no trigger, no stop, no new name. It still reads and writes
  events.
- **A turn that waits does not start.**

**A session belongs to keys too:** those of the turn, or the key, that opened it,
written once as it is made (`owners` on `session.created`). An agent sends work
only to its own session and to those that belong to its own key. Your key above
two agents gives neither the other's sessions, nor yours. A session opened from
a copy before 0.7.7 sends only to others opened from one. This limits sending
only: what an agent may read, rename or stop is in its key's lines.

**After a leak,** revoke the key. What stays is what its turns made before that:

- Keys, agents and automations. They are below the agent's key, not the leaked
  one. The schedule or event that started such an automation ends all the same;
  whoever may run it can still call it.
- Machines it approved, and what its turns wrote, stay too.

To find and stop them:

1. Read `GET /api/v0/keys/{id}/made`, before the revoke or after it. `ends`
   lists the keys, agents and triggers a revoke ends. `goes_on` lists the turns
   that name the key and still run.
2. Stop each of those turns if it should not finish:
   `POST /api/v0/turns/{id}/stop`. A turn on a tool's own login still reaches its
   model until then, since those calls go from its own machine.
3. Look in the record for what its turns made, those that ended too. Read it from
   its start with `GET /api/v0/events?store=ID&after=0`. The store id is in the
   answer to `GET /api/v0/turns`. Each `turn.asked` event names a turn and, as
   `key_id`, the key that asked first. A `key.created`, `settings.changed` or
   `on.registered` event says in `by` which turn or key made it. Revoke the keys,
   remove the agents, and remove the triggers with `DELETE /api/v0/ons/{id}`.
4. If you cannot tell what an agent made, remove the agent. That ends
   every key, agent and trigger it made.
5. Read the service log for the key's own calls, reads included.

A leaked cockpit sign-in acts as its key: what it made belongs to that key.
Ending the sign-in does not end it, so look for that too.

**Getting back in.** Run `agentbus open` on the machine. It prints a one-time
sign-in link and needs no key. It works through a socket in the data folder,
with a proof that is made new at each start. Only your OS user can read that
folder. The wall hides it from turns in the box, with the exceptions under
[Ways past the wall](#ways-past-the-wall). Each sign-in is a sign-in of the
root key, or of the key that made its code, as that key is at each call. What
you make in the browser belongs to that key, so ending a sign-in ends nothing
else. Past ten sign-ins of one key, the one used longest ago ends. When the
root key was revoked, the sign-in is of a new root key.

**Your first key.** `agentbus up` makes it at the first start and shows it once
if it runs in a terminal. It is also in the data folder's `token` file (mode
0600). To move it out:

1. Copy the file's one line to where you keep secrets. On macOS,
   `security add-generic-password -s agentbus -a "$USER" -w` asks for it.
2. Check it:
   `curl -H "Authorization: Bearer $KEY" http://127.0.0.1:8787/api/v0/sessions`.
3. Remove the file: `rm ~/.local/share/agentbus/token`. AgentBus keeps working
   and does not write it again.

## Where credentials live

Control is the part that holds the record and the API. A runner is the part that
runs agents. `agentbus up` starts both on one machine.

| Credential | Where it lives | Where AgentBus sends it |
|---|---|---|
| Your tool's login, such as Claude's or ChatGPT's | where the tool keeps it, on the machine that runs the turn | to that vendor only, never to control |
| A login you made for one agent (`home: agent`) | where the tool keeps it for that agent's home, on that machine. For Claude on a Mac that is the Keychain | the same |
| A stored key, such as `model/anthropic` | in control's data folder | from control to that key's vendor only |
| An integration's token, such as `integration/github` | in control's data folder | from control to that integration's service only |
| An AgentBus API key | where you keep it; control has its hash | to control |
| A runner's token | in the runner's own folder; control has its hash | to control |

**Your tools' logins.** The call goes from the tool, through AgentBus's gateway
on the same machine, to the vendor. AgentBus does not store the login.

**Stored keys.** Set one with `PUT /api/v0/secrets/{kind}/{name}`. Each is a
plain text file, mode 0600, in the `secrets` folder of control's data folder.
**It is not encrypted.** Anyone who can read your files as you, or a backup of
them, can read it. You can replace or remove a key, and never read it back. Each
change is recorded, without the value.

A remove that was interrupted can leave a file named
`.removing-<kind>.<name>.<tag>` in that folder, with the key still in it.
AgentBus keeps it, and each start logs the key's name. Delete the file to clear
it, or rename it to `<kind>.<name>.json` to put the key back.

Model keys from before 0.7.1 are still in `<name>.key.json` files in the data
folder's `subscriptions` folder. AgentBus no longer reads them and does not
remove them. Remove them once your new keys work.

**Integrations.** An integration is another service, such as GitHub. Its token
is a stored key, `integration/<name>`. You add the integration first, from a
package AgentBus comes with, then set its token. Adding it is the action
`createIntegration`; setting the token is `setSecret`. Your key and that of an
agent you did not narrow hold both. Take one away from an agent with a line on its key, such as
forbid `createIntegration`. Neither does the other's work: an add takes no
token, and a token adds nothing.

**A token goes only to its package's own addresses.** The package fixes them. No
request, no setting and no stored row of AgentBus names another, and a service
at another address is another package. When you set the token, AgentBus sends it
to that service at once, to read its tools. If the service refuses it or does
not answer within 30 seconds, the token stays stored, and the answer says why.
A token kept under that name before the add is not used until you set it again.
The tools are read again with the stored token when you ask for it
(`refreshIntegration`, at `permissions`, as setting the token is), and when an
agent calls a tool the package offers and the list lacks: at most once in 10
minutes for each integration, and only for an agent whose key lets it call that
tool. A read that fails keeps the tools there were.
A build you make from source also takes a test setting that replaces the
packages; a release ignores it.

**A token is not bound to the address you set it for.** If a later release
changes a package's address, the stored token goes to the new one. If a release
no longer has the package, the token goes nowhere, and you can only remove the
integration.

**What a package needs is text, and AgentBus acts on none of it.** A package
says how to get its token and what a runner must have. AgentBus shows you that
text and installs nothing. It checks a need only in its own secret store and the
runners' last reports. While one is not met, a call through the integration is
refused and not sent. Setting the token still reads the service's tools, as
above. An agent whose key forbids `permissions` reads whether an
integration is ready, and never whether its token is set.

Control adds the token to each call. No turn is given it. Removing the
integration removes its token, if it takes one.

**A key decides who uses an integration.** The action is `use` on
`Integration::<name>`. It covers the integration's tools, its HTTP paths and its
git. Each call has a level, which the package gives it:

- `read`: it changes nothing there. A clone and a fetch are reads.
- `write`: it makes or changes something. A push and opening a pull request are
  writes.
- `send`: it posts as you, in public.
- `delete`: it removes something. A tool the package gives no kind is one.

A line on a level holds for these calls too. A key that forbids `send` calls no
sending tool, and does not see one in its list. A key with `read` alone fetches
and does not push. To let an agent only read at GitHub, forbid `write` on
`Integration::github`. A key you have not narrowed uses every integration.

A call goes or is refused at once. Nothing of an integration waits for you. Each
refusal is an `action.refused` with the line and the tool. An agent needs `read` as well, to reach the
integrations at all.

**The package's word is final.** A service also says what its tools do, and
AgentBus decides nothing by that. A tool the package does not name is offered to
nobody. The record names it once (`integration.tool_unoffered`), with what the
service says of it. So a service that changes its tools opens nothing. AgentBus
does not check that a tool does only what the package says it does.

**An integration's server on the runner's machine.** Some services run on the
machine itself, such as a browser for agents. The package's address is then
`http` on loopback. AgentBus never calls it from control:

- **The decision is the same.** Control asks the key and records the call. Then
  the runner of that turn sends it, on its own machine.
- **One address.** The agent picks a tool and its arguments, never the address.
  The runner checks that the address is its own loopback, and calls no other
  port or path. It follows no redirect and uses no proxy.
- **No token.** A service there that needs one is refused as a package. AgentBus
  sends no secret to a runner for it.
- **Any agent on that machine can call it directly,** in the box or not, past
  its key and the record: the box leaves the network open, and such a service
  asks nobody who they are. So a line on `Integration::` limits what an agent
  does through AgentBus, not what it could do. Run such a service only where
  you trust every agent of the machine with it.
- **AgentBus does not check what answers there.** Any program on that machine
  that listens on the port first gets the calls. It also writes the tools'
  descriptions if it is the first to be read, and every agent on every machine
  then sees those until you remove the integration.
- **A browser there acts as you,** in the accounts you signed it in to. AgentBus
  cannot tell what a click or a script does, so an agent that may send there can
  also delete.
- **A browser may open files of its machine.** BrowserOS shows a `file://`
  address in a new tab (checked 2026-12-25), also one the box hides from the
  agent, such as AgentBus's own folders. AgentBus does not look at the address.
  A key that forbids `send` on the integration stops this through AgentBus, and
  not a direct call.

**The service decides what the token reaches.** AgentBus copies none of its
rules: it does not limit an agent to a repository or a branch, for a push or for
a pull request. An agent acts there with the token's rights, so give it a token
that can do no more than you want.

**A service you give a token to holds that token.** So add only services you
trust with it. AgentBus hides the token where it sees it as it is, or in the
form it was sent, in the service's tool texts and its answers. It cannot
recognise a token the service hands back in a changed form, such as split or
encoded another way: a turn could then read it, and the record could hold it.
Git's answers are not read at all, as below.

Each call is recorded: who called, the tool, the repository when the call names
one, the service's status and the size of its answer. AgentBus never writes the
token there.

**An integration's git.** Git that a turn runs through an integration goes to
the service through control. (Git it runs with your own credentials does not, as
in your terminal.) Control adds the token and passes git's own bytes on, both
ways, without reading them. The turn signs in to control with its own turn
token, which never goes to the service.

- **The service decides what a push may do.** AgentBus limits no branch and
  refuses no tag, delete or forced push. At GitHub that is the repository's
  rulesets and the token's own rights. Set them before you set the token,
  and check that the token cannot bypass them. A key decides
  whether an agent may fetch (`read`) or push (`write`) at all.
- **What a turn gets:** git's own answer, as the service wrote it: the
  repository's content, and the service's messages, such as why it refused a
  branch. No header of the service reaches the turn, and a page or an error of
  the service is replaced by AgentBus's own words. A token someone committed to
  the repository is part of its content, and is not hidden.
- **What AgentBus does not check:** the answer's body is passed on unread. A
  service that wrote your token into its own git answer would hand it to the
  turn. You trust the service with the token when you add it.
- **What the record says:** who called, the repository, fetch or push, the
  service's status and the bytes each way. A push recorded with status 200 may
  still have been refused: git's own answer says so, and AgentBus does not read
  it.
- **A request already under way** when you remove the integration or change its
  token goes on to its end. New ones stop at once.

**The network.** AgentBus listens on this machine only, unless you start it with
another `-listen` address. Then the API key guards the API. The paths that lead
to vendors still answer callers on the same machine only. A machine that joins
takes no work until you approve it with the code it shows.

## What the wall holds

| | In the box | With `box: none` |
|---|---|---|
| Wall | yes | none |
| Can write | where it works (your folder, or its scratch), its own temp folder and home folders, its agent's build cache, and a few state files of the agent tools | anything you can |
| Can read | what you can, except AgentBus's own folders and other sessions' work | anything you can |
| Network, Docker, ssh-agent | open | open |

**An agent's sessions share one build cache on each machine.** What a turn leaves
there, such as a build output or a package, a later turn of the same agent may
run, in another session and on another project. No other agent reads or writes
it, and AgentBus runs nothing from it outside the box. Use separate agents for
work you want kept apart.

**An agent with `box: none` has no wall.** It runs as you. It can read and
change AgentBus's data folder, with your stored keys and tokens and the record in
it. Use it only for an agent you trust as you trust yourself. That holds in a
session with no folder too: that you named no folder does not limit what it
reaches. One place has the box all the same: a scratch asked for with `scratch`
`own` whose first agent ran in the box. Your own "!" line has no wall either,
except in such a scratch, or when your key does not allow `Box::none`.

**A session with no folder works in scratch,** a folder its runner makes. In the
box its agent writes there, and in no folder of yours.

**In every other turn the whole agent runs inside one wall:** its commands,
hooks, MCP servers and file tools. AgentBus builds it with
[srt](https://github.com/anthropics/sandbox-runtime). It refuses every write
that is not on the list above: your code anywhere else, your shell and tool
config, the shared `/tmp`, and folders on your PATH. It hides the runner's
record, its sign-in and its folder list, other sessions' scratches and homes, and
control's data folder. In it the agent tools' own permission checks and sandboxes
are off: the wall is the limit.

[Where agents work, in detail](docs/MODES_AND_AGENTS.md) says what each agent
gets.

## Known limits

These are limits to know before you rely on AgentBus. The list is not complete.
The [README](README.md#known-limits) has more, on what does not work yet. A
report that shows only what is written here is not a new vulnerability. A way to
make one of them worse is.

### Ways past the wall

- **Docker can write your folder and read AgentBus's.** Docker runs outside the
  wall. A turn can ask it to mount any folder you can reach, and write there.
  Docker is open in the box by design.
- **Programs already running on your machine do what a turn asks.** Loopback and
  Unix sockets are open, so a turn can use ssh-agent or any local service.
- **A runner you start by hand beside `agentbus server` does not hide control's
  data folder on its own.** Start it with `-hide <control's data folder>`.
  `agentbus up` does this for you.
- **On a Mac a walled turn can connect to AgentBus's `open` socket.** It cannot
  read the proof, so it gets no link.

### Limits of the wall

- **A turn gets the environment the runner started with,** but for AgentBus's
  and git's own variables. A key you exported before you ran `agentbus up` is in
  it.
- **Some writes in the folder a turn works in are refused too:** `.git/hooks`,
  `.git/config`, shell startup files, `.mcp.json` and `.claude/commands`. In a
  scratch asked for with `scratch` `own`, whose first agent runs in the box, git
  works in full. On a Mac a turn may also write one lock file of the Keychain,
  outside that folder.
- **MCP servers in the config an agent reads start with each turn,** reviews
  included. What a server does is outside AgentBus's record.
- **Antigravity's own subagents cannot be turned off.** They run inside the same
  wall. Claude Code's, Codex's and OpenCode's are off on every turn.
- **An Antigravity turn's prompt is on its command line.** Other users of the
  machine may see it in the process list while the turn runs.
- **Refused writes are recorded in full on a Mac only,** up to 20 a turn, and one
  can be missed. On Linux the record names a tool call whose output shows the
  refusal. A write refused with no such output leaves nothing in the record.
- **Agents try some writes that are refused on purpose,** such as to their
  plugins, settings and transcripts, which the same tool trusts outside the
  wall. They work without them. The record marks these `expected`.
- **On Linux an agent cannot make a new state file in your home.** The wall
  there allows only the files that exist when the turn starts.
- **On Linux with bubblewrap older than 0.8, or setuid, Docker and ssh-agent are
  closed in the box.** With them open, a command could undo the wall.
  The runner tests this when it starts. If the wall cannot hold either way, it
  runs no turn in the box.
- **On Ubuntu 24.04 and later, install AgentBus's AppArmor profile.** Without it
  the wall may not start, so turns in the box do not run. The [README](README.md#known-limits) has the command.
- **A home folder whose path holds `*`, `?`, `[` or `]` stops turns in the box.** The wall reads such a path as a pattern and refuses to start.
- **A relative path in your global Cargo config does not resolve in the wall.**
  Use an absolute one.

### Processes a turn leaves

- **A restarted runner can miss a process that an ended turn left running.** It
  finds one by the turn's tag, or by the process tree it saved. It misses a
  process with no tag it can read, if that process left the turn's tree within
  200 ms of starting, or if its parent ended while no runner ran. Such a process
  runs until it ends or you stop it.

### Files that go and files that stay

- **Archiving a session archives the sessions it opened by asking, at any depth, and
  removes their homes and scratch folders, with any work that was not pushed or
  taken out.** Nothing checks for such work first. The record stays, and your
  folder is not touched. A scratch that another open session uses stays until
  that one is archived too. Bringing a session back does not bring its files
  back.
- **Copies made before 0.7.7 stay on disk,** in `work/copies` of the runner's
  folder (`~/.local/share/agentbus-runner`, or your `AGENTBUS_RUNNER_HOME`).
  AgentBus does not show, change or remove them. The files of old changes stay
  too, in control's `blobs` folder and the runner's `state/blob-cache`. What a
  copy holds, a secret file of your project say, stays there until you delete it.
- **Removing a saved agent removes its own home,** with the files in it, from
  every machine it ran on.
- **No session is archived by itself.** Only you archive one.
- **A machine that is off removes the files when it is back.** Until then they
  stay on its disk.
- **Sessions archived and agents removed before 0.7.3 keep their files.** To
  clear such a session, bring it back and archive it again.

### Keys and revokes

- **A key that a turn makes keeps working after the turn ends.** Revoke
  it, or a key above it, or remove the agent.
- **A revoke does not stop a turn that runs.** Nothing it sends through AgentBus
  goes out any more, but it may finish, it still reads the API, and its model
  calls on a tool's own login go on from its machine. An event stream
  opened with the key does end: it sends no event recorded after the revoke, and
  closes within 15 seconds.
- **Agents do not come back when the root key is revoked.** `agentbus open`
  signs you in again below a new root key, and you make your agents again.
- **A running turn keeps the lines it started with.** A narrower key reaches the
  agent's next turn. A turn with no person watching ends
  at its time limit: 180 minutes, or the `timeout_minutes` its request named.
- **A revoke cannot take back what already left.** A model call already sent
  still gets its reply. A message already handed to a working turn may still
  reach that turn's model.
- **On another address than this machine's, AgentBus speaks plain HTTP.** Keys
  and tokens then cross the network unencrypted. Use a network you trust or a
  tunnel.
- **AgentBus checks only the credentials of a call for its own tokens.** It
  refuses a call to a vendor that carries one in a credential header or query
  parameter. It does not check other headers, the path or the body, so a token
  an agent writes into its conversation goes to the vendor. A proxy password
  from `HTTPS_PROXY` is added after the check.
- **A key from an install older than 0.6.15 has no prefix,** so that check does
  not see it.

### How keys are hidden in the record

The record is the events and the kept model calls. AgentBus hides a key in it in
two ways. The code is in [`redact/`](redact/redact.go).

**Keys it handled are hidden wherever they appear.** These are:

- credentials in a model call's headers and query, and in the reply's headers;
- secrets in a turn's environment, by the variable's name;
- stored keys, and AgentBus's own keys and tokens.

A name counts when its last word is `key`, `apikey`, `token`, `secret`,
`password`, `passwd`, `passphrase`, `authorization`, `credential`, `cookie` or
`signature`.

**Keys it never handled are hidden in error text,** by their look: the
known prefixes of common vendors, a private key block, a password in a URL, and
what follows a label such as `password:`, a flag such as `--token`, or `Bearer`.
The same holds for what an integration's tool answers. Where an answer
is JSON, a label hides to the end of the string it stands in, or the value of
the field it names, so the rest of a list stays. A string that ends with the
label, and a field's name that holds one with more after it, hide all that
follows.
Ordinary ids, hashes and blockchain addresses are left as they are.

What this does not cover:

- **Calls that go around the gateway.** The network is open, so a program an
  agent runs can call a model vendor on its own. AgentBus does not see that
  call.
- **A key AgentBus never handled stays in the conversation.** If an agent prints
  your `.env`, those values are in the record.
- **Short values.** One from the environment is not hidden when it is under 16
  characters, is only digits, or is only small letters and `.` `_` `:` `/` `-`.
  One from a credential header or query is hidden from 8 characters, and up to
  15 only where it stands as a whole word. Shorter than 8, it is hidden only
  right after its name.
- **Values over 8 KiB, or with a space in them.**
- **Other encodings.** A key in base64 or in URL escapes is not found in text.
  JSON escapes are read, also for JSON inside a JSON string, up to eight levels
  deep. A key AgentBus knows only by its look may not be found when it is
  written with escapes.
- **Forgotten values.** Each process remembers up to 1 MB of values and drops
  the oldest. It keeps AgentBus's own keys, stored keys, and the secrets of
  turns that are running. The token of a machine you have not approved yet can
  be dropped.
- **What only a runner knows.** Control does not learn a key from a runner's
  environment, so a call that reaches control another way can carry it into
  control's record.
- **Places outside the record.** A key a turn writes to a file stays there. A key you type in a prompt stays in the job
  queue. A model call relayed from a runner to control travels as the agent sent
  it.

## Report a vulnerability

Email **security@staysup.io**. Please include:

- What the problem is, and what someone could do with it.
- The steps to reproduce it, with the smallest example you can.
- The version (`agentbus version`) and the operating system.
- Any logs or output that show it, with secrets removed.

We confirm that we received your report, tell you what we find, and let you know
when a fix is out.

**In scope:**

- **Getting past the wall.** A write that is not on the wall's list, or a read
  of AgentBus's own folders or another session's work.
- **Keys and tokens.** Calling the API without one, using a revoked one, a turn
  doing what the table above says it cannot, or reading a stored key back.
- **The gateway.** AgentBus sending a login or key anywhere but to its own
  vendor.
- **Integrations.** AgentBus giving a token to a turn, or sending it to a host
  it was not set for, or a fetch or a push that goes out against the lines of
  the caller's key.
- **A key's line that does not hold.** AgentBus doing what a line on the key, or
  on one above it, refuses.
- **Joining.** A machine that takes work without your approval, or that takes
  another machine's place.
- **A secret in the record** that the rules above say is hidden.

**Not a vulnerability, and welcome as a public issue or pull request:**

- What an agent does in the folder you started it on, or through a key you left
  open.
- A token committed to a repository that reaches a turn through git.
- A push the service took that you did not want: the service's own rules and the
  token's rights decide that.
- Anything under [Known limits](#known-limits), unless you can make it worse.
