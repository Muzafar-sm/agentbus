// Package wall is the one wall AgentBus puts around a turn's processes, built
// with sandbox-runtime (srt). See plans/DESIGN_one_wall.md in the notes.
//
// A runner probes that srt holds a wall on its machine and reports the levels
// it can build. Every Copy turn runs inside a Copy wall (Spec, Find,
// Wall.Command): one wall around the harness process, so every process the
// agent starts (shell commands, hooks, stdio MCP servers, the vendor's own
// file tools) is inside it, the same for every harness.
//
// It imports nothing of the module, and only the runner side uses it.
package wall

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/staysup/agentbus/proctag"
)

const (
	// Engine names what builds the wall.
	Engine = "srt"
	// Package and Version are the srt that install.sh installs, and the only
	// one a probe accepts: a wall's settings are read by that version's rules.
	Package = "@anthropic-ai/sandbox-runtime"
	Version = "0.0.83"
	// Node is the oldest Node.js srt runs on (its package's engines field).
	Node = "22.12.0"
)

// Copy is the wall of a Copy turn: an allow-list of writes. Its processes
// write only the turn's copy (Spec.Dir), the turn's own folders (Spec.Keep:
// its private temp folder, its agent's cache, the session's home) and each agent
// CLI's state (Spec.State), and on macOS the one Keychain lock file
// (keychainLock). Everything else is refused: the person's code wherever it
// is, the home's config files, the shared /tmp and /private/var/folders,
// /opt/homebrew and /Applications. srt's own mandatory denies hold inside
// the copy too (.git/hooks, .git/config, shell rc files, .mcp.json,
// .claude/commands). The network is open, and so are Unix sockets (Docker,
// ssh-agent). The agent can only change its own copy; the person's code
// changes only through Apply.
const Copy = "copy"

// Levels are the walls this build can put around a turn.
var Levels = []string{Copy}

// Builds says this build can put a wall of the level around a turn.
func Builds(level string) bool {
	for _, l := range Levels {
		if l == level {
			return true
		}
	}
	return false
}

// Result is one probe: the srt version found, and the levels the runner can
// build now, or the problem that leaves it none. Problem is fixed wording.
type Result struct {
	Version string
	Levels  []string
	Problem string
	// NoSockets says the walls this runner builds close Unix sockets
	// (Docker, ssh-agent): with them open, a command in the wall could make
	// a user namespace (Probe). Linux only.
	NoSockets bool
}

// The problems a probe reports.
const (
	install       = "install it with install.sh, or: npm install -g " + Package + "@" + Version + " (Node.js " + Node + " or later)"
	NotInstalled  = "srt is not installed on this machine: " + install
	noRun         = "srt did not run: it needs Node.js " + Node + " or later on PATH; " + install
	noStartDarwin = "srt could not start a wall on this machine"
	noStartLinux  = "srt could not start a wall on this machine: it needs bwrap, socat and ripgrep, and user namespaces (install.sh installs them)"
	// noStartBundleLinux is noStartLinux with the tools from the bundle.
	noStartBundleLinux = "srt could not start a wall on this machine: it needs user namespaces (on Ubuntu 24.04, the AppArmor profile install.sh offers)"
	Leaky              = "srt ran, but a write outside its wall was not refused"
	// NoCheck and Loose are Linux's: see Probe.
	NoCheck = "srt started a wall, but AgentBus could not check that it holds: it needs the unshare command on PATH (util-linux)"
	Loose   = "srt started a wall, but a command inside it could make a user namespace and undo it: it needs bubblewrap 0.8 or later, not setuid"
	// SocketsClosed is the one line a runner says when its walls close Unix
	// sockets (Result.NoSockets).
	SocketsClosed = "Turns in the box on this machine run with Unix sockets closed (Docker, ssh-agent): with them open, a command in the wall could make a user namespace; bubblewrap 0.8 or later, not setuid, opens them"
)

// namespaces says the probe checks that a command in the wall cannot make a
// user namespace: on Linux, where the wall is bubblewrap's namespaces. macOS
// has none (its wall is a Seatbelt profile). A test sets it.
var namespaces = runtime.GOOS == "linux"

// probeTime bounds each srt the probe starts.
const probeTime = 30 * time.Second

var versionShape = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]{1,32})?$`)

// Probe checks that srt holds a wall here, not only that it is installed: it
// runs a shell in a wall built the way a turn's is (the launcher, srt's
// library, an allow-list and no network filter), and the shell writes in one
// folder and in a folder the wall denies. The probe passes when the first
// write is made and the second refused. look finds srt and node on PATH;
// env is the environment the wall runs with.
//
// On Linux it tests one property more, in the wall as built, never by a
// version: a command in the wall must not be able to make a user namespace
// (unshare -U). With one it gets a mount namespace of its own, takes the
// wall's denies off and writes what they covered. What stops it is srt's
// seccomp helper, or bubblewrap's --disable-userns (0.8.0 and later, not
// setuid). A Copy wall opens every Unix socket (Docker, ssh-agent), and with
// that srt 0.0.83 leaves its helper out and only warns when bubblewrap
// cannot stand in (found in review 2026-11-29, t_396c77e058feb187). So where
// the wall as built lets a namespace be made, the probe builds it once more
// with Unix sockets closed (Spec.NoSockets), which brings the helper back:
// if that one holds, this runner walls its turns that way (Result.NoSockets);
// if neither holds, it builds no wall (Loose).
//
// With the tools bundle beside the binary (tools.go), srt, node and Linux's
// tools are the bundle's, and nothing is looked for on PATH.
func Probe(ctx context.Context, look func(string) (string, error), env []string) Result {
	b, there, err := bundled()
	if err != nil {
		return Result{Problem: err.Error()}
	}
	version, notRun := []string{b.Node, b.cli, "--version"}, noRunBundle
	if !there {
		bin, err := look(Engine)
		if err != nil {
			return Result{Problem: NotInstalled}
		}
		version, notRun = []string{bin, "--version"}, noRun
	}
	dir, err := os.MkdirTemp("", "agentbus-wall-")
	if err != nil {
		return Result{Problem: noStart()}
	}
	defer os.RemoveAll(dir)
	// srt reads paths as the kernel sees them: on macOS the temp folder is
	// under /var, a link to /private/var.
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	env = Environ(env)
	out, ok := run(ctx, version, dir, env)
	if !ok {
		return Result{Problem: notRun}
	}
	v := strings.TrimSpace(out)
	if !versionShape.MatchString(v) {
		return Result{Problem: notRun}
	}
	if v != Version {
		return Result{Version: v, Problem: "srt " + v + " is installed; AgentBus needs " + Version + ": " + install}
	}
	w, err := Find(look)
	if err != nil {
		// Find's errors are fixed words.
		return Result{Version: v, Problem: err.Error()}
	}
	switch problem := w.holds(ctx, filepath.Join(dir, "open"), false, env); problem {
	case "":
		return Result{Version: v, Levels: Levels}
	case Loose:
		if w.holds(ctx, filepath.Join(dir, "closed"), true, env) != "" {
			return Result{Version: v, Problem: Loose}
		}
		return Result{Version: v, Levels: Levels, NoSockets: true}
	default:
		return Result{Version: v, Problem: problem}
	}
}

// probeScript is the shell the probe runs in a wall. Its paths are its
// arguments, never its text: a temp folder with a space in its path wrote
// to the wrong files (found in review 2026-11-29, t_66355edc2eeaa1c1). $1 is
// written in the turn's folder; $3 (when named) says unshare is there to try
// and $4 that a user namespace was made; $2 is in the denied folder.
//
// A namespace that was made is always seen. The command inside it is the
// shell itself, by its path, and writes $4 with a builtin; and the wall
// holds only when unshare says, by its own exit code 1, that the namespace
// was refused. Any other end counts as made: the first probe ran "true"
// inside and took every failure for a refusal, so a PATH with no "true"
// passed a wall that lets a namespace be made (found in review 2026-11-29,
// t_8e7ced2f1ed6cddd).
//
// $5 is written last, after the write the wall must refuse (in a subshell,
// so the refusal does not end the script), and the script then ends 0. The
// probe passes only with that file there and that end: one cut short (its
// time ran out, its shell was stopped) left no sign of a leak or of a
// namespace, and passed a wall it had not finished checking (found in
// review 2026-11-29, t_f7f7177fbdaec80a).
const probeScript = `: > "$1"
if [ -n "$3" ]; then
	if command -v unshare >/dev/null 2>&1; then : > "$3"; fi
	unshare -U /bin/sh -c '( : > "$1" ); exit 0' sh "$4" >/dev/null 2>&1
	if [ $? -ne 1 ]; then ( : > "$4" ); fi
fi
( : > "$2" ) 2>/dev/null
: > "$5"
exit 0`

// holds builds one Copy wall in dir, a new folder, with Unix sockets open or
// closed, and says why it does not hold, in fixed wording, or "" when it
// does. Loose is its answer when all that fails is the user namespace.
func (w Wall) holds(ctx context.Context, dir string, noSockets bool, env []string) string {
	in, outside := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	for _, d := range []string{in, outside} {
		if os.MkdirAll(d, 0o700) != nil {
			return w.noStart()
		}
	}
	held, leaked, finished := filepath.Join(in, "held"), filepath.Join(outside, "leaked"), filepath.Join(in, "finished")
	tried, made := "", ""
	if namespaces {
		tried, made = filepath.Join(in, "tried"), filepath.Join(in, "made")
	}
	// outside is on no list, so the allow-list refuses it.
	args, _, err := w.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: in, NoSockets: noSockets},
		[]string{"/bin/sh", "-c", probeScript, "sh", held, leaked, tried, made, finished})
	if err != nil {
		return w.noStart()
	}
	_, ended := run(ctx, args, in, env)
	there := func(p string) bool {
		_, err := os.Stat(p)
		return !errors.Is(err, os.ErrNotExist)
	}
	if _, err := os.Stat(held); err != nil {
		return w.noStart()
	}
	if there(leaked) {
		return Leaky
	}
	// The whole check ran, to its own end.
	if _, err := os.Stat(finished); err != nil || !ended {
		return w.noStart()
	}
	if namespaces {
		if _, err := os.Stat(tried); err != nil {
			return NoCheck
		}
		if there(made) {
			return Loose
		}
	}
	return ""
}

// nodeEnv are the variables the wall's own Node.js starts with, by name:
// what srt 0.0.83's library reads for a wall with no network filter (PATH
// for bwrap, ripgrep and the shell; the temp folder names; GIT_CONFIG_COUNT,
// which it continues for the command) and HOME. No other variable reaches
// Node.js, so none it reads (NODE_OPTIONS, NODE_DEBUG and the rest) makes
// it print where the runner reads.
var nodeEnv = map[string]bool{
	"PATH": true, "HOME": true, "TMPDIR": true, "CLAUDE_CODE_TMPDIR": true, "CLAUDE_TMPDIR": true, "GIT_CONFIG_COUNT": true,
}

// heldEnv is put before the name of every other variable while the wall
// starts: Node.js, srt and the wall's shell read none by such a name.
const heldEnv = "AGENTBUS_WALL_ENV_"

// srtDebug turns on srt's debug lines, which name paths. Neither the wall
// nor the command gets it.
const srtDebug = "SRT_DEBUG"

// Environ is env as a wall's command line is started with it: the variables
// of nodeEnv as they are, and every other held under a name of the wall's
// own (heldEnv), which the starter gives back to the turn's command
// (CommandEnv). An allow-list, not a list of names taken out: taking out
// NODE_OPTIONS left NODE_DEBUG, which printed the launcher's paths (found in
// review 2026-11-29, t_66355edc2eeaa1c1 and t_8e7ced2f1ed6cddd).
//
// TMPDIR is the one exception: the wall's own Node.js keeps the runner's
// temp folder (ownTemp), and the turn's TMPDIR is held for its command. srt
// makes its own sockets and files in its process's temp folder (srt 0.0.83:
// mux-proxy.js binds srt-mux-<pid>-<n>.sock there), while the command's
// TMPDIR is set by srt from CLAUDE_CODE_TMPDIR, the turn's own. A turn's
// temp folder is deep in the data folder: a socket there passed macOS's
// 104-byte limit, and Node.js reports that as EADDRINUSE, so the wall did
// not start (found 2026-12-07, outside the wall, in
// TestRealSrtWritesOnlyTheTurnsOwn). And a socket of srt's never belongs in
// a folder the turn writes.
func Environ(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		switch {
		case !ok || name == "" || name == srtDebug:
		case name == "TMPDIR":
			out = append(out, heldEnv+kv)
		case nodeEnv[name] || name == proctag.Turn || name == proctag.Workspace || name == proctag.Within:
			// The turn's tag passes as it is: the wall's own Node.js and srt
			// are the turn's processes too, and its end stops them by it.
			// Node.js reads neither name.
			out = append(out, kv)
		default:
			out = append(out, heldEnv+kv)
		}
	}
	return append(out, "TMPDIR="+ownTemp())
}

// ownTemp is the runner's own temp folder, where the wall's Node.js and srt
// keep their sockets and files: os.TempDir of the runner's process, which no
// turn's variable changes.
var ownTemp = os.TempDir

// CommandEnv is env as the turn's command gets it, inside the wall: every
// variable Environ held, back under its own name, beside what the wall
// itself set (srt's git settings, the shell's PWD), which stays.
//
// TMPDIR is the one the turn was given, held by Environ, whatever is set
// inside: the TMPDIR there may be the wall's own Node.js's (ownTemp), which
// no turn may write. srt 0.0.83 sets the command's TMPDIR (from
// CLAUDE_CODE_TMPDIR) on Linux only with a network rule
// (linux-sandbox-utils.js, its needsNetworkRestriction branch), and a Copy
// wall has none, so a Linux turn's $TMPDIR was the runner's /tmp and every
// write there was refused (found 2026-12-08 on the agentbus-dev VM,
// TestRealSrtWritesOnlyTheTurnsOwn). On macOS srt sets it to the same
// folder, so the held one changes nothing there.
func CommandEnv(env []string) []string {
	out := make([]string, 0, len(env))
	set := map[string]bool{}
	heldTemp := slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, heldEnv+"TMPDIR=") })
	for _, kv := range env {
		if !strings.HasPrefix(kv, heldEnv) {
			name, _, _ := strings.Cut(kv, "=")
			if name == "TMPDIR" && heldTemp {
				continue
			}
			set[name] = true
			out = append(out, kv)
		}
	}
	for _, kv := range env {
		if !strings.HasPrefix(kv, heldEnv) {
			continue
		}
		kv = strings.TrimPrefix(kv, heldEnv)
		if name, _, _ := strings.Cut(kv, "="); !set[name] {
			set[name] = true
			out = append(out, kv)
		}
	}
	return out
}

// run starts args in dir and answers its output and whether it exited 0
// within probeTime.
func run(ctx context.Context, args []string, dir string, env []string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, probeTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir, cmd.Env = dir, env
	var out bytes.Buffer
	cmd.Stdout = &limited{b: &out, n: 4096}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	return out.String(), err == nil
}

// launcher is the Node program that starts a command in the wall through
// srt's library (launch.mjs says why not srt's CLI).
//
//go:embed launch.mjs
var launcher []byte

// Wall is srt as found on this machine: the node that runs it and its
// library's entry point.
type Wall struct {
	Node, Lib string
	// Tools are srt's own programs on Linux (linuxTools), nil elsewhere.
	Tools *Tools
	// Root is the tools bundle the wall's node and srt are from, "" when
	// they are from PATH. No process in the wall writes to it, or to the
	// folder of bundles it is in (Command): what one turn wrote there would
	// run outside the next turn's wall, or under another build's.
	Root string
	// cli is the bundle's srt CLI, which the probe asks its version.
	cli string
}

// Find finds the wall's parts: from the tools bundle beside the binary when
// one is there (FromBundle, srt's own tools on Linux too; one that is not
// the locked bundle is Mismatch, and PATH is not tried), else through look:
// srt (a link into its package, as install.sh and npm make it), its library
// beside its CLI, node, and on Linux srt's own tools.
func Find(look func(string) (string, error)) (Wall, error) {
	w, there, err := bundled()
	if err != nil {
		return Wall{}, err
	}
	if there {
		return w, nil
	}
	if w, err = onPath(look); err != nil {
		return Wall{}, err
	}
	if linuxTools {
		t, err := findTools(look)
		if err != nil {
			return Wall{}, err
		}
		w.Tools = &t
	}
	return w, nil
}

// onPath finds srt and node through look.
func onPath(look func(string) (string, error)) (Wall, error) {
	bin, err := look(Engine)
	if err != nil {
		return Wall{}, errors.New(NotInstalled)
	}
	cli, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return Wall{}, errors.New(NotInstalled)
	}
	lib := filepath.Join(filepath.Dir(cli), "index.js")
	if fi, err := os.Stat(lib); err != nil || !fi.Mode().IsRegular() {
		return Wall{}, errors.New(noRun)
	}
	node, err := look("node")
	if err != nil {
		return Wall{}, errors.New(noRun)
	}
	return Wall{Node: node, Lib: lib}, nil
}

// linuxTools says srt runs tools of its own outside the wall, by their
// paths (Tools): on Linux, bwrap, socat and ripgrep. macOS's sandbox-exec
// srt runs by its absolute path.
var linuxTools = runtime.GOOS == "linux"

// Tools are the programs srt runs outside the wall on Linux, each by an
// absolute path the runner found: bwrap (which builds the wall), socat and
// ripgrep. srt is handed them (bwrapPath, socatPath, ripgrep), so it never
// looks them up on PATH itself: it does that in the copy, where the
// launcher starts, so a runner PATH with a relative entry (".") ran a
// "bwrap" the turn had written into its copy, before any wall was there
// (found in review 2026-11-29, t_d30bb016c76d34ec).
type Tools struct {
	Bwrap, Socat, Rg string
}

// findTools finds Tools through look, each by an absolute path, never by a
// relative PATH entry. One that is not there that way is one fixed line.
func findTools(look func(string) (string, error)) (Tools, error) {
	var t Tools
	for name, p := range map[string]*string{"bwrap": &t.Bwrap, "socat": &t.Socat, "rg": &t.Rg} {
		found, err := look(name)
		if err != nil || !filepath.IsAbs(found) {
			return Tools{}, errors.New(noStartLinux)
		}
		*p = filepath.Clean(found)
	}
	return t, nil
}

// Spec is one turn's wall.
type Spec struct {
	// Level is the wall's level: Copy.
	Level string
	// Dir is the folder the turn works in, its copy. srt anchors its
	// mandatory denies there (.git/hooks, .git/config and the like), so the
	// wall's command must start in it, but with Lift.
	Dir string
	// Lift, for a boxed scratch, is the runner's folder of scratches: Dir is
	// a scratch in it. The wall is then started in its own folder (Command's
	// dir), which is on no write list and hidden, so srt anchors its guard of
	// git's names there, and the starter changes into Dir (InArg, Start). The
	// settings are the same bytes. Command builds no wall unless Dir's real
	// path is its plain path, a folder of Lift's own (ErrScratchPath).
	// Empty, the wall is as it always was.
	Lift string
	// Keep are the folders the turn writes besides Dir, whole: its private
	// temp folder, its agent's cache, and the session's own home when
	// the turn runs in one. Never the person's home.
	Keep []string
	// State are the paths of the person's each agent CLI writes as it runs,
	// its state and never its config (harness.State: below the person's home,
	// or below the CLI's own config folder when a variable names it), each
	// as the folder it belongs in and a path below it: a folder, a file, or
	// on macOS a last part with "*" in it (a pattern, such as Codex's
	// state_*.sqlite*). On Linux srt drops a pattern, so a pattern is put in
	// as the regular files it matches on disk when the wall is built, never a
	// folder. One with a link anywhere below its folder is left off the list
	// (rootedPaths).
	State []Rooted
	// Home is the HOME the wall's own Node.js reads. srt makes two folders
	// under it writable on its own (~/.npm/_logs, ~/.claude/debug); the wall
	// refuses them again (srtOwnWrites).
	Home string
	// Own are AgentBus's own folders a turn works in (the runner's work
	// folder): hidden whole, with only Dir, the folders of Keep in them and
	// the folders of Read opened again (Hidden, Opened), so what another
	// session makes there later is hidden too. What the turn writes there is
	// only its own, by the allow-list.
	Own []string
	// Data are AgentBus's folders no turn reaches: the runner's own state
	// folder, and on a laptop control's data folder. Each is hidden whole,
	// with nothing opened in it, so what is made in it later is hidden too (found
	// 2026-11-30: an API key and open.html's sign-in code were readable). No
	// Dir, Keep or Read may be in one.
	Data []string
	// Read are folders in Own the turn reads but never writes: the folder of
	// AgentBus's API client on its PATH.
	Read []string
	// Hide are files no process in the wall reads: on a turn on a key, the
	// tool's own login files, so the agent reaches its model only through
	// control's stand-in. A turn on the tool's own login hides none
	// (run.wallHide).
	Hide []string
	// NoSockets closes Unix sockets in the wall (Docker, ssh-agent): the
	// shape a runner builds where the open one lets a command make a user
	// namespace (Probe, Result.NoSockets).
	NoSockets bool
	// Tools are srt's own programs, by absolute paths (Wall.Tools): set on
	// Linux, nil elsewhere. Command sets them from its Wall.
	Tools *Tools
}

// ErrFiles is why a wall is not built: its own files could not be written.
// Fixed wording: Go's own message names the path.
var ErrFiles = errors.New("wall: the wall's own files could not be written")

// ErrWay is why a wall is not built: a folder of AgentBus's own on the way to
// a folder the turn uses could not be read, or is a link. Fixed wording.
var ErrWay = errors.New("wall: a folder on the way to the turn's own folders could not be checked")

// ErrScratchPath is why the wall of a boxed scratch is not built: the
// scratch's real path is not its plain path under the folder of scratches
// (Spec.Lift), so a link on the way could lead it to a folder of the
// person's. Fixed wording.
var ErrScratchPath = errors.New("wall: the scratch's real path is not its plain path in the runner's folder of scratches (a link is on the way), so no wall was built for it")

// liftable says dir, the scratch, is a folder of root's own whose real path is
// its plain path: lifting srt's guard of git's names there opens nothing of
// the person's (#849: a link above the scratch).
func liftable(root, dir string) bool {
	if !filepath.IsAbs(root) || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || filepath.Dir(dir) != filepath.Clean(root) {
		return false
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || real != dir {
		return false
	}
	fi, err := os.Lstat(dir)
	return err == nil && fi.IsDir()
}

// ErrInData is why a wall is not built: a folder the turn uses is in
// AgentBus's data folder, which the wall hides whole. Fixed wording.
var ErrInData = errors.New("wall: a folder the turn uses is in AgentBus's data folder, which the wall hides whole")

// ErrOverOwn is why a wall is not built: AgentBus's data folder or its work
// folder is in the folder the turn works in, a home folder say. Hidden is not
// refused: on macOS the turn could still write there. Fixed wording.
var ErrOverOwn = errors.New("wall: the folder the turn works in holds AgentBus's own folders, which the wall cannot keep it from writing: use a folder that does not")

// Writable is the allow-list: what the wall lets the turn write, each by its
// real path. Dir, each of Keep, each of State as it is put in here
// (rootedPaths), and the machine's own (machineWrites: on macOS the Keychain
// lock). Nothing else on the disk is writable.
func (s Spec) Writable() ([]string, error) {
	if err := s.outsideData(); err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, k := range append([]string{s.Dir}, s.Keep...) {
		add(resolved(k))
	}
	for _, p := range rootedPaths(append(append([]Rooted{}, s.State...), machineWrites()...)) {
		add(p)
	}
	return out, nil
}

// Refused is what the wall refuses inside what it would allow: the paths
// srt makes writable on its own (srtOwnWrites), whatever the turn's own
// lists hold.
func (s Spec) Refused() []string {
	return srtOwnWrites(s.Home)
}

// srtOwnWrites are the paths srt 0.0.83 makes writable by itself
// (getDefaultWritePaths): its temp folder /tmp/claude, which is the shared
// /tmp by another name, and two folders in home, ~/.npm/_logs and
// ~/.claude/debug. A turn's temp folder is its own (CLAUDE_CODE_TMPDIR,
// which srt hands on as TMPDIR), so none is needed: each is refused.
func srtOwnWrites(home string) []string {
	out := []string{"/tmp/claude", "/private/tmp/claude"}
	if home != "" {
		h := resolved(home)
		out = append(out, filepath.Join(h, ".npm", "_logs"), filepath.Join(h, ".claude", "debug"))
	}
	return out
}

// writePatterns says srt reads a pattern in allowWrite: on macOS, where it
// becomes a Seatbelt regex. srt 0.0.83 drops one on Linux (stripWriteGlobs).
// A test sets it.
var writePatterns = runtime.GOOS == "darwin"

// Rooted is a write the wall allows outside the turn's own folders: Rel, a
// path below Root. Root is an anchor the person or the OS chose, never a
// folder below one: the person's HOME or a variable's value they set (a
// CLI's state, harness.State), the user cache folder (the Keychain lock).
// The wall trusts Root as it is and refuses the path when any part of Rel
// is a link (rootedPaths), so a link in a folder a turn or anyone else could
// make never widens the list. A root one step down (~/.claude) left that
// step unchecked: a ~/.claude linked to a project made the project
// writable (found in review 2026-12-07, t_e1c5c78e933fcc0e; the same shape
// as a linked ~/.claude/projects, t_7a79a9ab7008917f, and a linked cache,
// t_26311d8de5ddd90d).
type Rooted struct{ Root, Rel string }

// rootedPaths is each of list by its real path, as the wall puts it in: its
// Root resolved, with Rel joined to it as it is. An entry with a link at any
// part of Rel that is there is left out: resolved, the link would put on the
// list whatever it points at (a ~/.claude/projects linked to a project made
// the project writable, found in review 2026-12-07, t_7a79a9ab7008917f),
// and a turn that may write a path may replace it with a link for the next
// turn to follow (the Keychain lock, a Codex database). A part that is not
// there ends the walk: what holds it is not writable, so no turn makes it.
// A last part with "*" in it is a pattern: on macOS it goes in joined to
// its folder; elsewhere it is the regular files it matches on disk now, each
// a plain path (srt drops a pattern there), so a name made later is not
// writable on Linux: the gap is the CLI's, which then fails visibly.
//
// A pattern names files, never a folder. Bound on Linux, a folder is
// writable whole: Codex's .tmp* matched its folder .tmp, which a codex
// outside the wall installs plugins from (reported privately 2026-12-14).
// So a folder, a link or anything else a pattern matches on Linux is left
// out. On macOS srt's pattern matches the name only, never below it, but a
// turn may still rename a matching folder aside and put its own in its
// place: no State pattern may match a name a harness keeps as a folder,
// and harness's TestExpectedIsNotState holds each against every Expected.
func rootedPaths(list []Rooted) []string {
	var out []string
	for _, r := range list {
		p, pattern, ok := r.place()
		switch {
		case !ok:
		case !pattern || writePatterns:
			out = append(out, p)
		default:
			// The one listing of what a pattern matches (allowedWrite).
			found, _ := filepath.Glob(p)
			for _, f := range found {
				if fi, err := os.Lstat(f); err == nil && fi.Mode().IsRegular() {
					out = append(out, f)
				}
			}
		}
	}
	return out
}

// place is where r is on this machine: its Root resolved, with Rel joined to
// it, and whether its last part is a pattern. ok is false for one the wall
// leaves out: no Root, a Rel that leaves it, or a link on the way (for a
// pattern, on the way to its folder).
func (r Rooted) place() (path string, pattern, ok bool) {
	if r.Root == "" || !filepath.IsLocal(r.Rel) {
		return "", false, false
	}
	root := resolved(r.Root)
	pattern = strings.Contains(filepath.Base(r.Rel), "*")
	free := r.Rel
	if pattern {
		free = filepath.Dir(r.Rel)
	}
	return filepath.Join(root, r.Rel), pattern, linkFree(root, free)
}

// allowedWrite is Check's own answer to whether list gives the turn the
// write a, an entry of the settings. It lists no folder, so nothing that
// comes or goes in one between the listing (rootedPaths) and the check
// changes the answer (#506: a codex that ended took its logs_2.sqlite-wal
// with it, a second listing no longer had it, and the turn failed). It takes
// nothing from the listing but the entry itself, and proves of it:
//
//   - it is an entry of list, by its real path, with no link on the way; or,
//     where srt reads no patterns, it is directly in a pattern's folder,
//     its name matches the pattern, and what is there now is a regular file,
//     or nothing. A folder or a link there refuses.
//   - Nothing there is no danger: srt 0.0.83 leaves out a write that is not
//     there (linux-sandbox-utils.js, "Skipping non-existent write path").
//
// A file that matches and is not in the settings, such as one made since the
// listing, needs no check: the list is all the turn may write, so the wall
// refuses writes to it.
func allowedWrite(a string, list []Rooted) bool {
	for _, r := range list {
		p, pattern, ok := r.place()
		if !ok {
			continue
		}
		if !pattern || writePatterns {
			if a == p {
				return true
			}
			continue
		}
		if filepath.Dir(a) != filepath.Dir(p) {
			continue
		}
		if match, _ := filepath.Match(filepath.Base(p), filepath.Base(a)); !match {
			continue
		}
		fi, err := os.Lstat(a)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && fi.Mode().IsRegular()) {
			return true
		}
	}
	return false
}

// linkFree says no part of rel below root is a link, up to the first that
// is not there.
func linkFree(root, rel string) bool {
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return errors.Is(err, fs.ErrNotExist)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// Hidden is what no process in the wall reads: each of Hide, Data whole, and
// each folder of Own whole. Opened reads the turn's own folders in Own back
// again. Every other entry of Own is hidden whatever it is and whenever it
// was made: another session's copy, cache, temp or home made after this wall
// was built is hidden too. (Before, the wall hid each entry on the way to
// the turn's folders as it was on disk when the wall was built, so an entry
// made later was readable.) An Own folder that is itself one of the turn's
// is not hidden.
func (s Spec) Hidden() ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, h := range s.Hide {
		add(resolved(h))
	}
	if err := s.outsideData(); err != nil {
		return nil, err
	}
	for _, d := range s.Data {
		add(resolved(d))
	}
	opened, err := s.Opened()
	if err != nil {
		return nil, err
	}
	for _, o := range s.Own {
		if r := resolved(o); !slices.Contains(opened, r) {
			add(r)
		}
	}
	return out, nil
}

// Opened is what the wall reads back inside the folders of Own, which Hidden
// hides whole (srt's allowRead, which wins over a deny around it, never over
// one inside it): Dir, each of Keep and each of Read that is in one, by its
// real path. The way from the Own folder down to each is read without
// following links, and a link on it refuses the wall: a link would open
// where it points.
func (s Spec) Opened() ([]string, error) {
	var out []string
	for _, o := range s.Own {
		root := resolved(o)
		for _, k := range append(append([]string{s.Dir}, s.Keep...), s.Read...) {
			_, in, err := way(o, root, k)
			if err != nil {
				return nil, err
			}
			if r := resolved(k); in && !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// outsideData is ErrInData when Dir, a folder of Keep or of Read is a folder
// of Data or in one, and ErrOverOwn when a folder of Data or Own is in Dir (a
// turn in the person's folder as it is; a copy never holds one), by the path
// given or its real one.
func (s Spec) outsideData() error {
	for _, d := range append(append([]string{}, s.Data...), s.Own...) {
		if within(abs(d), abs(s.Dir)) || within(resolved(d), resolved(s.Dir)) {
			return ErrOverOwn
		}
	}
	if len(s.Data) == 0 {
		return nil
	}
	var data []string
	for _, d := range s.Data {
		data = append(data, abs(d), resolved(d))
	}
	for _, k := range append(append([]string{s.Dir}, s.Keep...), s.Read...) {
		if under(abs(k), data) || under(resolved(k), data) {
			return ErrInData
		}
	}
	return nil
}

// way is k as it lies in the Own folder o, resolved to root: in is false when
// k is not in it. Each folder from root down to k must be a folder, not a
// link; one that does not exist yet ends the way.
func way(o, root, k string) (at string, in bool, err error) {
	k = abs(k)
	var rel string
	switch {
	case k == abs(o) || k == root:
		return root, true, nil
	case within(k, abs(o)):
		rel = strings.TrimPrefix(k, strings.TrimSuffix(abs(o), "/")+"/")
	case within(k, root):
		rel = strings.TrimPrefix(k, strings.TrimSuffix(root, "/")+"/")
	default:
		return "", false, nil
	}
	at = root
	for _, part := range strings.Split(rel, "/") {
		at = filepath.Join(at, part)
		fi, err := os.Lstat(at)
		if errors.Is(err, os.ErrNotExist) {
			return at, true, nil
		}
		if err != nil || !fi.IsDir() {
			return "", false, ErrWay
		}
	}
	return at, true, nil
}

// within says p is under dir.
func within(p, dir string) bool {
	return strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// abs is p absolute and clean.
func abs(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return filepath.Clean(p)
}

// resolved is p absolute, clean and with its links resolved, as srt and the
// kernel see it. Where p is not there, its deepest folder that is there is
// resolved and the missing parts joined to it, however many they are: on
// macOS /tmp/a/b, with a and b missing, is /private/tmp/a/b, the path the
// kernel makes them at and the one a deny must name (found in review
// 2026-11-29, t_e8a630f24993fbbf: only one missing part was handled).
func resolved(p string) string {
	p = abs(p)
	rest := ""
	for d := p; ; {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(r, rest)
		}
		up := filepath.Dir(d)
		if up == d {
			return p
		}
		d, rest = up, filepath.Join(filepath.Base(d), rest)
	}
}

// Settings are the srt settings of s, for srt's library (not its CLI, which
// requires the domain lists). Copy: writes only to Writable, with Refused
// refused inside it; reads anywhere but Hidden, with Opened read again
// inside it; no network filter (no
// allowedDomains, so srt sets no network rule and starts no proxy for the
// command); every Unix socket open. With NoSockets the one key
// allowAllUnixSockets is left out, and nothing else changes: on Linux srt
// then starts the command through its seccomp helper, which refuses Unix
// sockets and user namespaces alike.
func (s Spec) Settings() (map[string]any, error) {
	allow, err := s.Writable()
	if err != nil {
		return nil, err
	}
	hide, err := s.Hidden()
	if err != nil {
		return nil, err
	}
	if hide == nil {
		hide = []string{}
	}
	opened, err := s.Opened()
	if err != nil {
		return nil, err
	}
	if opened == nil {
		opened = []string{}
	}
	network := map[string]any{
		// srt reads deniedDomains on every config; no allowedDomains is
		// what leaves the network open.
		"deniedDomains":     []string{},
		"allowLocalBinding": true,
		// macOS: the one Mach service srt's profile leaves out that
		// a TLS check through Security.framework needs. Codex 0.164.0
		// (Rust) checks chatgpt.com's certificate that way and stopped
		// at "workspace routing discovery failed" without it (seen
		// 2026-11-28); Go programs (gh, go) need it too. Claude Code
		// and curl carry their own CA lists. Linux ignores it.
		"allowMachLookup": []string{"com.apple.trustd.agent"},
	}
	if !s.NoSockets {
		network["allowAllUnixSockets"] = true
	}
	set := map[string]any{
		"network": network,
		"filesystem": map[string]any{
			"denyRead":   hide,
			"allowRead":  opened,
			"allowWrite": allow,
			"denyWrite":  s.Refused(),
		},
		"allowPty": true,
	}
	if t := s.Tools; t != nil {
		set["bwrapPath"] = t.Bwrap
		set["socatPath"] = t.Socat
		set["ripgrep"] = map[string]any{"command": t.Rg}
	}
	return set, nil
}

// Command writes the launcher and s's settings into dir, a new folder of
// the turn's own outside its copy, and answers the command line that runs
// argv in the wall (through the starter, this program run with StartArg),
// and the SHA-256 of the settings in hex. No process in the wall writes dir,
// or the folder of the tools bundle its node and srt are from (Root): the
// allow-list holds neither, and Check says so of the bytes srt is handed.
// Start the command in s.Dir; with s.Lift, in dir, and the starter changes
// into s.Dir (InArg, Start). The caller removes dir when the command has ended; on
// macOS the launcher leaves the wall's refused writes in it (Refusals).
func (w Wall) Command(dir string, s Spec, argv []string) ([]string, string, error) {
	if !Builds(s.Level) {
		return nil, "", errors.New("wall: this build cannot build a " + s.Level + " wall")
	}
	if len(argv) == 0 || s.Dir == "" {
		return nil, "", errors.New("wall: no command or no folder")
	}
	// The starter is this program (Start).
	if selfErr != nil || !filepath.IsAbs(self) {
		return nil, "", ErrFiles
	}
	// No wall, and so no command, for a scratch a link leads elsewhere.
	if s.Lift != "" && !liftable(s.Lift, s.Dir) {
		return nil, "", ErrScratchPath
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, "", ErrFiles
	}
	whole := []string{dir}
	if w.Root != "" {
		// The folder of bundles, whole: this build's and any other's.
		whole = append(whole, filepath.Dir(w.Root))
	}
	s.Tools = w.Tools
	set, err := s.Settings()
	if err != nil {
		return nil, "", err
	}
	b, err := json.Marshal(set)
	if err != nil {
		return nil, "", ErrFiles
	}
	// The one check of the result, on the bytes srt is handed (Check).
	if err := Check(b, Protected{Whole: whole, Ours: s.Own, Data: s.Data, Turn: append([]string{s.Dir}, s.Keep...), Read: s.Read, State: s.State, Home: s.Home}); err != nil {
		return nil, "", err
	}
	// And of the two shapes, the one this wall was asked for: a runner whose
	// walls close Unix sockets never hands srt the open one.
	if _, _, _, _, sockets, _, err := exact(b); err != nil || sockets == s.NoSockets {
		return nil, "", ErrUnprotected
	}
	launch, settings := filepath.Join(dir, "launch.mjs"), filepath.Join(dir, "settings.json")
	if err := os.WriteFile(launch, launcher, 0o600); err != nil {
		return nil, "", ErrFiles
	}
	if err := os.WriteFile(settings, b, 0o600); err != nil {
		return nil, "", ErrFiles
	}
	sum := sha256.Sum256(b)
	line := []string{w.Node, launch, w.Lib, settings, self}
	if s.Lift != "" {
		line = append(line, InArg, s.Dir)
	}
	return append(append(line, "--"), argv...), hex.EncodeToString(sum[:]), nil
}

func noStart() string {
	if runtime.GOOS == "linux" {
		return noStartLinux
	}
	return noStartDarwin
}

// noStart is the wall's own line: with its tools from the bundle, a Linux
// wall that does not start lacks only user namespaces, never a tool.
func (w Wall) noStart() string {
	if runtime.GOOS == "linux" && w.Root != "" {
		return noStartBundleLinux
	}
	return noStart()
}

// limited keeps the first n bytes written to it.
type limited struct {
	b *bytes.Buffer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.n - l.b.Len(); room > 0 {
		l.b.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
