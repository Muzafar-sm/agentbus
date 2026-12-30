# Roadmap

The basic direction. Not a dated plan. Each issue sits in a milestone, so you can see what comes first.

## Done: one developer, many agents (up to 0.7.5)

- **Any agent, any model.** Claude Code, Codex, Antigravity and OpenCode, and any model through OpenRouter.
- **Agents work together.** One agent asks another, from any vendor, to answer, build or check its work.
- **Work in your folder, or away from it.** On a folder of yours, an agent's edits land there at once. With no folder it
  works in a scratch of the session's own.
- **Start with an agent and a prompt.** Archiving a session takes all it started with it.
- **Talk to a busy agent.** A message reaches it while it works.
- **See everything.** Every model call, a live map of who asked whom, and what each agent, key, session and turn cost.
- **One permission system.** Each agent has its own key, and the key's lines say what it may do, with integrations too.
- **GitHub without handing out your token.** AgentBus adds it to each call; no agent holds it.
- **Ready-made agents and integrations,** each saying what it needs.

## Now: simpler, one release at a time

- **0.7.6, tools and automations:** a tool is one action an agent can take, such as asking another agent, and you can add
  your own. An automation runs several in order: on a timer, after an event or when asked.
- **0.7.7, agents work without copies:** an agent that needs a place of its own works in an empty scratch and opens a
  pull request. This took the place of Copy and Apply, which are gone.
- **0.7.8, work runs anywhere:** agents in containers, each turn sent to a machine that has what it needs, and sessions
  that move to another machine.
- **0.7.9, folders by rule:** choose which folders each agent may read, write or not see at all.
- **0.7.10, knowledge:** any agent can search a folder of markdown notes and add to it, by your rules.

## Then

- **0.8, connections:** other services your agents work with, their credentials kept by AgentBus, never by an agent.
- **0.9, hosted control:** one shared place to run and watch agents, while the work runs on your own machines.
- **1.0, teams:** more than one person, each with their own agents, sharing the ones they choose.

## Where help is welcome

Issues labelled **wanted now** matter most this month; **good first issue** are small with a starting point in the
code; **design first** means: post a short plan in the issue before writing code.

- **Usage reports:** use AgentBus on your own work and tell us what got in the way (see CONTRIBUTING.md).
- **More model routes:** local OpenAI-compatible endpoints (Ollama, LM Studio), the OpenAI Chat Completions format.
- **More harnesses:** the Gemini CLI, Muse Code.
- **The first-run path:** clearer messages, the install script, the README.
- **Prices that stay current:** where the built-in price table drifts from a public source.
- **Testing:** the first ten minutes (UI and UX rough edges), and security holes.

Ideas and requests: open an issue.
