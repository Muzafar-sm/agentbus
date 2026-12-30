package wall

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A codex that starts or ends while another turn's wall is built, where srt
// reads no patterns (Linux), so Codex's logs_*.sqlite* go in as the files
// there. The change is made between the settings and the check of them, for
// certain: both ask for the machine's writes, the check before it looks at
// any path. A file that has gone refused the wall, and the turn ended failed
// (#506). One made since is on no list, so the wall starts and refuses
// writes to it. A name that is now a folder or a link refuses the wall.
func TestAStateFileThatChangesWhileAWallIsBuilt(t *testing.T) {
	noMachine(t)
	was := writePatterns
	t.Cleanup(func() { writePatterns = was })
	writePatterns = false
	for _, c := range []struct {
		name   string
		change func(codex string) error
		want   error
	}{
		{"gone", func(d string) error { return os.Remove(filepath.Join(d, "logs_2.sqlite-wal")) }, nil},
		{"new", func(d string) error { return os.WriteFile(filepath.Join(d, "logs_3.sqlite"), nil, 0o600) }, nil},
		{"now a folder", func(d string) error {
			p := filepath.Join(d, "logs_2.sqlite-wal")
			return errors.Join(os.Remove(p), os.Mkdir(p, 0o700))
		}, ErrUnprotected},
		{"now a link", func(d string) error {
			p := filepath.Join(d, "logs_2.sqlite-wal")
			return errors.Join(os.Remove(p), os.Symlink(filepath.Join(d, "auth.json"), p))
		}, ErrUnprotected},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := realTemp(t)
			mkdirs(t, root, "copy", "codex")
			codex := filepath.Join(root, "codex")
			for _, f := range []string{"auth.json", "logs_2.sqlite", "logs_2.sqlite-wal"} {
				if err := os.WriteFile(filepath.Join(codex, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			asked := 0
			machineWrites = func() []Rooted {
				if asked++; asked == 2 {
					if err := c.change(codex); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			w := Wall{Node: "node", Lib: "lib"}
			if linuxTools {
				w.Tools = &Tools{Bwrap: "/usr/bin/bwrap", Socat: "/usr/bin/socat", Rg: "/usr/bin/rg"}
			}
			s := Spec{Level: Copy, Dir: filepath.Join(root, "copy"), State: []Rooted{{Root: codex, Rel: "logs_*.sqlite*"}}}
			args, _, err := w.Command(filepath.Join(root, "wall"), s, []string{"sh"})
			if asked != 2 {
				t.Fatalf("the machine's writes were asked for %d times, want 2: the change was not made between", asked)
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("the wall: %v, want %v", err, c.want)
			}
			if err != nil {
				return
			}
			b, err := os.ReadFile(args[3])
			if err != nil {
				t.Fatal(err)
			}
			var set struct {
				Filesystem struct{ AllowWrite []string }
			}
			if err := json.Unmarshal(b, &set); err != nil {
				t.Fatal(err)
			}
			want := []string{s.Dir, filepath.Join(codex, "logs_2.sqlite"), filepath.Join(codex, "logs_2.sqlite-wal")}
			if !slices.Equal(set.Filesystem.AllowWrite, want) {
				t.Errorf("the wall may write %q, want the one listing's %q", set.Filesystem.AllowWrite, want)
			}
		})
	}
}

// The check takes no write on the builder's word: beside one a state pattern
// gives, a list that names anything else is refused, there or not.
func TestCheckRefusesAWriteNoPatternGives(t *testing.T) {
	noMachine(t)
	was := writePatterns
	t.Cleanup(func() { writePatterns = was })
	writePatterns = false
	root := realTemp(t)
	mkdirs(t, root, "copy", "codex/logs_9.sqlite", "real", "other")
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "codex/linked")); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"codex/logs_2.sqlite", "codex/auth.json", "codex/logs_9.sqlite/logs_1.sqlite", "other/logs_2.sqlite", "real/logs_2.sqlite"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	at := func(p string) string { return filepath.Join(root, p) }
	p := Protected{Turn: []string{at("copy")}, State: []Rooted{
		{Root: at("codex"), Rel: "logs_*.sqlite*"}, {Root: at("codex"), Rel: "linked/logs_*.sqlite*"}}}
	for _, good := range []string{"codex/logs_2.sqlite", "codex/logs_2.sqlite-shm"} {
		if err := Check(settingsOf(t, at("copy"), at(good)), p); err != nil {
			t.Errorf("%s: %v, want passed", good, err)
		}
	}
	for _, bad := range []string{
		"codex", "codex/auth.json", "codex/none", "codex/logs_9.sqlite", "codex/logs_9.sqlite/logs_1.sqlite",
		"other/logs_2.sqlite", "real/logs_2.sqlite", "codex/linked/logs_2.sqlite",
	} {
		if err := Check(settingsOf(t, at("copy"), at("codex/logs_2.sqlite"), at(bad)), p); !errors.Is(err, ErrUnprotected) {
			t.Errorf("%s on the list: %v, want refused", bad, err)
		}
	}
}
