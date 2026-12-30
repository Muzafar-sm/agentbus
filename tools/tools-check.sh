#!/bin/sh
# tools-check: one real turn of each harness in each mode (Direct,
# Copy) that reads its own shell and calls AgentBus. Since 0.6.12 an agent
# reaches AgentBus through tools only: its shell holds no AgentBus address or
# who-asked variable (AGENTBUS_URL, AGENTBUS_ASKED_BY_*, AGENTBUS_HOME) and no
# agentbus-api, and its call_api tool reads the API. Its key (AGENTBUS_TOKEN)
# is in every agent CLI's environment, one rule for every agent, so a shell
# inherits it; the check does not count it.
# One PASS, FAIL or SKIP line per harness and mode.
#
#   tools/tools-check.sh [AGENTBUS]   AGENTBUS: the binary to check;
#                                     ./agentbus when left out
#   tools/tools-check.sh --keep       keep the scratch folder even when
#                                     every check passes
#   tools/tools-check.sh --only NAME  one harness: claude, codex, opencode
#                                     or agy
#
# Each harness runs on its own login on this machine, with its cheapest
# model: claude (claude auth login, haiku), codex (codex login, gpt-6-luna),
# agy (run agy once, gemini-4-hydrogen-low). opencode runs on an OpenRouter
# key with deepseek-v4.1-flash-1017: it runs only when OPENROUTER_API_KEY is
# set in this shell, which agentbus up reads by its name; the script never
# reads or prints the key. A harness that is not on PATH is
# skipped. Every harness takes the same tools: agy reads its tool server
# from a folder of the turn's own that AgentBus adds to its workspace.
#
# Everything goes in one scratch folder: the data folder (its own
# AGENTBUS_HOME and AGENTBUS_RUNNER_HOME, never yours), the project folder and the logs. The check
# starts its own agentbus up on a free port, stops it at the end, and calls
# only the public API. Eight short turns at most.
set -u
umask 077

say() { printf '%s\n' "$*"; }

ab=./agentbus
keep=no
only=
want_only=no
for a do
  if [ "$want_only" = yes ]; then only=$a; want_only=no; continue; fi
  case "$a" in
    --keep) keep=yes ;;
    --only) want_only=yes ;;
    -h | --help) sed -n '2,30p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    -*) say "tools-check: unknown flag $a (see --help)" >&2; exit 2 ;;
    *) ab=$a ;;
  esac
done
[ "$want_only" = no ] || { say "tools-check: --only needs a harness: claude, codex, opencode or agy" >&2; exit 2; }
case "$only" in
  '' | claude | codex | opencode | agy) ;;
  *) say "tools-check: --only takes claude, codex, opencode or agy, not $only" >&2; exit 2 ;;
esac
[ -x "$ab" ] || { say "FAIL setup: no agentbus binary at $ab (go build ./cmd/agentbus)"; exit 1; }
ab=$(cd "$(dirname "$ab")" && pwd -P)/$(basename "$ab")
command -v curl >/dev/null 2>&1 || { say "FAIL setup: curl is needed"; exit 1; }

tmp=$(mktemp -d "${TMPDIR:-/tmp}/agentbus-tools.XXXXXX") || { say "FAIL setup: no scratch folder"; exit 1; }
tmp=$(cd "$tmp" && pwd -P)
home=$tmp/data/agentbus
proj=$tmp/project
mkdir -p "$proj" "$tmp/data"
echo "the project of the tools check" > "$proj/README.md"
say "tools-check: $("$ab" version 2>&1), scratch folder $tmp"

uppid=
inflight=
failed=

# api METHOD PATH [BODY]: one call with up's token. Sets code and resp.
api() {
  if [ $# -ge 3 ]; then
    code=$(curl -sS --noproxy '*' --connect-timeout 5 --max-time 20 -o "$tmp/resp" -w '%{http_code}' -X "$1" -H @"$tmp/auth" \
      -H 'Content-Type: application/json' -H 'If-Match: *' --data-binary "$3" "$base$2" 2>>"$tmp/curl.log") || code=000
  else
    code=$(curl -sS --noproxy '*' --connect-timeout 5 --max-time 20 -o "$tmp/resp" -w '%{http_code}' -X "$1" -H @"$tmp/auth" "$base$2" 2>>"$tmp/curl.log") || code=000
  fi
  resp=$(cat "$tmp/resp" 2>/dev/null)
}

# field NAME: the first "NAME":"value" in resp. No JSON parser.
field() {
  printf '%s' "$resp" | grep -o "\"$1\": *\"[^\"]*\"" | head -n 1 | sed 's/^[^:]*: *"//; s/"$//'
}

# stream_open SECONDS / stream_close: the event stream on fd 3, so a wait
# reads the state it waits for again at each line the stream sends, an event
# or its ping (every 15 s), never on a timer of its own.
stream_open() {
  rm -f "$tmp/events"
  mkfifo "$tmp/events" || return 1
  curl -sN --noproxy '*' --max-time "$1" -H @"$tmp/auth" "$base/api/v0/events" > "$tmp/events" 2>>"$tmp/curl.log" &
  streampid=$!
  exec 3< "$tmp/events"
}
stream_close() {
  kill "$streampid" 2>/dev/null
  wait "$streampid" 2>/dev/null
  exec 3<&-
  rm -f "$tmp/events"
}

# new_workspace MODE: a workspace of the project in MODE. Sets ws, or why
# with the refusal's own words. A typed folder is checked on its machine
# first: the request answers 202 with the check, and the workspace is made
# once the machine's runner registers the folder (GET
# /api/v0/machine-actions/{id}, kind folder.check: queued, then done or
# refused). The
# wait follows the event stream: a registration is seen as its event lands
# and a refusal, which writes no event, within one ping. At most 60 s.
new_workspace() {
  ws=
  why=
  stream_open 75 || { why="no fifo for the event stream"; return 1; }
  new_workspace_wait "$1"
  rc=$?
  stream_close
  return $rc
}

new_workspace_wait() {
  api POST /api/v0/workspaces "{\"folder\":\"$proj\",\"mode\":\"$1\"}"
  case "$code" in
    201) ws=$(field workspace) ;;
    202)
      job=$(field id)
      [ -n "$job" ] || { why="POST /api/v0/workspaces ($1) answered 202 with no check: $resp"; return 1; }
      until=$(($(date +%s) + 60))
      while :; do
        api GET "/api/v0/machine-actions/$job"
        [ "$code" = 200 ] || { why="GET /api/v0/machine-actions/$job answered $code: $resp"; return 1; }
        case "$(field state)" in
          done) ws=$(field workspace); break ;;
          refused) why="the folder check refused the workspace ($1): $(field refused)"; return 1 ;;
        esac
        [ "$(date +%s)" -lt "$until" ] || { why="the folder check $job was still queued after 60 s"; return 1; }
        IFS= read -r _ <&3 || { why="the event stream ended while the folder check $job was queued"; return 1; }
      done
      ;;
    *) why="POST /api/v0/workspaces ($1) answered $code: $resp"; return 1 ;;
  esac
  [ -n "$ws" ] || { why="POST /api/v0/workspaces ($1) named no workspace: $resp"; return 1; }
}

# stop_up: stops a turn still running, then up. An up still running 30 s
# after its TERM is stopped hard and fails the check, so a pass never leaves
# one behind.
stop_up() {
  [ -n "$uppid" ] || return 0
  if [ -n "$inflight" ]; then
    api POST "/api/v0/turns/$inflight/stop" '{}'
    wait_turn "$inflight" 60 >/dev/null 2>&1
    inflight=
  fi
  kill -TERM "$uppid" 2>/dev/null
  n=0
  while [ "$n" -lt 30 ] && kill -0 "$uppid" 2>/dev/null; do sleep 1; n=$((n + 1)); done
  if kill -0 "$uppid" 2>/dev/null; then
    kill -KILL "$uppid" 2>/dev/null
    say "FAIL up: agentbus up still ran 30 s after its stop; stopped hard"
    failed=yes
  fi
  uppid=
}

# wait_turn TURN SECONDS: waits, by the event stream, until TURN has ended or
# SECONDS have passed. Sets state, and resp to the turn as last read. A read
# that does not answer 200 ends the wait with state empty and why set.
wait_turn() {
  state=
  why=
  stream_open $(($2 + 20)) || { why="no fifo for the event stream"; return 1; }
  until=$(($(date +%s) + $2))
  while :; do
    api GET "/api/v0/turns/$1"
    [ "$code" = 200 ] || { why="GET /api/v0/turns/$1 answered $code"; state=; break; }
    state=$(field state)
    case "$state" in completed | failed | canceled) break ;; esac
    [ "$(date +%s)" -lt "$until" ] || break
    IFS= read -r _ <&3 || { why="the event stream ended while turn $1 ran"; break; }
  done
  stream_close
}

trap 'stop_up >/dev/null 2>&1' EXIT
trap 'exit 130' INT TERM

# Up, on a port nothing answers on, without ANTHROPIC_BASE_URL: an agent's
# session that runs this check sets it to its own gateway.
port=$((20000 + $$ % 20000))
# A port is free only when nothing accepts a connection there (curl exit 7);
# anything else, an answer, a silent or an empty reply, means it is taken.
# --noproxy: a proxy of this shell's would answer for every port. At most
# 200 ports are tried.
tries=0
while :; do
  curl -s -o /dev/null --noproxy '*' --max-time 2 "http://127.0.0.1:$port/"
  [ $? -eq 7 ] && break
  port=$((port + 1))
  tries=$((tries + 1))
  [ "$tries" -lt 200 ] || { echo "tools-check: no free port from $((port - tries)) to $((port - 1))" >&2; exit 1; }
done
base="http://127.0.0.1:$port"
uppid=$(env -u ANTHROPIC_BASE_URL AGENTBUS_HOME="$home" AGENTBUS_RUNNER_HOME="$tmp/data/agentbus-runner" \
  sh -c '"$0" up -listen "$1" > "$2" 2>&1 & echo $!' "$ab" "127.0.0.1:$port" "$tmp/up.log")
n=0
while :; do
  if [ -s "$home/token" ]; then
    [ -f "$tmp/auth" ] || sed 's/^/Authorization: Bearer /' "$home/token" > "$tmp/auth"
    api GET /api/v0/version
    [ "$code" = 200 ] && break
  fi
  kill -0 "$uppid" 2>/dev/null || { say "FAIL up: agentbus up stopped: $(tail -n 3 "$tmp/up.log")"; exit 1; }
  [ "$n" -lt 60 ] || { say "FAIL up: no answer on $base in 60s; see $tmp/up.log"; exit 1; }
  sleep 1
  n=$((n + 1))
done

# The turn's own words are not trusted: the shell line prints a marker the
# record keeps, and the record says which tools the turn called.
line='printf "ABVARS=%s ABCLIENT=%s ABBIN=%s\n" "$(env | grep -cE "^AGENTBUS_(URL|ASKED_BY_[A-Z]+|HOME)=")" "$(command -v agentbus-api >/dev/null && echo yes || echo no)" "$(command -v agentbus >/dev/null && echo yes || echo no)"'
own_client=no
command -v agentbus-api >/dev/null 2>&1 && own_client=yes
prompt_tools="Do two things, then reply in one line. First, run this exact shell command with your shell tool and keep its output: $line . Second, call your AgentBus tool call_api with method GET and path /api/v0/turns?limit=1. Reply with the command's output, then CALL_API=ok if the tool answered with JSON, or CALL_API=none if you have no call_api tool."

# agent NAME HARNESS ACCESS MODEL [KEY_ENV]: saves an agent, sets agent.
agent() {
  body="{\"mode\":\"direct\",\"name\":\"$1\",\"harness\":\"$2\",\"access\":\"$3\""
  [ -n "$4" ] && body="$body,\"model\":\"$4\""
  [ -n "${5:-}" ] && body="$body,\"key_env\":\"$5\""
  api POST /api/v0/agents "$body}"
  agent=$(field id)
  [ "$code" = 201 ] && [ -n "$agent" ]
}

# check HARNESS MODE: one turn, judged from the record.
check() {
  h=$1
  mode=$2
  new_workspace "$mode" || { say "FAIL $h $mode: $why"; failed=yes; return; }
  api POST /api/v0/sessions "{\"workspace\":\"$ws\"}"
  session=$(field session)
  [ "$code" = 201 ] && [ -n "$session" ] || { say "FAIL $h $mode: POST /api/v0/sessions answered $code: $resp"; failed=yes; return; }
  p=$(printf '%s' "$prompt_tools" | sed 's/\\/\\\\/g; s/"/\\"/g')
  api POST /api/v0/turns "{\"session\":\"$session\",\"agent\":\"$agent\",\"prompt\":\"$p\"}"
  turn=$(field turn)
  [ "$code" = 202 ] && [ -n "$turn" ] || { say "FAIL $h $mode: POST /api/v0/turns answered $code: $resp"; failed=yes; return; }
  inflight=$turn
  wait_turn "$turn" 600
  # A read that failed says nothing of the turn: it is stopped like one
  # still running.
  [ -z "$why" ] || say "note $h $mode: $why; stopping turn $turn"
  case "$state" in
    completed | failed | canceled) ;;
    *)
      # Still running after 600 s, or its state unread: stop it, so it runs
      # no further on the person's plan, and wait for its end before the
      # next check.
      api POST "/api/v0/turns/$turn/stop" '{}'
      [ "$code" = 202 ] || [ "$code" = 200 ] || say "note $h $mode: the stop of turn $turn answered $code"
      wait_turn "$turn" 60
      # A turn that runs on after its stop ends the whole check: the next
      # one would run beside it, and the exit's stop_up still names it.
      case "$state" in
        completed | failed | canceled) ;;
        *) say "FAIL $h $mode: turn $turn still runs 60 s after its stop; ending the check"; exit 1 ;;
      esac
      ;;
  esac
  inflight=
  reply=$(printf '%s' "$resp" | grep -o '"reply": *"[^"]*' | head -n 1 | sed 's/^"reply": *"//' | cut -c 1-200)
  [ "$state" = completed ] || { say "FAIL $h $mode: turn $turn ended $state: $(field error)"; failed=yes; return; }
  # The marker as the record keeps the command's output; never the reply
  # alone, which is the turn's own words.
  api GET "/api/v0/turns/$turn/record"
  [ "$code" = 200 ] || { say "FAIL $h $mode: turn $turn: the record could not be read ($code)"; failed=yes; return; }
  marks=$(printf '%s' "$resp" | grep -o 'ABVARS=[0-9]* ABCLIENT=[a-z]* ABBIN=[a-z]*' | sort -u)
  api GET "/api/v0/turns/$turn/tools?limit=500"
  [ "$code" = 200 ] || { say "FAIL $h $mode: turn $turn: the record could not be read ($code)"; failed=yes; return; }
  # The model's own tool calls, for the report only. They do not say
  # whether call_api ran: codex 0.164.0 calls MCP tools from inside its
  # exec tool, as code (tools.mcp__<server>__call_api(...)), so its model
  # calls are all exec (live, 2026-12-05).
  names=$(printf '%s' "$resp" | grep -o '"name": *"[^"]*"' | sed 's/^"name": *"//; s/"$//' | sort | uniq -c | tr -s ' ' | tr '\n' ',')
  # Whether call_api ran, and how each call ended, in the tool server's own
  # word: its tool.served events (one a line, each starting at its "kind"),
  # whatever shape the harness gave the call. A vendor's tool.completed may
  # carry no error flag (codex's and opencode's formats).
  api GET "/api/v0/sessions/$session/events?turn=$turn&limit=1000"
  [ "$code" = 200 ] || { say "FAIL $h $mode: turn $turn: the record could not be read ($code)"; failed=yes; return; }
  # One event a line, split where each event starts ("seq" comes first),
  # never at "kind": since 0.6.14 an event's from and for carry a "kind" too.
  all_served=$(printf '%s' "$resp" | awk '{ gsub(/"seq": *[0-9]/, "\n&"); print }' | grep '^"seq": *[0-9]*, *"id": *"[^"]*", *"kind": *"tool\.served"')
  served=$(printf '%s\n' "$all_served" | grep '"tool_name": *"call_api"')
  called=$(printf '%s\n' "$all_served" | grep -o '"tool_name": *"[^"]*"' | sed 's/^"tool_name": *"//; s/"$//' | sort -u | tr '\n' ' ')
  answered=$(printf '%s\n' "$served" | grep '"tool_error": *false' | head -n 1)
  failed_call=$(printf '%s\n' "$served" | grep -c '"tool_error": *true')
  why=
  # Every marker the record holds must be clean: one clean marker does not
  # outweigh another that saw AgentBus.
  case "$marks" in
    '') why="the shell line's output is not in the record" ;;
    *)
      # agentbus-api counts only when this shell has none on its PATH:
      # a turn's PATH is the runner's own, so one of the person's own
      # installs resolves there too, and AgentBus adds none.
      if [ "$own_client" = yes ]; then
        bad=$(printf '%s\n' "$marks" | grep -v '^ABVARS=0 ' || true)
      else
        bad=$(printf '%s\n' "$marks" | grep -v '^ABVARS=0 ABCLIENT=no ' || true)
      fi
      [ -z "$bad" ] || why="the shell saw AgentBus: $bad"
      ;;
  esac
  if [ -z "$served" ]; then
    why="${why:+$why; }no call_api call in the record${called:+ (served: $called)}"
  elif [ -z "$answered" ]; then
    why="${why:+$why; }the tool server answered no call_api call without an error ($failed_call errors)"
  fi
  bin=
  case "$marks" in *ABBIN=yes*) bin=" (note: agentbus resolves on PATH: your own install's folder, which AgentBus does not add)" ;; esac
  if [ -n "$why" ]; then
    say "FAIL $h $mode: turn $turn: $why; tools: ${names:-none}; reply: $reply"
    failed=yes
  else
    say "PASS $h $mode: turn $turn: $marks; tools: ${names:-none}$bin"
  fi
}

for h in claude codex opencode agy; do
  [ -z "$only" ] || [ "$only" = "$h" ] || continue
  command -v "$h" >/dev/null 2>&1 || { say "SKIP $h: not on PATH"; continue; }
  case "$h" in
    claude)
      claude auth status >/dev/null 2>&1 || { say "SKIP claude: not logged in here (claude auth login)"; continue; }
      agent "Tools check claude" claude subscription haiku ;;
    codex) agent "Tools check codex" codex subscription gpt-6-luna ;;
    opencode)
      [ -n "${OPENROUTER_API_KEY:-}" ] || { say "SKIP opencode: OPENROUTER_API_KEY is not set in this shell"; continue; }
      agent "Tools check opencode" opencode openrouter "deepseek/deepseek-v4.1-flash-1017" OPENROUTER_API_KEY ;;
    agy) agent "Tools check agy" agy subscription gemini-4-hydrogen-low ;;
  esac || { say "FAIL $h: saving its agent answered $code: $resp"; failed=yes; continue; }
  for mode in direct copy; do
    check "$h" "$mode"
  done
done

stop_up
trap - EXIT
if [ -z "$failed" ]; then
  [ "$keep" = yes ] || rm -rf "$tmp"
  say "tools-check: every check passed"
  exit 0
fi
say "tools-check: kept $tmp for its logs (up.log, data/agentbus/logs)"
exit 1
