package wall

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// ErrUnprotected is why a wall is not started: under the settings it was
// about to hand srt, a protected path could be written. Fixed wording.
var ErrUnprotected = errors.New("wall: under its settings a protected folder could be written, so the wall was not started")

// Protected is what Check holds a wall's settings to.
type Protected struct {
	// Whole are folders nothing in the wall writes, whole: the wall's own
	// files and the folder of tools bundles.
	Whole []string
	// Ours are AgentBus's own folders a turn works in (the work folder):
	// nothing in them is writable or readable but the turn's own folders,
	// down the tree.
	Ours []string
	// Data are AgentBus's folders no turn reaches (Spec.Data): neither
	// writable nor readable, each whole.
	Data []string
	// Turn are the turn's copy, first, and the folders it keeps; Read the
	// folders in Ours it reads but never writes (Spec.Read).
	Turn, Read []string
	// State are the agent CLIs' state paths the turn may write (Spec.State).
	State []Rooted
	// Home is the HOME the wall's Node.js reads (Spec.Home).
	Home string
}

// Check is the one check of a wall's final settings, before srt starts,
// whatever built them (found in review 2026-11-28: three rounds of findings
// in how the write list was built). It reads the settings from the very
// bytes srt is handed, accepts only the exact shape the builder makes
// (exact, in shape.go), and refuses unless the turn can write only what the
// rule names, by real paths:
//
//   - Every allowed write is the turn's own (p.Turn), a state path of
//     p.State (none with a link below its folder), or the machine's own
//     (machineWrites). Nothing else is on the list. Each is asked of the
//     path itself, as it is now, never of a second listing of the files a
//     pattern matches (allowedWrite).
//   - The turn's own folders are never the home or a folder above it, but
//     for a session's home in Ours: the person's home is never a turn's.
//   - srt's own writes (srtOwnWrites: /tmp/claude, ~/.npm/_logs,
//     ~/.claude/debug) are refused.
//   - Whole: no path in one is writable, and no allowed write is in one.
//   - Data: each neither writable nor readable, whole, and no allowed
//     write is in one (found in review 2026-11-30).
//   - Ours: an allowed write in one is the turn's own, spelled there,
//     reached through folders, not links: a link would make a protected
//     folder look like the turn's own. Nothing in it is readable but the
//     turn's own and Read, walked down the tree without following links; a
//     folder that cannot be listed refuses (found 2026-11-30: the owner's
//     token was readable from a Copy turn).
//   - Reads opened again (allowRead) are each the turn's own or Read, in
//     Ours, spelled there. srt reads one back inside a hidden folder, never
//     inside a hidden entry within it; a hidden entry that is an opened one
//     refuses, since which wins is srt's to say. An opened read makes what
//     is below it readable but for a hidden entry inside it (a login file
//     in a session's home).
//   - srt's own programs (Tools, Linux) are outside the copy and every
//     folder of AgentBus's, by their real paths: srt runs them before the
//     wall is there, so one the turn could have written would run with no
//     wall (found in review 2026-11-29, t_d30bb016c76d34ec).
func Check(settings []byte, p Protected) error {
	allow, deny, hidden, opened, _, tools, err := exact(settings)
	if err != nil {
		return err
	}
	outside := append(append([]string{}, p.Ours...), p.Data...)
	if len(p.Turn) > 0 {
		outside = append(outside, p.Turn[0])
	}
	for _, t := range tools {
		rt := resolved(t)
		for _, o := range outside {
			if under(rt, []string{resolved(o)}) {
				return ErrUnprotected
			}
		}
	}
	for _, w := range append(append([]string{}, p.Whole...), p.Ours...) {
		if err := plain(resolved(w)); err != nil {
			return err
		}
	}
	// The allow-list names only what the rule gives the turn. The turn's
	// own folders are plain names: only a state path may be a pattern.
	named := map[string]bool{}
	for _, t := range p.Turn {
		rt := resolved(t)
		if err := plain(rt); err != nil {
			return err
		}
		named[rt] = true
	}
	state := append(append([]Rooted{}, p.State...), machineWrites()...)
	for _, a := range allow {
		if !named[a] && !allowedWrite(a, state) {
			return ErrUnprotected
		}
	}
	// srt allows its own writes besides the list (srtOwnWrites): what is
	// writable is either, but for what denyWrite refuses.
	granted := append(append([]string{}, allow...), srtOwnWrites(p.Home)...)
	writable := func(x string) bool { return covered(x, granted) && !under(x, deny) }
	readable, err := readRule(hidden, opened)
	if err != nil {
		return err
	}
	// reaches says something in dir is writable: dir itself, or an allowed
	// write inside it.
	reaches := func(dir string) bool {
		if writable(dir) {
			return true
		}
		for _, a := range allow {
			if within(a, dir) {
				return true
			}
		}
		return false
	}
	for _, o := range srtOwnWrites(p.Home) {
		if writable(o) {
			return ErrUnprotected
		}
	}
	if p.Home != "" {
		home := resolved(p.Home)
		for _, t := range p.Turn {
			rt := resolved(t)
			if (rt == home || within(home, rt)) && !inAny(rt, p.Ours) {
				return ErrUnprotected
			}
		}
	}
	for _, w := range p.Whole {
		if reaches(resolved(w)) {
			return ErrUnprotected
		}
	}
	for _, d := range p.Data {
		rd := resolved(d)
		if err := plain(rd); err != nil {
			return err
		}
		if reaches(rd) || readable(rd) {
			return ErrUnprotected
		}
	}
	ownReal, err := spelled(p.Turn, p.Ours)
	if err != nil {
		return err
	}
	readReal, err := spelled(p.Read, p.Ours)
	if err != nil {
		return err
	}
	for _, a := range allow {
		if inAny(a, p.Ours) && !slicesHas(ownReal, a) {
			return ErrUnprotected
		}
	}
	for _, o := range opened {
		if !inAny(o, p.Ours) || (!slicesHas(ownReal, o) && !slicesHas(readReal, o)) {
			return ErrUnprotected
		}
	}
	if err := closed(p.Ours, writable, ownReal); err != nil {
		return err
	}
	return closed(p.Ours, readable, append(ownReal, readReal...))
}

// Reads says what a process in a wall with these settings may read, by real
// path, by the rule Check holds them to. Settings not of the builder's
// shape are an error.
func Reads(settings []byte) (func(path string) bool, error) {
	_, _, hidden, opened, _, _, err := exact(settings)
	if err != nil {
		return nil, err
	}
	return readRule(hidden, opened)
}

// readRule says what a wall with these hidden and opened reads lets be read:
// a path under no hidden entry, or under an opened one and under no hidden
// entry inside an opened one (srt lays such a deny after the read it is in,
// on macOS and Linux both). A hidden entry that is itself an opened one is
// ErrUnprotected: which wins is srt's to say.
func readRule(hidden, opened []string) (func(string) bool, error) {
	var nested []string
	for _, h := range hidden {
		for _, o := range opened {
			if h == o {
				return nil, ErrUnprotected
			}
			if within(h, o) {
				nested = append(nested, h)
			}
		}
	}
	return func(x string) bool {
		return !under(x, hidden) || (under(x, opened) && !under(x, nested))
	}, nil
}

// covered says p is writable by one of allow: at or inside a plain entry,
// or, for a pattern entry, at or inside a name in its folder that the
// pattern matches (as srt's Seatbelt regex reads it, which takes in what is
// below the name too).
func covered(p string, allow []string) bool {
	for _, a := range allow {
		if !isPattern(a) {
			if p == a || within(p, a) {
				return true
			}
			continue
		}
		dir := filepath.Dir(a)
		if !within(p, dir) {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimPrefix(p, strings.TrimSuffix(dir, "/")+"/"), "/")
		if ok, _ := filepath.Match(filepath.Base(a), first); ok {
			return true
		}
	}
	return false
}

// inAny says p, a real path, is one of dirs by real path or inside one.
func inAny(p string, dirs []string) bool {
	for _, d := range dirs {
		if under(p, []string{resolved(d)}) {
			return true
		}
	}
	return false
}

func slicesHas(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// spelled is each of dirs by its real path, spelled in ours (Check).
func spelled(dirs, ours []string) ([]string, error) {
	var out []string
	for _, k := range dirs {
		r := resolved(k)
		for _, p := range ours {
			if r == resolved(p) || within(r, resolved(p)) {
				if !spelledIn(k, p, r) {
					return nil, ErrUnprotected
				}
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// closed is Check's walk of ours under open (writable, or readable), with
// kept the folders left open in it.
func closed(ours []string, open func(string) bool, kept []string) error {
	isKept := func(p string) bool {
		for _, k := range kept {
			if k == p {
				return true
			}
		}
		return false
	}
	holdsKept := func(p string) bool {
		for _, k := range kept {
			if within(k, p) {
				return true
			}
		}
		return false
	}
	var walk func(p string, top bool) error
	walk = func(p string, top bool) error {
		if !open(p) || (!top && isKept(p)) {
			return nil
		}
		fi, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) && !top {
			return nil // gone since it was listed
		}
		if err != nil || !fi.IsDir() || !holdsKept(p) {
			return ErrUnprotected
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return ErrUnprotected
		}
		for _, e := range entries {
			if err := walk(filepath.Join(p, e.Name()), false); err != nil {
				return err
			}
		}
		return nil
	}
	for _, p := range ours {
		rp := resolved(p)
		if _, err := os.Lstat(rp); errors.Is(err, os.ErrNotExist) {
			// Not there: only a deny keeps it from being made.
			if open(rp) {
				return ErrUnprotected
			}
			continue
		}
		if err := walk(rp, true); err != nil {
			return err
		}
	}
	return nil
}

// under says p is one of dirs or inside one, as srt matches a literal path.
func under(p string, dirs []string) bool {
	for _, d := range dirs {
		if p == d || within(p, d) {
			return true
		}
	}
	return false
}

// spelledIn says k, whose real path r is in the protected folder p, is
// spelled inside p and reached from it through folders only: r is p's real
// path joined with k's path in p, and no folder on the way is a link.
func spelledIn(k, p, r string) bool {
	k, root := abs(k), resolved(p)
	var rel string
	switch {
	case k == abs(p) || k == root:
		return r == root
	case within(k, abs(p)):
		rel = strings.TrimPrefix(k, strings.TrimSuffix(abs(p), "/")+"/")
	case within(k, root):
		rel = strings.TrimPrefix(k, strings.TrimSuffix(root, "/")+"/")
	default:
		return false
	}
	at := root
	for _, part := range strings.Split(rel, "/") {
		at = filepath.Join(at, part)
		fi, err := os.Lstat(at)
		if errors.Is(err, os.ErrNotExist) {
			return filepath.Join(root, rel) == r
		}
		if err != nil || !fi.IsDir() {
			return false
		}
	}
	return at == r
}
