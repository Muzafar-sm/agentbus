package run

// What a harness's own models cache held: the names of the models its login
// may use, which the unmodified harness wrote in the home it ran in
// (harness.Info.ModelsCache, such as codex's models_cache.json). The runner
// reads it after each turn, in the home the turn ran in, and on each probe,
// the first one included, in its own home, where the tool keeps the list of
// its own login from before AgentBus. It reports them to control with its
// harnesses (Report.Models), so the agent form can offer them before the
// tool's first turn here. Only the names are read; nothing else of the file
// or the home leaves it.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/staysup/agentbus/harness"
)

// SeenModels are the model names a harness's cache held, and when they were
// read.
type SeenModels struct {
	Names []string
	At    time.Time
}

// seenModels keeps each source apart: own is what the runner's own home
// held at its latest probe, turn what a turn's home held after it. A read of
// one never replaces the other, so the list reported does not flip with
// whichever read ran last (review of 0.6.14).
type seenModels struct {
	mu   sync.Mutex
	own  map[string]SeenModels
	turn map[string]SeenModels
}

// maxModelsCache bounds the cache file read.
const maxModelsCache = 4 << 20

// maxSeen bounds how many names are kept of one cache.
const maxSeen = 500

// readModels reads agent's models cache from dir, the harness's config
// folder of the home its turn ran in (configDir), if the harness keeps one. A
// cache that is missing, too big or not readable changes nothing. Empty dir
// reads none.
func (e *Engine) readModels(agent string, dir cfgPlace) { e.readModelsInto(false, agent, dir) }

// readModelsInto is readModels into own's map, the probe's, when own.
func (e *Engine) readModelsInto(own bool, agent string, dir cfgPlace) {
	h, ok := harness.Get(agent)
	if !ok || dir.top == "" {
		return
	}
	i := h.Info()
	if i.ModelsCache == "" || i.ReadModelsCache == nil {
		return
	}
	root, err := dir.open()
	if err != nil {
		e.goneModels(own, agent, err)
		return
	}
	defer root.Close()
	f, err := harness.OpenFile(root, i.ModelsCache)
	if err != nil {
		e.goneModels(own, agent, err)
		return
	}
	b, err := io.ReadAll(io.LimitReader(f, maxModelsCache+1))
	f.Close()
	if err != nil || len(b) > maxModelsCache {
		return
	}
	names := i.ReadModelsCache(b)
	if len(names) == 0 {
		return
	}
	if len(names) > maxSeen {
		names = names[:maxSeen]
	}
	e.models.mu.Lock()
	defer e.models.mu.Unlock()
	m := &e.models.turn
	if own {
		m = &e.models.own
	}
	if *m == nil {
		*m = map[string]SeenModels{}
	}
	// The same list read again keeps its time, so a probe that finds it
	// unchanged does not change the runner's report.
	if was, ok := (*m)[agent]; ok && slices.Equal(was.Names, names) {
		return
	}
	(*m)[agent] = SeenModels{Names: slices.Clone(names), At: e.cfg.Now().UTC()}
}

// goneModels forgets the own home's list of agent when its cache is
// confirmed missing (err is not-exist), so a turn's list shows again; any
// other error changes nothing. A turn's list is kept: a later turn may run
// in another home.
func (e *Engine) goneModels(own bool, agent string, err error) {
	if !own || !errors.Is(err, fs.ErrNotExist) {
		return
	}
	e.models.mu.Lock()
	defer e.models.mu.Unlock()
	delete(e.models.own, agent)
}

// ReadOwnModels reads the models cache of every harness that keeps one
// (harness.Info.ModelsCache) in the home env names: the runner's own, where
// the tool's own login keeps it. The probe loop calls it on each probe. A
// config folder env names relative is skipped: the tool reads it against
// its working folder, and a probe has none.
func (e *Engine) ReadOwnModels(env []string) {
	for _, h := range harness.All() {
		i := h.Info()
		if i.ModelsCache == "" {
			continue
		}
		if dir := configPlace(i, env, ""); filepath.IsAbs(dir.top) {
			e.readModelsInto(true, i.Name, dir)
		}
	}
}

// Models is what each harness's own models cache held, by harness: the
// list of the runner's own home, which is its own login's; a turn's only
// for a harness whose own home holds none.
func (e *Engine) Models() map[string]SeenModels {
	e.models.mu.Lock()
	defer e.models.mu.Unlock()
	out := make(map[string]SeenModels, len(e.models.own)+len(e.models.turn))
	for _, m := range []map[string]SeenModels{e.models.turn, e.models.own} {
		for k, v := range m {
			out[k] = SeenModels{Names: slices.Clone(v.Names), At: v.At}
		}
	}
	return out
}

// configDir is the harness's config folder in the home env names: its own
// variable's value (Info.ConfigEnv) when set, else ConfigDir under HOME. ""
// when env names no home. A relative value is the tool's, resolved against
// its working folder dir (review of 0.6.11 slice 5: a relative CODEX_HOME).
func configDir(i harness.Info, env []string, dir string) string {
	p := configPlace(i, env, dir)
	return filepath.Join(p.top, p.rel)
}

// cfgPlace is a config folder as the folder the runner made (top: the
// home, or the turn's working folder) and the path below it (rel), which a
// turn may have swapped for a link: it is looked up through a root on top
// only.
type cfgPlace struct{ top, rel string }

// open opens the config folder: top, a folder of the runner's, opened by its
// path; then rel looked up inside that root only, where os.Root refuses a
// link that leads out.
func (p cfgPlace) open() (*os.Root, error) {
	t, err := os.OpenRoot(p.top)
	if err != nil || p.rel == "" {
		return t, err
	}
	defer t.Close()
	return t.OpenRoot(p.rel)
}

// modelsPlace is where a turn's harness keeps its models cache: configPlace,
// or, for a turn in its agent's own home (agentHome), the home's config
// folder, looked up in a root on the home itself. The home's config folder
// is the turn's to write, so a walled turn may swap it for a link to another
// agent's; the home's top is in the runner's folder, which no turn writes
// (review t_8d5610b311967422 P2: the root was HOME, or the folder itself).
func modelsPlace(i harness.Info, env []string, dir, agentHome string) cfgPlace {
	if agentHome != "" {
		return cfgPlace{top: agentHome, rel: i.ConfigDir}
	}
	return configPlace(i, env, dir)
}

// configPlace is configDir as a cfgPlace.
func configPlace(i harness.Info, env []string, dir string) cfgPlace {
	if i.ConfigEnv != "" {
		if v := envValue(env, i.ConfigEnv); v != "" {
			if !filepath.IsAbs(v) && dir != "" {
				return cfgPlace{top: dir, rel: v}
			}
			// A session's home sets it to a folder in the home
			// (<home>/.codex), which a turn may make a link: the root
			// is the home, and the rest is looked up in it.
			if home := envValue(env, "HOME"); filepath.IsAbs(home) && filepath.IsAbs(v) {
				if rel, err := filepath.Rel(home, v); err == nil && rel != "." && filepath.IsLocal(rel) {
					return cfgPlace{top: home, rel: rel}
				}
			}
			return cfgPlace{top: v}
		}
	}
	home := envValue(env, "HOME")
	if home == "" || i.ConfigDir == "" {
		return cfgPlace{}
	}
	return cfgPlace{top: home, rel: i.ConfigDir}
}
