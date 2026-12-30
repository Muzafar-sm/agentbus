// AgentBus's wall launcher: runs one command inside an srt wall, by srt's
// library, with the settings AgentBus wrote for it.
//
//   node launch.mjs <srt's dist/index.js> <settings.json> <starter> [--in <folder>] -- <command> [args...]
//
// The starter is the agentbus binary: inside the wall, run as
// `<starter> wall-start <command> [args...]`, it becomes the command by a
// plain execve (package wall, Start). With --in, for a boxed scratch, it is
// run as `<starter> wall-start --in <folder> <command> [args...]`: the
// launcher was started in the wall's own folder, so srt anchors its guard of
// git's names (.git/hooks, .git/config) there, where nothing is written, and
// the starter changes into the folder before it becomes the command (package
// wall, Spec.Lift). The launcher itself never changes folder: srt reads its
// start folder as the process's own.
//
// Why not `srt --settings`: srt 0.0.83's CLI refuses a settings file without
// network.allowedDomains and network.deniedDomains, and any allowedDomains
// list, an empty one too, sends every connection through srt's filtering
// proxy. Copy's network is open, which only the library gives: with no
// allowedDomains, SandboxManager.wrapWithSandbox sets no network rule and no
// proxy (sandbox-manager.ts, hasNetworkConfig). Claude Code does the same in
// its unfiltered mode: it passes allowedDomains undefined to the library.
//
// The command's output never passes through this process. The runner's own
// stdout and stderr go to the starter as two more descriptors (3 and 4),
// and the starter puts them on 1 and 2 just before it becomes the command
// (package wall, Start). Until then the wall's stdout and stderr go nowhere:
// what sandbox-exec, bwrap and the wall's shell print as they start can
// name paths, and the runner records what it reads. So the command writes
// straight to the runner, however much and however slowly it is read, and
// nothing of the wall's own start-up can reach it. (Forwarding the output
// through this process lost its end when the reader was slow: found in
// review 2026-11-29, t_f7f7177fbdaec80a, after two rounds of findings in
// what the forwarding held back.)
//
// On macOS the wall's refused writes are kept: the launcher reads the
// kernel's deny lines of this wall from the system log, by its own `log
// stream` with srt's own predicate (the session suffix srt puts at the end
// of every deny message of this process's walls, so no other wall's), and
// appends each write denial, as srt's one-line text, to the file "refused"
// beside the settings, at most refusedMax lines. It reads every line: srt
// 0.0.83's own monitor takes one deny line from each chunk the log hands
// over, so denials that arrive together kept only the first: GitHub's
// macOS machines kept 7 of 17 (CI, 2026-12-16). A log stream sees only what
// happens after it is reading, and its lines come a moment after the write,
// and srt's monitor was waited for at most 3 seconds, so a lone /tmp write
// could be lost too (CI, 2026-12-16). So the launcher makes refused writes
// of its own (canaries, in the wall's own folder, which the wall never lets
// be written) before the command and after it, and waits for the log to
// show one: from the first, the stream is reading; at the second,
// everything the command did before it has been read. A canary
// written before the stream reads is never shown, so it is written again,
// under a new name, until one is shown, the stream ends, or it was written
// canaryTries times. The command runs either way. Unless the log showed the
// start canary and then the end one, and kept every write denial it showed,
// the file is marked as maybe incomplete ({"incomplete":true} first, and no
// {"complete":true} last), which the runner records: a refusal missed is
// said, never silent. The canaries' lines are not kept, and only
// write denials count toward refusedMax (the runner reads nothing else). The
// runner reads the file once the command has ended (package wall, Refusals)
// and records each. The command never sees it: the file is in the wall's
// own folder, which the wall does not let it write or read. On Linux
// nothing is kept: srt's Linux monitor needs Unix sockets closed, which Copy
// keeps open. The gap is accepted (2026-12-07): the write is still refused,
// and no weaker signal (a tool's error text) stands in for the record.
//
// A failure is one fixed line on stderr and a failed exit, so the turn ends
// failed, and the command never runs without the wall. The line never
// quotes an error: Node's own messages name paths (found in review
// 2026-11-28). The starter says on a descriptor of its own (5) that it has
// the output, and from then on what is said is its or the command's.
//
// Nothing else this process writes goes anywhere: not its own words, not
// srt's library's (its debug lines name socket and profile paths), not a
// warning of Node's. process.stdout and process.stderr are replaced before
// anything reads them: Node.js opens the real ones without blocking, on the
// description the command writes through too, and a command then loses
// what it writes faster than the runner reads. SRT_DEBUG, which turns srt's
// debug lines on, is taken out of the environment (found in review
// 2026-11-28, t_5126b3e984148cd2).
import { appendFileSync, readFileSync, realpathSync, writeSync } from 'node:fs'
import { spawn } from 'node:child_process'
import { constants } from 'node:os'
import { dirname, join } from 'node:path'
import { Writable } from 'node:stream'
import { pathToFileURL } from 'node:url'

for (const name of ['stdout', 'stderr']) {
  const nowhere = new Writable({ write: (chunk, encoding, done) => done() })
  Object.defineProperty(process, name, { value: nowhere, configurable: true, enumerable: true })
}
const say = line => {
  try {
    writeSync(2, line + '\n')
  } catch {}
}
delete process.env.SRT_DEBUG
const notStarted = 'agentbus wall: srt could not start the wall'
// refusedMax bounds the refused writes kept per command. A canary not yet
// shown is written again after canaryAgain milliseconds, doubling up to 20
// times that, at most canaryTries times a phase (about 17 seconds in all):
// a log that never shows one never holds a turn. AGENTBUS_TEST_CANARY_MS
// sets canaryAgain for a test that runs the launcher itself; a turn's own
// variables never reach the launcher under their own names (wall.Environ).
const refusedMax = 1000
const canaryAgain = Number.parseInt(process.env.AGENTBUS_TEST_CANARY_MS, 10) > 0 ? Number.parseInt(process.env.AGENTBUS_TEST_CANARY_MS, 10) : 100
const canaryTries = 12
// incompleteMark is the refused file's first line: the launcher may have
// missed refused writes. completeMark, its last, says it did not. A file
// with the first and not the last is incomplete (package wall, Refusals).
const incompleteMark = JSON.stringify({ incomplete: true })
const completeMark = JSON.stringify({ complete: true })
// writeDeny is srt's text of one kernel deny of a write, as the runner reads
// it (package wall, denyLine): "process(pid) deny(n) file-write-... path".
const writeDeny = /^.+?\(\d+\) deny\(\d+\) file-write[a-z-]* \//
const noCommand = 'agentbus wall: the command could not start in the wall'
for (const event of ['uncaughtException', 'unhandledRejection']) {
  process.on(event, () => {
    say(notStarted)
    process.exit(1)
  })
}

const [lib, settings, starter, ...rest] = process.argv.slice(2)
// --in <folder>: the folder the starter changes into (package wall, InArg).
const into = rest[0] === '--in' ? ['--in', rest[1]] : []
const [dashes, ...argv] = rest.slice(into.length)
if (!lib || !settings || !starter || (into.length > 0 && !into[1]) || dashes !== '--' || argv.length === 0) {
  say('agentbus wall: usage: launch.mjs <srt index.js> <settings.json> <starter> [--in <folder>] -- <command> [args...]')
  process.exit(1)
}

// One POSIX single-quoted word each: srt runs the line with a shell.
const quote = s => "'" + s.replaceAll("'", "'\\''") + "'"

let child
let stopping = null
for (const sig of ['SIGTERM', 'SIGINT', 'SIGHUP']) {
  process.on(sig, () => {
    stopping = sig
    // Once the command has ended the launcher may still wait for its end
    // canary: a signal then ends the launcher itself.
    if (child && child.exitCode === null && child.signalCode === null) child.kill(sig)
    else process.exit(128 + constants.signals[sig])
  })
}

try {
  const { SandboxManager } = await import(pathToFileURL(lib).href)
  const config = JSON.parse(readFileSync(settings, 'utf8'))
  await SandboxManager.initialize(config, undefined, false)
  let refused = null
  let watching = false
  let complete = () => {}
  if (process.platform === 'darwin') {
    // The kernel names the real path, so the canaries are named by it.
    const own = realpathSync(dirname(settings))
    const file = join(own, 'refused')
    // The file says it may be incomplete before anything else, and that it
    // is complete only once the log showed the start canary and then the end
    // one, and every write denial it showed was kept. So however the
    // launcher ends (a log stream that ended or never showed a canary, an
    // srt with no session suffix, the limit, a write that failed, a signal,
    // even SIGKILL), what is not complete says so (found in review
    // 2026-12-16, t_8e411715ead6b590).
    // A file that cannot be written says nothing, and the turn runs.
    try {
      appendFileSync(file, incompleteMark + '\n', { mode: 0o600 })
    } catch {}
    complete = () => {
      if (refused.lost()) return
      try {
        appendFileSync(file, completeMark + '\n', { mode: 0o600 })
      } catch {}
    }
    refused = await keepRefused(SandboxManager, file, join(own, 'canary'))
    // The command runs whether or not the start canary was shown.
    if (refused) watching = await refused.canary('start')
  }
  // Inside the wall the shell starts the starter, which becomes the
  // command. Descriptors: 0 as it is; 1 and 2 nowhere; 3 and 4 this
  // process's own stdout and stderr; 5 a pipe the starter writes one byte to
  // when it has put 3 and 4 on 1 and 2.
  const inner = 'exec ' + [starter, 'wall-start', ...into, ...argv].map(quote).join(' ')
  const line = await SandboxManager.wrapWithSandbox(inner)
  if (stopping) process.exit(128 + constants.signals[stopping])
  child = spawn(line, { shell: true, stdio: ['inherit', 'ignore', 'ignore', 1, 2, 'pipe'] })
  let started = false
  const status = child.stdio[5]
  status.on('data', () => {
    started = true
  })
  status.on('error', () => {})
  // The starter's byte, before an exit that came first; never waited for
  // long, since a process the wall left may hold the pipe open.
  const told = Promise.race([
    new Promise(resolve => status.on('close', resolve)),
    new Promise(resolve => child.on('exit', () => setTimeout(resolve, 500))),
  ])
  child.on('error', () => {
    say(noCommand)
    process.exit(1)
  })
  child.on('exit', async (code, signal) => {
    await told
    // The kernel's last deny lines reach the log a moment after the write:
    // a canary after them says the launcher has read that far.
    // Without the start canary the report is already incomplete, so the end
    // one is not waited for.
    if (refused && watching && (await refused.canary('end'))) complete()
    SandboxManager.cleanupAfterCommand()
    if (!started) {
      say(noCommand)
      process.exit(code || 1)
    }
    process.exit(signal ? 128 + (constants.signals[signal] ?? 0) : (code ?? 1))
  })
} catch (err) {
  say(notStarted)
  process.exit(1)
}

// keepRefused starts reading this process's walls' deny lines from the
// system log and appends each write denial, one line each, at most
// refusedMax, to file, but a canary's. A read denial or a Mach lookup is not
// kept and does not count: the runner reads only writes, and a turn's reads
// must not use up the limit before its first write refusal (found in review
// 2026-12-07). Its canary(phase) resolves once the log has shown a canary of
// that phase, or the log stream has ended; its lost() says whether a write
// denial was not kept, past the limit or by a failed write. Without srt's
// session suffix in a wrapped command (another srt than tools.lock's) it
// keeps nothing.
async function keepRefused(manager, file, canaryBase) {
  const wrap = path => manager.wrapWithSandbox(': > ' + quote(path))
  const first = await wrap(canaryBase + '-start-0')
  // srt's log tag is CMD64_<base64>_END_<suffix>, the suffix one per srt
  // process: "_", up to nine of [0-9a-z], "_SBX" (srt 0.0.83,
  // macos-sandbox-utils.js, sessionSuffix). Base64 has no "_".
  const suffix = /_END_(_[0-9a-z]{1,9}_SBX)/.exec(first)?.[1]
  if (!suffix) return null
  // By its absolute path: PATH may start with the copy's folder, where a
  // turn could leave a "log" of its own that would run outside the wall
  // (found in review 2026-12-16, t_ca7f9386a06e134f).
  const log = spawn('/usr/bin/log', ['stream', '--predicate', `(eventMessage ENDSWITH "${suffix}")`, '--style', 'compact'], {
    stdio: ['ignore', 'pipe', 'ignore'],
  })
  process.on('exit', () => {
    try {
      log.kill()
    } catch {}
  })
  const shown = new Set()
  let ended = false
  let wake = () => {}
  const end = () => {
    ended = true
    wake()
  }
  // 'close', not 'exit': the stream's last lines are read first.
  log.on('error', end)
  log.on('close', end)
  log.stdout.on('error', () => {})
  log.stdout.setEncoding('utf8')
  let kept = 0
  let lost = false
  let rest = ''
  log.stdout.on('data', chunk => {
    const lines = (rest + chunk).split('\n')
    rest = lines.pop()
    for (const line of lines) {
      // srt's own reading of a deny line: what follows "Sandbox:".
      const text = /Sandbox:\s+(.+)$/.exec(line)?.[1]
      if (!text) continue
      if (text.includes(canaryBase + '-')) {
        const phase = text.slice(text.indexOf(canaryBase + '-') + canaryBase.length + 1).split('-')[0]
        shown.add(phase)
        continue
      }
      if (!writeDeny.test(text)) continue
      if (kept >= refusedMax) {
        lost = true
        continue
      }
      kept++
      try {
        appendFileSync(file, JSON.stringify({ line: text }) + '\n', { mode: 0o600 })
      } catch {
        lost = true
      }
    }
    wake()
  })
  // canary writes a canary of phase, refused, and again under a new name
  // until the log shows one, the stream ends, or it was written canaryTries
  // times, and answers whether the log showed one. Any failure of a write
  // only means it is written again. The timer is not unref'd: with the
  // command ended, nothing else may keep Node running, and it would end
  // before the command's exit code is passed on (found in review
  // 2026-12-07).
  async function canary(phase) {
    let again = canaryAgain
    for (let n = 0; n < canaryTries && !shown.has(phase) && !ended; n++) {
      try {
        const line = phase === 'start' && n === 0 ? first : await wrap(`${canaryBase}-${phase}-${n}`)
        spawn(line, { shell: true, stdio: 'ignore' }).on('error', () => {})
      } catch {}
      await new Promise(resolve => {
        const timer = setTimeout(resolve, again)
        wake = () => {
          if (shown.has(phase) || ended) {
            clearTimeout(timer)
            resolve()
          }
        }
        wake()
      })
      again = Math.min(again * 2, canaryAgain * 20)
    }
    wake = () => {}
    return shown.has(phase)
  }
  return { canary, lost: () => lost }
}
