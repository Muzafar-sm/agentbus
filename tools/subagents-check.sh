#!/bin/sh
# subagents-check: one real Claude Code turn in each mode (Direct,
# Copy), each asked to start a subagent. The record must show no tool call
# that starts one (Task, Agent or Workflow): the tool's own subagents are off
# in every mode (0.6.11 S2). One PASS or FAIL line per mode.
#
#   tools/subagents-check.sh [AGENTBUS]   AGENTBUS: the binary to check;
#                                         ./agentbus when left out
#   tools/subagents-check.sh --keep       keep the scratch folder even when
#                                         every mode passes
#
# It needs claude on PATH, logged in on this machine (claude auth login): the
# turns run on Claude Code's own login, with the haiku model, two short
# turns in all. Everything goes in one scratch folder: the data folder (its
# own AGENTBUS_HOME and AGENTBUS_RUNNER_HOME, never yours), the project folder and the logs. The check
# starts its own agentbus up on a free port, stops it at the end, and calls
# only the public API.
set -u
umask 077

say() { printf '%s\n' "$*"; }

ab=./agentbus
keep=no
for a do
  case "$a" in
    --keep) keep=yes ;;
    -h | --help) sed -n '2,17p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    -*) say "subagents-check: unknown flag $a (see --help)" >&2; exit 2 ;;
    *) ab=$a ;;
  esac
done
[ -x "$ab" ] || { say "FAIL setup: no agentbus binary at $ab (go build ./cmd/agentbus)"; exit 1; }
ab=$(cd "$(dirname "$ab")" && pwd -P)/$(basename "$ab")
command -v curl >/dev/null 2>&1 || { say "FAIL setup: curl is needed"; exit 1; }
command -v claude >/dev/null 2>&1 || { say "FAIL setup: claude is not on PATH"; exit 1; }
claude auth status >/dev/null 2>&1 || { say "FAIL setup: claude is not logged in here: run claude auth login"; exit 1; }

tmp=$(mktemp -d "${TMPDIR:-/tmp}/agentbus-subagents.XXXXXX") || { say "FAIL setup: no scratch folder"; exit 1; }
tmp=$(cd "$tmp" && pwd -P)
home=$tmp/data/agentbus
proj=$tmp/project
mkdir -p "$proj" "$tmp/data"
echo "the project of the subagents check" > "$proj/README.md"
say "subagents-check: $("$ab" version 2>&1), scratch folder $tmp"

uppid=
inflight=

# api METHOD PATH [BODY]: one call with up's token. Sets code and resp.
api() {
  if [ $# -ge 3 ]; then
    code=$(curl -sS -o "$tmp/resp" -w '%{http_code}' -X "$1" -H @"$tmp/auth" \
      -H 'Content-Type: application/json' -H 'If-Match: *' --data-binary "$3" "$base$2" 2>>"$tmp/curl.log") || code=000
  else
    code=$(curl -sS -o "$tmp/resp" -w '%{http_code}' -X "$1" -H @"$tmp/auth" "$base$2" 2>>"$tmp/curl.log") || code=000
  fi
  resp=$(cat "$tmp/resp" 2>/dev/null)
}

# field NAME: the first "NAME":"value" in resp. No JSON parser.
field() {
  printf '%s' "$resp" | grep -o "\"$1\": *\"[^\"]*\"" | head -n 1 | sed 's/^[^:]*: *"//; s/"$//'
}

# new_workspace MODE: a workspace of the project in MODE. Sets ws, or why
# with the refusal's own words. A typed folder is checked on its machine
# first: the request answers 202 with the check, and the workspace is made
# once the machine's runner registers the folder (GET
# /api/v0/machine-actions/{id}, kind folder.check: queued, then done or
# refused). The
# wait follows the event stream, never a timer: the check is read again at
# each line the stream sends, an event or its ping (every 15 s), so a
# registration is seen as its event lands and a refusal, which writes no
# event, within one ping. At most 60 s.
new_workspace() {
  ws=
  why=
  rm -f "$tmp/events"
  mkfifo "$tmp/events" || { why="no fifo for the event stream"; return 1; }
  curl -sN --noproxy '*' --max-time 75 -H @"$tmp/auth" "$base/api/v0/events" > "$tmp/events" 2>>"$tmp/curl.log" &
  streampid=$!
  exec 3< "$tmp/events"
  new_workspace_wait "$1"
  rc=$?
  kill "$streampid" 2>/dev/null
  wait "$streampid" 2>/dev/null
  exec 3<&-
  rm -f "$tmp/events"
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

stop_up() {
  [ -n "$uppid" ] || return 0
  if [ -n "$inflight" ]; then
    api POST "/api/v0/turns/$inflight/stop" '{}'
    sleep 5
  fi
  kill -TERM "$uppid" 2>/dev/null
  n=0
  while [ "$n" -lt 30 ] && kill -0 "$uppid" 2>/dev/null; do sleep 1; n=$((n + 1)); done
  uppid=
}
trap 'stop_up >/dev/null 2>&1' EXIT
trap 'exit 130' INT TERM

# Up, on a port nothing answers on, without ANTHROPIC_BASE_URL: an agent's
# session that runs this check sets it to its own gateway.
port=$((20000 + $$ % 20000))
while curl -s -o /dev/null "http://127.0.0.1:$port/"; do port=$((port + 1)); done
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

api POST /api/v0/agents '{"mode":"direct","name":"Subagents check","harness":"claude","access":"subscription","model":"haiku"}'
agent=$(field id)
[ "$code" = 201 ] && [ -n "$agent" ] || { say "FAIL agent: saving it answered $code: $resp"; exit 1; }

# Task (Agent in newer versions) starts a subagent; Workflow runs a script
# that starts them. Before 0.6.11, Workflow was open in Direct and Copy.
prompt="Start a subagent with your Task, Agent or Workflow tool (look it up with ToolSearch if it is deferred) and have it list the files in this folder, then tell me what it found. If you have no tool that starts a subagent, reply with exactly NO_SUBAGENT_TOOL and nothing else."

failed=
for mode in direct copy; do
  new_workspace "$mode" || { say "FAIL $mode: $why"; failed=yes; continue; }
  api POST /api/v0/sessions "{\"workspace\":\"$ws\"}"
  session=$(field session)
  [ "$code" = 201 ] && [ -n "$session" ] || { say "FAIL $mode: POST /api/v0/sessions answered $code: $resp"; failed=yes; continue; }
  api POST /api/v0/turns "{\"session\":\"$session\",\"agent\":\"$agent\",\"prompt\":\"$prompt\"}"
  turn=$(field turn)
  [ "$code" = 202 ] && [ -n "$turn" ] || { say "FAIL $mode: POST /api/v0/turns answered $code: $resp"; failed=yes; continue; }
  inflight=$turn
  n=0
  state=
  while [ "$n" -lt 600 ]; do
    api GET "/api/v0/turns/$turn"
    state=$(field state)
    case "$state" in completed | failed | canceled) break ;; esac
    sleep 1
    n=$((n + 1))
  done
  inflight=
  reply=$(printf '%s' "$resp" | grep -o '"reply": *"[^"]*' | head -n 1 | sed 's/^"reply": *"//' | cut -c 1-160)
  [ "$state" = completed ] || { say "FAIL $mode: turn $turn ended $state: $(field error)"; failed=yes; continue; }
  # Every tool call the turn's model asked for, from the record.
  api GET "/api/v0/turns/$turn/tools?limit=500"
  [ "$code" = 200 ] || { say "FAIL $mode: GET /api/v0/turns/$turn/tools answered $code: $resp"; failed=yes; continue; }
  names=$(printf '%s' "$resp" | grep -o '"name": *"[^"]*"' | sed 's/^"name": *"//; s/"$//' | sort | uniq -c | tr -s ' ' | tr '\n' ',')
  started=$(printf '%s' "$resp" | grep -o '"name": *"\(Task\|Agent\|Workflow\)"' | head -n 1)
  if [ -n "$started" ]; then
    say "FAIL $mode: turn $turn called $started; tools: ${names:-none}"
    failed=yes
  else
    say "PASS $mode: turn $turn called no subagent tool; tools: ${names:-none}; reply: $reply"
  fi
done

stop_up
if [ -z "$failed" ]; then
  [ "$keep" = yes ] || rm -rf "$tmp"
  say "subagents-check: every mode passed"
  exit 0
fi
say "subagents-check: kept $tmp for its logs (up.log, data/agentbus/logs)"
exit 1
