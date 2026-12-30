package run

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/staysup/agentbus/proctag"
)

// A walled turn's private temp folder (his decision 2026-12-21, roadmap
// 0.7.1 item 3). Its TMPDIR is a short path of the turn's own:
//
//	/tmp/ab-<uid>/<runner>/<turn>/
//
// with <runner> and <turn> 8 hex digits each. The promise to a turn: its
// TMPDIR, as the kernel names it and with its slash, is at most
// TurnTempMax bytes (30 for uid 501, 38 with macOS's /private), so a
// socket name of at least 103-TurnTempMax bytes fits under macOS's 104-byte
// limit (103 and a NUL; Linux allows 107). A runner inside a turn keeps
// the promise only as far as that turn's TMPDIR does (TurnTempRoot). The folder used to be in the runner's work folder
// (work/copies/.temps/ws_<16>/<16>, about 96 bytes), so a socket in it
// passed the limit and agents and tests went to the shared /tmp, where
// fixed names of parallel turns overwrote each other (655 entries, 2.2 GB
// on 2026-12-21).
//
//   - The root is per user (ab-<uid>): two users' runners never share one,
//     and a root another user made is refused, never used. /tmp is sticky,
//     so no other user can move or remove ours.
//   - <runner> is the first 8 hex digits of the SHA-256 of the runner's
//     data folder (TurnTempsFor): the same after a restart, so a runner
//     finds what its crash left, and different for each runner on the
//     machine (the built-in runner and another data folder), so it never
//     clears another's. Two data folders share it by chance at about 1 in
//     4 billion per pair.
//   - <turn> is 8 random hex digits, made with an exclusive mkdir: two live
//     turns can never get the same folder, and a name taken is drawn again.
//
// The root and the runner's folder are each 0700, a real folder (not a
// link) owned by the runner's user, or no walled turn starts. The wall
// hides the root whole and opens only the turn's own folder in it
// (wall.Spec.Own), so another turn's temp, of this runner or another, is
// hidden. The engine makes the folder at the turn's start and removes it
// after its run.ended, and at its own start removes what a crash left in
// its runner's folder (New).

// TurnTempMax is the most bytes a walled turn's TMPDIR takes, as the kernel
// names it, on a runner outside any turn, for a uid of up to 5 digits:
// /private/tmp/ab-<uid>/<8>/<8>/.
const TurnTempMax = 40

// NestedTempExtra is what a runner inside a turn adds to that turn's TMPDIR
// for its own turns' TMPDIR: ab/<8>/<8>/.
const NestedTempExtra = len("ab/") + 9 + 9

// TurnTempRootVar names a root of walled turns' temp folders a test gives
// its processes (TurnTempRoot). Read in a test build only (testBuild).
const TurnTempRootVar = "AGENTBUS_TEST_TURN_TEMP_ROOT"

// TurnTempRoot is the machine's root of walled turns' temp folders for the
// runner's user: /tmp/ab-<uid>. Not os.TempDir: on macOS that is a
// /var/folders path of about 49 bytes.
//
// A runner that runs inside a turn (its environment names one,
// proctag.Turn: a scratch runner an agent started) writes no /tmp: that
// turn's wall refuses it. Its root is ab in its own TMPDIR, the outer
// turn's own temp folder, which is short in turn (found 2026-12-21: every
// walled turn of a runner inside a Copy turn was refused).
//
// A test build's processes get a root of the test's own in TurnTempRootVar,
// so no test writes the machine's real root; it is checked as the real one
// is.
func TurnTempRoot(getenv func(string) string) string {
	return turnTempRoot(getenv, testBuild)
}

// TurnTempRootOfTestBuild is the root a test build of the binary takes
// from getenv (turnTempRoot): what a runner the cross-process tests start
// uses. A test process is no test build, so a test that names a runner's
// folder asks this, never TurnTempRoot (found 2026-12-21: three tests
// looked in $TMPDIR/ab while their runners used the test's own root).
func TurnTempRootOfTestBuild(getenv func(string) string) string {
	return turnTempRoot(getenv, true)
}

// turnTempRoot is TurnTempRoot; in a test build of the binary (testBuild),
// with no root of the test's own, it is "", so no walled turn of a test's
// runner starts in the machine's real root (review P3, 2026-12-21).
//
// Only a test build reads TurnTempRootVar: a release build ignores it, so
// no setting of the environment moves a runner's turns' temp folders.
func turnTempRoot(getenv func(string) string, testBuild bool) string {
	if testBuild {
		if r := getenv(TurnTempRootVar); filepath.IsAbs(r) {
			return r
		}
		return ""
	}
	if tmp := getenv("TMPDIR"); getenv(proctag.Turn) != "" && filepath.IsAbs(tmp) {
		return filepath.Join(tmp, "ab")
	}
	return "/tmp/ab-" + strconv.Itoa(os.Geteuid())
}

// ownerFile, in a runner's folder of turns' temp folders, holds the real
// path of the data folder of the runner it is (TurnTempOwner). A runner
// uses and clears only a folder that names it: two data folders whose
// short names collide (8 hex digits, about 1 in 4 billion a pair) take the
// next name each (<8>-1, <8>-2, ...), so neither clears the other's live
// temps (review P2, 2026-12-21).
const ownerFile = ".owner"

// turnSuffix names the file beside a turn's temp folder that holds its
// turn's id (<name>.turn): a clear leaves a folder whose turn still has a
// process (ClearIdleTemps). Beside, not in it, since the turn writes its
// own folder.
const turnSuffix = ".turn"

// maxTurnTempsTries is how many names a runner tries for its folder.
const maxTurnTempsTries = 10

// turnTempsName is the i'th name a runner's folder may have for the data
// folder whose real path is owner.
func turnTempsName(owner string, i int) string {
	name := turnTempsHash(owner)
	if i > 0 {
		name += "-" + strconv.Itoa(i)
	}
	return name
}

// turnTempsHash is a runner's short name: 8 hex digits of the SHA-256 of
// its data folder's real path. A test makes two collide.
var turnTempsHash = realHash

// realHash is 8 hex digits of the SHA-256 of owner.
func realHash(owner string) string {
	sum := sha256.Sum256([]byte(owner))
	return hex.EncodeToString(sum[:4])
}

// The runner's tree of turns' temp folders is pinned once and only ever
// stepped down from (review, 2026-12-21, the third round of findings about
// walking it by path, so the mechanism was replaced): the root and the
// runner's own folder are opened and checked once (pinRoot, pickIn) and
// held for the engine's life, and every later step starts from the held
// folder and goes down one name at a time (stepDown: Lstat the name, open
// it, check the folder opened is the one checked). No step joins a path or
// opens one from the top; the only paths this file opens are the root's
// own (openRootPath, rootUnchanged), and TestTurnTempNoPaths holds it to
// that. A link anywhere below the root is never followed: stepDown refuses
// it, and a removal takes it as itself.

// errTurnTemps is why the folder of turns' temp folders is not used: it, or
// its root, is a link, not a folder, someone else's, or open to others.
// Fixed wording.
var errTurnTemps = errors.New("the folder for turns' temp folders is a link, not a folder, someone else's, or open to others")

// ownInfo is whether fi is a folder of the runner's user's, not a link,
// closed to others.
func ownInfo(fi fs.FileInfo) bool {
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// openRootPath makes the root at path, 0700, if it is not there, and opens
// it, once it is checked a folder of the runner's user's, not a link,
// closed to others, and the folder opened is the one checked. The one place
// this file opens a path: the root's own.
func openRootPath(path string) (*os.Root, error) {
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, errTurnTemps
	}
	fi, err := os.Lstat(path)
	if err != nil || !ownInfo(fi) {
		return nil, errTurnTemps
	}
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, errTurnTemps
	}
	if got, err := r.Stat("."); err != nil || !os.SameFile(fi, got) {
		r.Close()
		return nil, errTurnTemps
	}
	return r, nil
}

// rootUnchanged is whether the root's path still names the folder held:
// not removed, not moved, not replaced by a link.
func rootUnchanged(path string, held *os.Root) bool {
	fi, err := os.Lstat(path)
	if err != nil || !ownInfo(fi) {
		return false
	}
	got, err := held.Stat(".")
	return err == nil && os.SameFile(fi, got)
}

// errNotOneName is a step that is not one name in its folder.
var errNotOneName = errors.New("not one name in its folder")

// stepDown opens name, one name in r, as an os.Root: once it is checked a
// folder, not a link, and the folder opened is the one checked. It answers
// what it checked too.
func stepDown(r *os.Root, name string) (*os.Root, fs.FileInfo, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, filepath.Separator) {
		return nil, nil, errNotOneName
	}
	fi, err := r.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return nil, nil, errTurnTemps
	}
	sub, err := r.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	if got, err := sub.Stat("."); err != nil || !os.SameFile(fi, got) {
		sub.Close()
		return nil, nil, errTurnTemps
	}
	return sub, fi, nil
}

// ownerOf is what the owner file in d says, when it is a file, not a link.
func ownerOf(d *os.Root) (string, bool) {
	fi, err := d.Lstat(ownerFile)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := d.ReadFile(ownerFile)
	return string(b), err == nil
}

// pickIn is the folder in root of the runner whose data folder's real path
// is owner, opened: in one pass over its names, a folder whose owner file
// names this runner wins wherever it is, so a free name before it (another
// runner's, gone since) is never taken while it owns one (review P2,
// 2026-12-21); with none, the first free name is made with the owner file.
// A name taken by something that is a link, not a folder, someone else's or
// open to others refuses: nothing is put beside a stand-in. A folder of
// another runner's is passed over.
func pickIn(root *os.Root, owner string) (*os.Root, string, error) {
	free := ""
	for i := range maxTurnTempsTries {
		name := turnTempsName(owner, i)
		if _, err := root.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			if free == "" {
				free = name
			}
			continue
		}
		d, fi, err := stepDown(root, name)
		if err != nil || !ownInfo(fi) {
			if d != nil {
				d.Close()
			}
			return nil, "", errTurnTemps
		}
		if got, ok := ownerOf(d); ok && got == owner {
			return d, name, nil
		}
		d.Close()
	}
	if free == "" || root.Mkdir(free, 0o700) != nil {
		return nil, "", errTurnTemps
	}
	pickStep()
	d, fi, err := stepDown(root, free)
	if err != nil {
		return nil, "", errTurnTemps
	}
	f, err := d.OpenFile(ownerFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, err = f.WriteString(owner)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil || !ownInfo(fi) {
		d.Close()
		return nil, "", errTurnTemps
	}
	return d, free, nil
}

// pickStep is called when pickIn has made a new folder and not yet written
// its owner file: a test checks the pin's lock is held there, so no other
// pick of this runner reads the folder before it names its owner.
var pickStep = func() {}

// TurnTempsFor is the runner's own folder in root for the runner whose data
// folder is data, as the runner picks it (pickIn): the folder whose owner
// file names data's real path, or else the first free name. It makes
// nothing. A test of a runner process finds the folder here.
//
// The real path is the same whether data is there yet or not (realOf): a
// test that works it out before the runner made its folder got /tmp/...
// where the runner got /private/tmp/..., so the two named different
// folders (found 2026-12-21, TestXProcTurnTempsOfARunner).
func TurnTempsFor(root, data string) string {
	root = rootPathOf(root)
	owner := realOf(data)
	r, err := os.OpenRoot(root)
	if err != nil {
		return filepath.Join(root, turnTempsName(owner, 0))
	}
	defer r.Close()
	free := ""
	for i := range maxTurnTempsTries {
		name := turnTempsName(owner, i)
		d, _, err := stepDown(r, name)
		if err != nil {
			if free == "" && errors.Is(err, fs.ErrNotExist) {
				free = name
			}
			continue
		}
		got, ok := ownerOf(d)
		d.Close()
		if ok && got == owner {
			return filepath.Join(root, name)
		}
	}
	if free == "" {
		free = turnTempsName(owner, 0)
	}
	return filepath.Join(root, free)
}

// PickTurnTemps makes the folder in root of the runner whose data folder is
// data, as the runner does at its start (pickIn), and answers its path. A
// test of a runner process makes the folder so, to plant what a crash left
// in it.
func PickTurnTemps(root, data string) (string, error) {
	if root == "" || data == "" {
		return "", errTurnTemps
	}
	root = rootPathOf(root)
	r, err := openRootPath(root)
	if err != nil {
		return "", err
	}
	defer r.Close()
	d, name, err := pickIn(r, realOf(data))
	if err != nil {
		return "", err
	}
	d.Close()
	return filepath.Join(root, name), nil
}

// realOf is p absolute, with every link on the way resolved as far as the
// disk has it, and the parts below that joined as written.
func realOf(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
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

// rootPathOf is root as the kernel names it, with its own last name as
// given: its parent's links resolved (realOf), never the root's own. A
// turn's TMPDIR, its wall's rule and its refusal note then name one path
// (found 2026-12-22: /var/folders/... as given, /private/var/folders/... in
// the note), and a root that is itself a link is still seen and refused
// (openRootPath; review P1, 2026-12-22: resolving the root whole took a
// link another user made at /tmp/ab-<uid>). Read again at each pin, so a
// parent that became a link since is resolved the same way.
func rootPathOf(root string) string {
	if root == "" {
		return ""
	}
	if a, err := filepath.Abs(root); err == nil {
		root = a
	}
	return filepath.Join(realOf(filepath.Dir(root)), filepath.Base(root))
}

// turnTemps is the engine's pinned tree of its walled turns' temp folders
// and its book of the live ones, by name in the runner's folder.
type turnTemps struct {
	mu   sync.Mutex
	root *os.Root // the root (Config.TurnTempRoot), held
	path string   // the root's path as it was pinned (rootPathOf)
	dir  *os.Root // the runner's own folder in it, held
	name string   // the runner's folder's name in the root
	live map[string]bool
}

// pinned answers the runner's folder, held, pinning it first if it is not
// (pinLocked). Each call checks the pin still stands: the root's path still
// names the root held, and the runner's name in it the folder held. One
// that does not is let go and picked again, with the same checks, so a
// /tmp cleaner that removed it costs nothing, and a link put in the place
// of either is refused, never followed. The handle stays open for the
// engine's life; a step in flight when it is let go fails, and leaves what
// it was removing for the next clear.
func (e *Engine) pinned() (*os.Root, error) {
	e.temps.mu.Lock()
	defer e.temps.mu.Unlock()
	return e.pinLocked()
}

func (e *Engine) pinLocked() (*os.Root, error) {
	t := &e.temps
	if t.dir != nil && rootUnchanged(t.path, t.root) {
		if fi, err := t.root.Lstat(t.name); err == nil && ownInfo(fi) {
			if got, err := t.dir.Stat("."); err == nil && os.SameFile(fi, got) {
				return t.dir, nil
			}
		}
	}
	e.unpinLocked()
	if e.cfg.TurnTempRoot == "" || e.cfg.TurnTempOwner == "" {
		return nil, errTurnTemps
	}
	path := rootPathOf(e.cfg.TurnTempRoot)
	root, err := openRootPath(path)
	if err != nil {
		return nil, err
	}
	d, name, err := pickIn(root, realOf(e.cfg.TurnTempOwner))
	if err != nil {
		root.Close()
		return nil, err
	}
	t.root, t.dir, t.name, t.path = root, d, name, path
	return d, nil
}

// unpinLocked lets the pinned tree go.
func (e *Engine) unpinLocked() {
	t := &e.temps
	if t.dir != nil {
		t.dir.Close()
	}
	if t.root != nil {
		t.root.Close()
	}
	t.root, t.dir, t.name, t.path = nil, nil, "", ""
}

// openTurnTemps pins the runner's folder (pinned) and answers its path.
func (e *Engine) openTurnTemps() (string, error) {
	if _, err := e.pinned(); err != nil {
		return "", err
	}
	return e.TurnTemps(), nil
}

// newTurnTemp makes turn's own temp folder in the runner's folder, with its
// turn file beside it, books it live, so ClearIdleTemps leaves it, and
// opens it as the turn's own (ownTemp). Under the pin's lock: two turns
// that start at once, after the runner's folder was removed, pick it once,
// together.
func (e *Engine) newTurnTemp(turn string) (*ownTemp, error) {
	e.temps.mu.Lock()
	defer e.temps.mu.Unlock()
	d, err := e.pinLocked()
	if err != nil {
		return nil, err
	}
	base := filepath.Join(e.temps.path, e.temps.name)
	for range 8 {
		name := randomHex(4)
		if e.temps.live[name] {
			continue
		}
		err := d.Mkdir(name, 0o700)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, errTurnTemps
		}
		if e.temps.live == nil {
			e.temps.live = map[string]bool{}
		}
		e.temps.live[name] = true
		t := &ownTemp{path: filepath.Join(base, name), name: name, rootPath: e.temps.path, runner: e.temps.name}
		var werr error
		if t.root, werr = e.temps.root.OpenRoot("."); werr == nil {
			t.parent, werr = d.OpenRoot(".")
		}
		if werr == nil {
			if werr = t.parent.WriteFile(name+turnSuffix, []byte(turn), 0o600); werr == nil {
				t.own, _, werr = stepDown(t.parent, name)
			}
		}
		if werr != nil {
			t.close(e.cfg.Logf)
			_ = d.Remove(name)
			delete(e.temps.live, name)
			return nil, errTurnTemps
		}
		return t, nil
	}
	return nil, errTurnTemps
}

// endTurnTemp removes a turn's temp folder, with what the turn left in it,
// and its turn file, from the runner's folder of the turn's start, by the
// handle the turn holds, never the engine's pin; books it ended; and closes
// the turn's handles. nil is none.
func (e *Engine) endTurnTemp(t *ownTemp) {
	if t == nil {
		return
	}
	t.close(e.cfg.Logf) // outside the pin's lock: a big tree takes its time
	e.temps.mu.Lock()
	delete(e.temps.live, t.name)
	e.temps.mu.Unlock()
}

// close removes the turn's folder and its turn file through the turn's own
// handle on its runner's folder, and closes both handles.
func (t *ownTemp) close(logf func(string, ...any)) {
	if t.own != nil {
		t.own.Close()
		t.own = nil
	}
	if t.parent != nil {
		_ = removeIn(t.parent, t.name, logf)
		_ = t.parent.Remove(t.name + turnSuffix)
		t.parent.Close()
		t.parent = nil
	}
	if t.root != nil {
		t.root.Close()
		t.root = nil
	}
}

// TurnTemps is the path of the runner's folder of its walled turns' temp
// folders, for a turn's TMPDIR and the storage report. "" is none pinned.
func (e *Engine) TurnTemps() string {
	e.temps.mu.Lock()
	defer e.temps.mu.Unlock()
	if e.temps.dir == nil {
		return ""
	}
	return filepath.Join(e.temps.path, e.temps.name)
}

// heldFolder answers a new handle on a turn's own temp folder, from the
// handle the turn holds (ownTemp.open).
type heldFolder func() (*os.Root, error)

// openUnder opens sub, one name in a folder, as an os.Root: with held, the
// turn's own temp folder from the handle the turn opened at its start
// (ownTemp), so a turn's tools and login folders are made where its TMPDIR
// and its wall name, never in a folder picked since, and nothing makes the
// turn's folder again (review P2, 2026-12-21); a folder gone fails. Without
// held, base is a folder of the runner's no turn writes, opened by its path
// (openSub).
func openUnder(base string, held heldFolder, sub string, create bool) (*os.Root, error) {
	if held == nil {
		return openSub(base, sub, create)
	}
	return held()
}

// ownTemp is a walled turn's own temp folder, opened once at its start: the
// runner's folder as it was then (parent) and the turn's folder in it
// (own), both the turn's own handles, closed by its end (endTurnTemp).
// Every later step of the turn goes through them, never the engine's pin:
// a pin picked again mid-turn (its folder removed or replaced) changes
// nothing for a turn already running, and closes no handle it holds.
type ownTemp struct {
	path     string // its TMPDIR
	name     string // its name in the runner's folder
	rootPath string // the root's path, which its TMPDIR goes through
	runner   string // the runner's folder's name in the root
	root     *os.Root
	parent   *os.Root
	own      *os.Root
}

// turnTempMade is called when a walled turn's temp folder is made, before
// anything is put in it: a test removes the root there.
var turnTempMade = func() {}

// errTempGone is a turn's temp folder no longer in its runner's folder.
// Fixed wording.
var errTempGone = errors.New("the turn's temp folder is gone")

// sameAt is whether name in r is the folder held is opened on, not a link.
func sameAt(r *os.Root, name string, held *os.Root) bool {
	fi, err := r.Lstat(name)
	if err != nil || fi.Mode()&fs.ModeSymlink != 0 {
		return false
	}
	got, err := held.Stat(".")
	return err == nil && os.SameFile(fi, got)
}

// pathOf is the folder's path, "" for none.
func (t *ownTemp) pathOf() string {
	if t == nil {
		return ""
	}
	return t.path
}

// open answers a new handle on the turn's folder, once its TMPDIR still
// leads to it: the root's path names the root of the turn's start, the
// runner's name in it that runner's folder, and the turn's name in that
// the folder the turn holds. A folder removed, moved or replaced on the way
// fails, with errTempGone.
func (t *ownTemp) open() (*os.Root, error) {
	if t == nil || t.own == nil || !rootUnchanged(t.rootPath, t.root) ||
		!sameAt(t.root, t.runner, t.parent) || !sameAt(t.parent, t.name, t.own) {
		return nil, errTempGone
	}
	r, err := t.own.OpenRoot(".")
	if err != nil {
		return nil, errTempGone
	}
	return r, nil
}

// Measure is called with each file and folder a walk of turns' temp
// folders finds: it answers the bytes to count for it and, for a folder,
// whether to walk into it.
type Measure func(fi fs.FileInfo) (bytes int64, descend bool)

// TurnTempBytes is what the runner's folder holds for turns, by m: each
// turn's folder with what it holds, and its turn file; never the folder's
// own owner file, which is the runner's, not a turn's (found 2026-12-21:
// its block showed as 4096 bytes of temps with no copy open). Walked from
// the held folder down, one name at a time.
func (e *Engine) TurnTempBytes(m Measure) int64 {
	d, err := e.pinned()
	if err != nil {
		return 0
	}
	ents, err := readRoot(d)
	if err != nil {
		return 0
	}
	var n int64
	for _, ent := range ents {
		if ent.Name() != ownerFile {
			n += walkIn(d, ent.Name(), m)
		}
	}
	return n
}

// walkIn is what name in r holds, by m, stepping down one name at a time.
func walkIn(r *os.Root, name string, m Measure) int64 {
	fi, err := r.Lstat(name)
	if err != nil {
		return 0
	}
	n, down := m(fi)
	if !down || !fi.IsDir() {
		return n
	}
	sub, _, err := stepDown(r, name)
	if err != nil {
		return n
	}
	defer sub.Close()
	ents, err := readRoot(sub)
	if err != nil {
		return n
	}
	for _, ent := range ents {
		n += walkIn(sub, ent.Name(), m)
	}
	return n
}

// ClearIdleTemps removes each turn's temp folder in the runner's folder that
// no live turn of this engine holds and whose turn no process carries any
// more: at New, what a crash left; after each process sweep, what it let go
// (runner/procsweep.go); when the disk is tight (runner/disk.go), what a
// turn's end could not remove. Only the runner's own folder is read, from
// its held handle down (stepDown), never another runner's in the root, and
// a link in it is removed, never followed. m, when set, measures each
// entry before it goes; ClearIdleTemps answers the sum of those removed
// whole, never one whose removal failed (review P3, 2026-12-21).
//
// A process of a turn of a crashed runner may still run, and write its
// folder, until the sweep stops it: its folder stays until then (review P1,
// 2026-12-21), whichever source the sweep knows the process by (LiveTurns).
// When the tagged processes or the saved trees cannot be read, nothing is
// cleared this round: one source alone may miss a live turn.
//
// The folder is listed before each entry is checked live: a turn books its
// name when it makes the folder, under the pin's lock, so an entry listed
// is either booked live or left over, and a name left over is never drawn
// again while it is there (newTurnTemp's exclusive mkdir).
func (e *Engine) ClearIdleTemps(m Measure) int64 {
	d, err := e.pinned()
	if err != nil {
		return 0
	}
	ents, err := readRoot(d)
	if err != nil {
		return 0
	}
	ps, err := proctag.List()
	if err != nil {
		return 0
	}
	saved, err := e.savedTreesChecked()
	if err != nil {
		e.cfg.Logf("run.temp_clear skipped=%q", "the saved process trees could not be read")
		return 0
	}
	running := map[string]bool{}
	for _, t := range LiveTurns(ps, saved) {
		running[t] = true
	}
	names := map[string]bool{}
	for _, ent := range ents {
		names[ent.Name()] = true
	}
	var n int64
	for _, ent := range ents {
		name := ent.Name()
		if name == ownerFile {
			continue
		}
		if t, ok := strings.CutSuffix(name, turnSuffix); ok {
			if !names[t] { // its folder went: a turn file alone
				_ = d.Remove(name)
			}
			continue
		}
		e.temps.mu.Lock()
		live := e.temps.live[name]
		e.temps.mu.Unlock()
		if live {
			continue
		}
		if b, err := d.ReadFile(name + turnSuffix); err == nil && running[string(b)] {
			e.cfg.Logf("run.temp_kept name=%s reason=%s", name, "its turn still has a process")
			continue
		}
		var size int64
		if m != nil {
			size = walkIn(d, name, m) // measured before it goes, counted once it went
		}
		if err := removeIn(d, name, e.cfg.Logf); err != nil {
			e.cfg.Logf("run.temp_clear failed=%q", "a turn's temp folder could not be removed")
			continue
		}
		n += size
		_ = d.Remove(name + turnSuffix)
		e.cfg.Logf("run.temp_cleared name=%s", name)
	}
	return n
}

// closeTurnTemps, as the engine stops, removes the runner's folder when it
// holds only its owner file: the owner file through the held folder, then
// the folder by its one name through the held root, once that name still
// is the held folder. A runner leaves no folder of its own in the root
// once its turns have ended; one that holds a turn's, a crash's or a
// process's leftover stays, for the next start. The pin is let go.
func (e *Engine) closeTurnTemps() {
	e.temps.mu.Lock()
	defer e.temps.mu.Unlock()
	t := &e.temps
	if t.dir == nil {
		return
	}
	defer e.unpinLocked()
	ents, err := readRoot(t.dir)
	if err != nil || len(ents) != 1 || ents[0].Name() != ownerFile {
		return
	}
	fi, err := t.root.Lstat(t.name)
	if err != nil {
		return
	}
	if got, err := t.dir.Stat("."); err != nil || !os.SameFile(fi, got) {
		return // the name is not the held folder any more: it is left alone
	}
	if t.dir.Remove(ownerFile) == nil {
		_ = t.root.Remove(t.name) // an empty folder only
	}
}

// LiveTurns is every turn some process still runs for, by each source the
// runner's process sweep reads (runner/procsweep.go), in the order found: a
// tagged process's own turn and the turns it runs inside (proctag.Within),
// then each saved tree's turn (SavedTrees), which alone sees Apple's own
// programs on macOS. The sweep and a clear of turns' temp folders ask this
// one function, so they agree on which turns still run (review P2,
// 2026-12-21: the clear read the tags only).
func LiveTurns(ps []proctag.Proc, saved []*SavedTree) []string {
	seen := map[string]bool{}
	var turns []string
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			turns = append(turns, t)
		}
	}
	for _, p := range ps {
		add(p.Turn)
		for _, t := range p.Within {
			add(t)
		}
	}
	for _, s := range saved {
		add(s.Turn)
	}
	return turns
}

// readRoot lists the folder r is opened on.
func readRoot(r *os.Root) ([]fs.DirEntry, error) {
	f, err := r.Open(".")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.ReadDir(-1)
}

// removeIn removes name in r with what it holds. A folder it cannot empty,
// read-only as a module cache is, is made its owner's to write first, each
// by its own handle (openUp), and removed again. Every step goes through r
// and the handles below it, one name at a time, so none leaves it: a link
// swapped in for a folder mid-way is refused (stepDown), never followed
// out (review P1, 2026-12-21: os.Chmod by path after a walk followed a link
// put in between). logf, when set, says what was left.
func removeIn(r *os.Root, name string, logf func(string, ...any)) error {
	if err := r.RemoveAll(name); err == nil {
		return nil
	}
	openUp(r, name, logf)
	return r.RemoveAll(name)
}

// removeStep is called with each folder's name before openUp opens it: a
// test swaps a link in there.
var removeStep = func(string) {}

// openUp makes the folder name in r, and every folder in it, writable by
// its owner, each by a handle of its own (stepDown). One no handle opens, as
// a folder with no read or search mode, is made its owner's by its name in r
// first: Root.Chmod follows a link only inside r, so a link swapped in for it
// changes the mode of something else in r, at most. One that still cannot be
// opened is left as it is and logged.
func openUp(r *os.Root, name string, logf func(string, ...any)) {
	fi, err := r.Lstat(name)
	if err != nil || !fi.IsDir() {
		return // a file or a link: removed as itself
	}
	removeStep(name)
	sub, _, err := stepDown(r, name)
	if errors.Is(err, fs.ErrPermission) {
		_ = r.Chmod(name, 0o700)
		sub, _, err = stepDown(r, name)
	}
	if err != nil {
		if logf != nil {
			logf("run.temp_left reason=%q", "a folder in a turn's temp folder could not be opened")
		}
		return
	}
	defer sub.Close()
	if again, err := r.Lstat(name); err != nil || !os.SameFile(fi, again) {
		return
	}
	_ = sub.Chmod(".", 0o700)
	ents, err := readRoot(sub)
	if err != nil {
		return
	}
	for _, ent := range ents {
		if ent.IsDir() {
			openUp(sub, ent.Name(), logf)
		}
	}
}
