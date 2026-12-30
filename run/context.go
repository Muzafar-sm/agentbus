package run

// What every turn is given besides the person's words, whatever its harness:
// the folder's AGENTS.md, the instructions, and for an asked agent who asked
// it. Each goes through the harness's own instruction flag (harness.Turn.Hint),
// never into the prompt. A file the harness reads by itself is not given
// again (harness.Harness.Native).
//
// And where it runs: with Config.Homes set, each session's turns run in a
// home of their own, made empty at the session's first turn and kept for its
// next ones, so a turn sees nothing of the runner user's home or of another
// session's. A session started before homes were on keeps the service's own.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/homefiles"
	"github.com/staysup/agentbus/notice"
)

// FolderDoc is the file of a turn's folder every turn is given.
const FolderDoc = "AGENTS.md"

// MaxFolderDoc bounds what a turn is given of FolderDoc, in bytes. The rest
// stays in the file, and the turn is told so.
const MaxFolderDoc = 32 << 10

// folderDoc is the folder's AGENTS.md as text for a turn of h, or "" when the
// folder has none or h reads it by itself. Only the folder is read: a symlink
// that leads out of it gives nothing. why, for the service log, says why a
// file that is there was left out.
func folderDoc(h harness.Harness, folder string) (text, why string) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return "", ""
	}
	defer root.Close()
	if _, err := root.Stat(FolderDoc); err != nil {
		return "", ""
	}
	// Never a wait: a named pipe there is refused, not read.
	f, err := harness.OpenFile(root, FolderDoc)
	if err != nil {
		return "", "not_a_file"
	}
	defer f.Close()
	if h.Native(root, FolderDoc) {
		return "", ""
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxFolderDoc+1))
	if err != nil {
		return "", "unreadable"
	}
	cut := len(b) > MaxFolderDoc
	if cut {
		b = b[:MaxFolderDoc]
	}
	// It goes on a command line: no NUL byte, and UTF-8 only, which also
	// drops a character the cut split.
	text = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(string(b), ""), "\x00", ""))
	if text == "" {
		return "", ""
	}
	text = "The " + FolderDoc + " of your working folder:\n\n" + text
	if cut {
		text += "\n\n(" + FolderDoc + " goes on past 32 KiB; read the file for the rest.)"
	}
	return text, ""
}

// contextText is a piece of a turn's context as the agent gets it: a notice of
// AgentBus's, or "" for a piece there is nothing of.
func contextText(s string) string { return notice.Of(notice.Context, s) }

// addedContext is the context.added pieces of a turn's hint: the folder's
// AGENTS.md, the instructions, and who asked, in the order joinText joins them. A part that is empty is not given, so it is
// not listed.
func addedContext(doc, instructions, asked string) []event.Added {
	var out []event.Added
	for _, p := range []event.Added{{Kind: event.AddedAgentsMD, Text: doc}, {Kind: event.AddedInstructions, Text: instructions},
		{Kind: event.AddedAskedBy, Text: asked}} {
		if p.Text != "" {
			p.Bytes = len(p.Text)
			out = append(out, p)
		}
	}
	return out
}

// joinText joins the parts that are not empty, with a blank line between.
func joinText(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "\n\n")
}

// homeVars are the variables that point a program at a folder of the
// runner user's home. A turn in a home of its own goes without them, so each
// falls back under its HOME. One list with a home login's pins.
var homeVars = harness.HomeVars

// home returns env with a turn of h pointed at session's home: HOME, and h's
// own config variable at its config folder there (harness.Info.ConfigEnv).
// A session's first turn makes the home (first); made says this call made
// it, so a turn that then does not start removes it. A next turn of a session
// that has no home, one started before homes were on, gets env as it is: its
// vendor's transcript is in the service's own home, and its resume needs it.
func (e *Engine) home(session string, first bool, h harness.Harness, env []string) (out []string, made bool, err error) {
	dir, ok := e.ownHome(session)
	if !ok {
		if !first {
			return env, false, nil
		}
		// Mkdir, not MkdirAll: a name made there since ownHome looked is
		// refused, never used. made is set only once this call made the
		// folder: a home already there (one ownHome refused on a passing
		// Lstat error of its record) is not this turn's to remove when the
		// turn does not start (Agy's review, 12-22, P3).
		if err := os.MkdirAll(e.cfg.Homes, 0o700); err != nil {
			return nil, false, err
		}
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, false, err
		}
		made = true
		if e.cfg.HomesMade != "" {
			if err := os.MkdirAll(e.cfg.HomesMade, 0o700); err != nil {
				return nil, made, err
			}
			// A new home's record lists no home_files yet (grantsRecord).
			if err := homefiles.StartRecord(filepath.Join(e.cfg.HomesMade, session)); err != nil {
				return nil, made, err
			}
		}
	}
	set := []string{"HOME=" + dir}
	if i := h.Info(); i.ConfigEnv != "" {
		conf := filepath.Join(dir, i.ConfigDir)
		if err := os.MkdirAll(conf, 0o700); err != nil {
			return nil, made, err
		}
		set = append(set, i.ConfigEnv+"="+conf)
	}
	out = slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(homeVars, k)
	})
	return setEnv(out, set), made, nil
}

// ownHome is session's home in Homes, and whether a turn may use it: it is
// a folder there that this runner made, by its record in HomesMade. A Copy
// turn's wall leaves new names in Homes writable (srt cannot allow a folder
// inside a denied one), so a turn could make another session's home before
// it is made, with a shell's startup file in it. One there without a record
// is removed and never used (found in review 2026-12-01), and so is one
// whose record is a link or anything but a regular file: the runner makes
// its records as files, so it did not make that one. With no HomesMade,
// every folder there is used, as before.
func (e *Engine) ownHome(session string) (string, bool) {
	dir := filepath.Join(e.cfg.Homes, session)
	fi, err := os.Lstat(dir)
	if err != nil {
		return dir, false
	}
	if e.cfg.HomesMade != "" {
		rec, err := os.Lstat(filepath.Join(e.cfg.HomesMade, session))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return dir, false
		}
		if err != nil || !rec.Mode().IsRegular() {
			_ = e.RemoveHome(session)
			return dir, false
		}
	}
	return dir, fi.IsDir()
}

// RemoveHome removes session's home, with everything its turns left in it.
// The engine calls it for a home it just made for a turn that did not start,
// and for a folder in Homes it did not make (ownHome); the runner calls it only
// for a session control recorded as archived (runner.TestOnlyReclaimRemoves). A service without homes, or a session
// that has none, has nothing to remove.
func (e *Engine) RemoveHome(session string) error {
	if e.cfg.Homes == "" || !SessionShape.MatchString(session) {
		return nil
	}
	dir := filepath.Join(e.cfg.Homes, session)
	_ = os.Remove(e.grantsRecord(session))
	// A read-only folder, as a module cache a turn filled has, keeps what
	// it holds until it may be written (removeTree).
	return removeTree(dir)
}

// linkHome links each of links, files of the person's home (realHome),
// relative to it, into home, a session's own home, at the same place: the
// tool reads its login through the link, and the person's file stays the
// one copy (harness.Info.HomeLinks). The wall refuses a write through a
// link, since the person's home is on no list. A link already there to the
// same file is kept; anything else at that name goes first. Each step is
// made through an os.Root opened at home, so a link a turn put on the way
// (a .gemini that points elsewhere) is never followed out of the home. A
// file the person does not have is not linked.
func linkHome(home, realHome string, links []string) error {
	if len(links) == 0 {
		return nil
	}
	if !filepath.IsAbs(realHome) {
		return errors.New("run: no home to link from")
	}
	r, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer r.Close()
	return linkIn(r, ".", realHome, links)
}

// linkIn links each of links, relative to realHome, into dir, a folder of r
// (linkHome): every step goes through r, so a link on the way out of r is
// never followed.
func linkIn(r *os.Root, dir, realHome string, links []string) error {
	for _, l := range links {
		target, rel := filepath.Join(realHome, l), filepath.Join(dir, l)
		if _, err := os.Lstat(target); err != nil {
			continue
		}
		if got, err := r.Readlink(rel); err == nil && got == target {
			continue
		}
		if err := r.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
			return err
		}
		if err := r.RemoveAll(rel); err != nil {
			return err
		}
		if err := r.Symlink(target, rel); err != nil {
			return err
		}
	}
	return nil
}

// removeTree is os.RemoveAll that also removes what a read-only folder
// holds, as a module cache a turn filled has (removeIn), through an os.Root
// on dir's parent. A link is removed, never followed.
func removeTree(dir string) error {
	r, err := os.OpenRoot(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer r.Close()
	return removeIn(r, filepath.Base(dir), nil)
}
