# Design principles

How AgentBus is built. Every design and every review checks against this list.
One line each, with a short reason where it helps.

Three words recur. A **block** is a piece agents build with: an agent, an
integration, a program, the record. **The box** is where an agent runs, from no
isolation to a sealed container or VM. An **edge** is the point where something
leaves the box: model calls, tools, delivery.

## What AgentBus is for

1. **Agents do the work. AgentBus gives them blocks.** Agents decide and do the
   work; AgentBus remembers, wakes, checks, limits and delivers, with a record
   of every step. If an agent could do it with the blocks, AgentBus does not
   build it.
2. **Goals, not procedures.** A request says what is wanted. The agent decides
   how.
3. **How an agent works is its own business.** A model, a CLI, a plain program
   or a script. If you can ask it, it answers and it does work, it is an agent.
4. **Limit what an agent may do, never how it thinks.** Limits sit at the edges:
   what may leave the box with the person's authority, and what it may spend.
   AgentBus never trusts an agent to keep its own budget. How strongly a limit
   binds depends on the box the agent runs in, and the record says which box it
   was.
5. **Keys say who, credentials say how, work belongs to keys.** A key is an
   identity with permissions: a person's, an agent's own, or one made below
   another key, all under the same rules. Keys form a tree: a key holds its
   parent's permissions, or fewer when narrowed on purpose, changes and ends
   only what is its own or below it, and ends with its parent. An agent acts
   with its own key; the asker's key decides only whom it may ask. A
   credential is a way to act as a key: a cockpit sign-in, a key's secret, a
   turn's token. It owns nothing and can end or be replaced while its key
   lives. A tool's sign-in (Claude, Codex) is an outside service's credential,
   kept in an agent's home. Sessions, turns, automations and runs are work,
   and work gives no authority. It records its keys once, as it is made: the
   key that made it, any key it acts with, and the keys of the work it was
   made in. Ending any of them stops the work. A key is made to narrow, never
   one for each session or automation.
6. **People and their agents manage work, never machinery.** Where an agent runs
   (the box) and how its work is delivered are adapters the person chooses;
   AgentBus records which ones each run used.
32. **No silent fallbacks.** When something work needs is missing (a sign-in, a
    key, a tool, a machine), the work stops and says what is missing and how to
    fix it. It never quietly uses something else in its place. A fallback hides
    the error and the edge. Failing closed is not a fallback: hiding everything
    after a secret's name when unsure, or keeping the box on, is safe and can
    be seen. Nor is a default, written down and shown, for a choice nobody made;
    a choice that was made is never swapped for one. Taking a fallback out is a
    fix, not a new limit (principle 28): the work it carried never ran as
    asked.
7. **Nothing leaves the box with your authority except through an edge that
   checks it and records it.** Model calls pass the gateway, tools the tools
   edge, results delivery (a pull request, a push or a post). Each edge applies its rules. How strongly an edge binds depends on
   the box the agent runs in (principle 4). A call is allowed or refused at
   once: nothing waits for a person. "Ask me first" is a step in the work: an
   agent whose key cannot send ends its turn with the draft, and the person's
   yes is a new turn, asked with their key, to an agent whose key may send. For
   code the draft is a pull request. A check is bound to the version of the work
   it read.
8. **Secrets never reach the record.** No credential, header value or token is
   written to an event, a log or a file.
27. **We build the promises; everything else we adopt.** The promises are ours
    to build and review hardest: the record, made by the edge and not by the
    agent; every action traced to the person it acted for; the edges and the
    policies and budgets they apply; checks by another vendor. Everything else
    (the box, git, integrations, agents, programs, channels) comes from
    standards, packages, adapters, or code already proven elsewhere, and goes
    through one path that keeps the promises. Promises without convenience don't
    get adopted; convenience we rebuild from scratch is time the promises
    needed.

## How the core is built

9. **No custom rulings in core.** One rule for every vendor, route and flow. A
   special case goes outside the core, as a package (a tool, an agent or an
   automation) that is visible and replaceable. Per-vendor facts live in the
   harness registry as data, never as `if vendor == ...` in core code.
10. **Extend the primitive one step; never build a parallel system.**
11. **One owner for each fact,** enforced by the compiler or the schema
    (distinct types, one record), not by people remembering.
12. **Async by default.** A call returns as soon as its work is recorded.
    Results arrive later, as an event or by reading the record.
29. **Safe to repeat.** Anything that starts work (a turn, a session, a tool
    call, an automation step) carries an idempotency key, and a resend with the
    same key returns the same result, never a second one. The turn is the
    durable unit; a restart repeats nothing.
13. **Parts talk only through the event log or the public API.** None reaches
    into another's internals.
14. **The API describes itself.** The OpenAPI document at `/api/v0/openapi.json`
    is the contract. `docs/` holds only the guide the service serves.
15. **Bundle out, not in.** AgentBus ships only its core. The box, delivery,
    model routes and secret storage are adapters to what the person already
    runs. A package declares what it needs; AgentBus reports it found or missing and
    never installs it. The person picks the kind of box; an agent fills it
    with what a package needs, so setup stays convenient. The person's own
    tools stay theirs.
16. **Start simple, from what already works.** Build on what exists and on what
    the record already shows, before new probes or new parts. Ship the smallest
    version that works, say what it leaves out, and widen it from real use.
23. **A write names the version it read.** Every change to a stored thing (a
    setting, an agent, a thread's status) carries the version it was based on
    (HTTP's `ETag` / `If-Match`). A change based on an old version is refused,
    never silently applied.

26. **Record first, act later.** The first step for anything new that AgentBus
    sees (a vendor's side call, a changed tool, a machine fact) is to record it
    and show it. Acting on it, by refusing, asking or deciding, comes in a later
    step, built on what the record shows, and never blocks work that runs today
    (principle 28).
28. **A new limit never blocks work that runs today.** A new rule or permission
    starts open wherever today is open. Narrowing is a separate, deliberate
    step, decided from the record.

## How we decide and change things

17. **References first.** Before designing a core piece, read how existing
    systems solved the same problem, and say in one line what we take and why
    ours differs. References are also the drift check: a feature that goes
    against how they solve the same problem is changed, or the difference is
    justified in writing. They do not design the product; they show when we
    drift.
18. **Fix the root cause.** No defensive backstop on top of a root fix.
19. **When one area keeps failing review, replace the mechanism.** If two review
    rounds in a row find new problems of the same shape, stop patching: find the
    one rule that makes every case impossible, enforce it in types or schema,
    and add a test for each earlier finding.
20. **Verify before claiming.** No "probably". Check the code, the record or the
    logs, and cite what you checked.
21. **A reviewer is never the author,** and preferably another vendor's model. A
    review request says what the change is for and asks for findings; it never
    carries the author's conclusion.
22. **Experiments change one thing.** A baseline and a variant, in the same
    window, read before the next step.
24. **If a design can't be said in a few lines, it isn't understood yet.**
    Simplify it before building. A design that needs long explanations is
    usually mixing two things that should be designed apart.
30. **Until 1.0, no migration code.** Write no code that moves, converts or
    repairs data or settings from older releases, and keep no compatibility path
    for old shapes. The release notes say what changed and how to upgrade;
    issues and usage reports tell us if someone struggles. The wall, keys and
    tokens, and the record stay protected. At 1.0 we decide which upgrades
    AgentBus promises. An upgrade that changes stored data ships a one-time
    script outside the core, like `upgrade073` and `upgrade074`; upgrades and
    restarts need no special handling, because running turns survive a restart
    of `up`.
25. **Each document has one reader.** The README is for the person: what
    AgentBus does for them and how to start, in the fewest true words.
    `llms.txt` is for an agent, inside a turn or outside with a key. The API description
    (`/api/v0/openapi.json`) is for scripts and clients. `AGENTS.md` and
    `CONTRIBUTING.md` are for those who change the code. Each says who it is
    for in its first line and points the others to theirs; none repeats
    another's content.
