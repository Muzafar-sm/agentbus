package settings

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// The defaults live in code: one set per build. A settings database holds
// only what the person changed from them (DB).
//
// A build that changes a default usually adds an upgrade step (upgradeSteps):
// the key and the value it had before. On its first start, control writes
// that old value into the person's settings, unless they set the key
// already, so nothing changes for them. To take the new default they change
// that one setting. A change meant to reach every install has no step: 0.5.2
// turned [agent_api] tools on and subagents off that way (his call,
// 2026-11-13), so a person who never set them takes the new defaults. A
// build that retires a key adds a retired step: its first start removes the
// key from the stored settings. A new data folder has nothing to keep, so it
// starts on the defaults as they are.

// defaultPolicy is the policy of a person who changed nothing, written out
// in full, so a change of fill() cannot change it.
func defaultPolicy() Policy {
	num := func(n int) *int { return &n }
	cost := 0.0
	off := false
	budget := DefaultHistoryBudget
	return Policy{
		Allow:      append([]string(nil), defaultAllow...),
		Ask:        []string{},
		Forbid:     append([]string{}, defaultForbid...),
		HomeFiles:  []string{},
		AgentAPI:   AgentAPI{Apply: &off},
		Limits:     Limits{MaxCostUSDPerTree: &cost, MaxMinutesPerAskedTurn: num(DefaultAskedTurnMinutes)},
		Context:    Context{HistoryBudget: &budget},
		Workspaces: Workspaces{PutAwayAfterMinutes: num(30)},
	}
}

// upgradeStep is one change of a default, or one key retired: the policy
// key, as a dotted name, and its value before the change. A retired step's
// key is gone from the policy: the step removes it from the stored policy,
// and Old is not used. A retired step with MovedTo names the key that holds
// its value now: the step writes the stored value there, unless the person
// set that key, before it removes the old one. A step with From moves a value
// in from another stored settings document: it reads key FromKey of the
// document From and writes it to Key, unless the person set Key. The other
// document is left on disk as it is, unread. A retired step with Keep keeps
// the value it removes in the database's meta table (DB.Retired), in the same
// transaction, for the store that now holds the fact to carry over.
type upgradeStep struct {
	Key     string
	Old     json.RawMessage
	Retired bool
	MovedTo string
	From    string
	FromKey string
	Keep    bool
	// Drop is a rule the step takes out of each stored rule list (allow,
	// ask, forbid); Key is not used. The person's other rules stay.
	Drop string
}

// upgradeSteps are the changes of a default and the retired keys, oldest
// first. A step, once released, never changes: add a new one instead. A
// settings database counts how many it has written (meta upgrades), so each
// runs once.
var upgradeSteps = []upgradeStep{
	// 0.5: a turn's own token no longer applies a turn's changes to the
	// person's folder; only an API key does, until the person turns it
	// on. 0.4 let it.
	{Key: "agent_api.apply", Old: json.RawMessage("true")},
	// 0.5: commands, the switch of the person's own "!" commands, is
	// retired: a "!" is a message to the session's agent.
	{Key: "commands", Retired: true},
	// 0.5.1: subscriptions_on_runners is retired: a machine joins only when
	// the person approves its code, so every runner is theirs. (Since 0.6.11
	// a plan turn uses its tool's own login on each machine.)
	{Key: "subscriptions_on_runners", Retired: true},
	// 0.5.1: agent_api.continue is retired with the continue_session tool
	// (his call, 2026-11-12): a turn's token never continues a session;
	// ask_agent starts a new one, and its result comes back on its own.
	{Key: "agent_api.continue", Retired: true},
	// 0.5.2: sandbox.read moves to home_files (his call, 2026-11-13): the
	// files are copied into every session's home, sandbox on or off.
	{Key: "sandbox.read", Retired: true, MovedTo: "home_files"},
	// 0.5.2: [agent_api] keeps only apply and tools (his call, 2026-11-13).
	// A turn token may always read, list agents, start, review, stop and
	// rename within its own request tree; the limits cap asking.
	{Key: "agent_api.scope", Retired: true},
	{Key: "agent_api.read", Retired: true},
	{Key: "agent_api.list_agents", Retired: true},
	{Key: "agent_api.start", Retired: true},
	{Key: "agent_api.review", Retired: true},
	{Key: "agent_api.cancel", Retired: true},
	{Key: "agent_api.rename", Retired: true},
	// 0.6: share_read_only is retired (his call, 2026-11-17). A copy clones
	// the folder copy-on-write, so a big node_modules costs nothing to copy,
	// and a turn may now write its own.
	{Key: "share_read_only", Retired: true},
	// 0.6: read_folders is retired. Its replacement, AgentBus's own file
	// tools and their folder grants, was removed too (his call, 2026-11-25):
	// an agent reaches files through its CLI's own tools.
	{Key: "read_folders", Retired: true},
	// 0.6: switches become rules (B16). agent_api.tools,
	// subagents and edit become shipped default rules in the one list.
	{Key: "agent_api.tools", Retired: true},
	{Key: "subagents", Retired: true},
	{Key: "edit", Retired: true},
	// Copy level: the whole-process wall is retired (his call, 2026-11-22), so
	// [sandbox] mode and [network] contain/allow are retired with it. A Copy
	// turn runs in AgentBus's one wall (package wall, 0.6.9); a Direct turn
	// runs open. An older permissions.toml or stored policy that still holds
	// these keeps working, with the keys left out.
	{Key: "sandbox.mode", Retired: true},
	{Key: "network.contain", Retired: true},
	{Key: "network.allow", Retired: true},
	// 0.6.5: the unlisted setting is retired (his call, 2026-11-23). A command
	// or tool on no list is always held for a person; the allow list, with "*"
	// and "tool:*" by default, decides what runs without asking. A stored
	// unlisted key is dropped on read, like the other retired keys.
	{Key: "unlisted", Retired: true},
	// 0.6.11: the three count limits retire (his call, 2026-12-03). From
	// 11-23 to 12-01 every refusal they gave blocked real work and none
	// stopped a loop; on 12-02 the tree limit stopped builders from getting
	// their reviews. The cost per tree stays until budgets replace it.
	{Key: "limits.max_depth", Retired: true},
	{Key: "limits.max_jobs_per_turn", Retired: true},
	{Key: "limits.max_jobs_per_tree", Retired: true},
	// 0.6.11: the compaction document goes (his call, 2026-12-02). Its
	// history budget becomes the policy key context.history_budget; its four
	// per-vendor points retire, since they changed nothing and are not
	// carried over. The document stays on disk, unread.
	{Key: "context.history_budget", From: SettingCompaction, FromKey: "budget"},
	// 0.6.11: turns at once has one owner, the machine (his call,
	// 2026-12-03). The setting leaves the policy; its value is kept for the
	// queue, which writes each machine's row from it once
	// (queue.CarryTurnsAtOnce).
	{Key: "limits.max_delegated_at_once", Retired: true, Keep: true},
	// 0.6.11: the agent's own subagents are off on every turn, in every
	// mode, without a rule (his call, 2026-12-02; harness.Info.AlwaysOff).
	// A stored tool:subagent leaves the lists. One saved later is kept and
	// changes nothing.
	{Drop: "tool:subagent"},
	// 0.6.12: the isolation setting retires (his call, 2026-12-03). AgentBus
	// picks how a copy is made by itself, as auto did: a clone or reflinks,
	// an overlay on Linux where it works, a plain copy otherwise. The git
	// worktree method retires with it. A stored value leaves the policy;
	// nothing else changes.
	{Key: "isolation", Retired: true},
}

// ruleLists are the policy keys that hold rules, which a Drop step reads.
var ruleLists = []string{"allow", "ask", "forbid"}

const stepSwitchesToRules = 14

func getRuleList(o flat, key string, def []string) []string {
	// Never nil, so a list written back is [] and never null.
	raw, ok := o[key]
	if !ok {
		return append([]string{}, def...)
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil || list == nil {
		return append([]string{}, def...)
	}
	return list
}

func putRuleList(o flat, key string, list []string) {
	b, _ := json.Marshal(list)
	o[key] = b
}

func addRule(list []string, item string) []string {
	if !slices.Contains(list, item) {
		return append(list, item)
	}
	return list
}

func removeRule(list []string, item string) []string {
	return slices.DeleteFunc(list, func(s string) bool { return s == item })
}

// convert06Switches converts legacy 0.5 switches into 0.6 rules on overlay o.
func convert06Switches(o flat) (modified, removed []string) {
	_, hasAllow := o["allow"]
	_, hasForbid := o["forbid"]

	toolsVal := true
	hasTools := false
	if raw, ok := o["agent_api.tools"]; ok {
		hasTools = true
		_ = json.Unmarshal(raw, &toolsVal)
	}

	var subagentsVal bool
	hasSubagents := false
	if raw, ok := o["subagents"]; ok {
		hasSubagents = true
		_ = json.Unmarshal(raw, &subagentsVal)
	}

	editVal := "session"
	hasEdit := false
	if raw, ok := o["edit"]; ok {
		hasEdit = true
		_ = json.Unmarshal(raw, &editVal)
	}

	if !hasTools && !hasSubagents && !hasEdit && !hasAllow {
		return nil, nil
	}

	// 1. Process allow
	if hasAllow {
		origAllow := getRuleList(o, "allow", nil)
		allow := append([]string(nil), origAllow...)
		if toolsVal {
			allow = addRule(allow, "tool:*")
		} else {
			allow = removeRule(allow, "tool:*")
		}
		if editVal == "session" {
			allow = addRule(allow, "tool:edit")
		} else if editVal == "none" {
			allow = removeRule(allow, "tool:edit")
			ask := getRuleList(o, "ask", []string{})
			ask = addRule(ask, "tool:edit")
			putRuleList(o, "ask", ask)
			modified = append(modified, "ask")
		}
		if hasSubagents && subagentsVal {
			allow = addRule(allow, "tool:subagent")
		}
		if !slices.Equal(origAllow, allow) {
			putRuleList(o, "allow", allow)
			modified = append(modified, "allow")
		}
	} else {
		if (hasTools && !toolsVal) || (hasEdit && editVal == "none") || (hasSubagents && subagentsVal) {
			allow := getRuleList(o, "allow", defaultAllow)
			if hasTools && !toolsVal {
				allow = removeRule(allow, "tool:*")
			}
			// Editing kept its own rule across the switch-to-rules change: the
			// old default allowed it (tool:edit), so a legacy edit of "session"
			// (the default) stays allowed even when tools are off. Without this
			// an upgrade of {"agent_api":{"tools":false}} forbids tool:* and
			// leaves no tool:edit, so editing would be lost (the default no
			// longer carries tool:edit).
			if editVal == "session" {
				allow = addRule(allow, "tool:edit")
			} else if editVal == "none" {
				allow = removeRule(allow, "tool:edit")
				ask := getRuleList(o, "ask", []string{})
				ask = addRule(ask, "tool:edit")
				putRuleList(o, "ask", ask)
				modified = append(modified, "ask")
			}
			if hasSubagents && subagentsVal {
				allow = addRule(allow, "tool:subagent")
			}
			putRuleList(o, "allow", allow)
			modified = append(modified, "allow")
		}
	}

	// 2. Process forbid
	if hasForbid {
		origForbid := getRuleList(o, "forbid", nil)
		forbid := append([]string(nil), origForbid...)
		if hasSubagents && subagentsVal {
			forbid = removeRule(forbid, "tool:subagent")
		} else if (hasSubagents && !subagentsVal) || hasAllow {
			forbid = addRule(forbid, "tool:subagent")
		}
		if hasTools && !toolsVal {
			forbid = addRule(forbid, "tool:*")
		}
		if !slices.Equal(origForbid, forbid) {
			putRuleList(o, "forbid", forbid)
			modified = append(modified, "forbid")
		}
	} else {
		if (hasSubagents && subagentsVal) || (hasTools && !toolsVal) {
			forbid := getRuleList(o, "forbid", defaultForbid)
			if hasSubagents && subagentsVal {
				forbid = removeRule(forbid, "tool:subagent")
			}
			if hasTools && !toolsVal {
				forbid = addRule(forbid, "tool:*")
			}
			putRuleList(o, "forbid", forbid)
			modified = append(modified, "forbid")
		}
	}

	// 3. Delete retired keys
	for _, key := range []string{"agent_api.tools", "subagents", "edit"} {
		if _, ok := o[key]; ok {
			delete(o, key)
			removed = append(removed, key)
		}
	}
	return modified, removed
}

// retiredKeys are the policy keys an older build had and this one does not:
// the keys of the retired steps: a key at the top of the policy, or one in a
// table by its dotted name, such as agent_api.continue. A
// file or a body that still holds one is read with it left out, so a
// permissions.toml written before, or an older client, keeps working; any
// other unknown key is still refused.
var retiredKeys = retiredOf(upgradeSteps)

func retiredOf(steps []upgradeStep) []string {
	var keys []string
	for _, st := range steps {
		if st.Retired {
			keys = append(keys, st.Key)
		}
	}
	return keys
}

// movedKey is a key an older build had under another name: From, its old
// dotted name, and To, its new one.
type movedKey struct{ From, To string }

// movedKeys are the moved steps' keys. A file or a body that holds the old
// name is read with its value under the new one, unless it sets the new one
// too, which then wins.
var movedKeys = movedOf(upgradeSteps)

func movedOf(steps []upgradeStep) []movedKey {
	var keys []movedKey
	for _, st := range steps {
		if st.Retired && st.MovedTo != "" {
			keys = append(keys, movedKey{st.Key, st.MovedTo})
		}
	}
	return keys
}

// lookup is the value at a dotted key of top, a policy as a JSON object.
func lookup(top map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	t, sub, nested := strings.Cut(key, ".")
	raw, ok := top[t]
	if !ok || !nested {
		return raw, ok
	}
	var inner map[string]json.RawMessage
	if json.Unmarshal(raw, &inner) != nil {
		return nil, false
	}
	raw, ok = inner[sub]
	return raw, ok
}

// place sets a dotted key of top to v.
func place(top map[string]json.RawMessage, key string, v json.RawMessage) error {
	t, sub, nested := strings.Cut(key, ".")
	if !nested {
		top[t] = v
		return nil
	}
	inner := map[string]json.RawMessage{}
	if raw, ok := top[t]; ok {
		if err := json.Unmarshal(raw, &inner); err != nil {
			return err
		}
	}
	inner[sub] = v
	out, err := json.Marshal(inner)
	if err != nil {
		return err
	}
	top[t] = out
	return nil
}

// withMoved is the JSON object b with the value of each moved key under its
// new name, unless b sets the new name too. The old name stays, for withoutRetired to
// leave out. b itself when it holds none or is not an object (the decoder then
// says what is wrong).
func withMoved(b []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil {
		return b, nil
	}
	changed := false
	for _, m := range movedKeys {
		v, ok := lookup(top, m.From)
		if _, set := lookup(top, m.To); !ok || set || string(v) == "null" {
			continue
		}
		if place(top, m.To, v) == nil {
			changed = true
		}
	}
	if !changed {
		return b, nil
	}
	out, err := json.Marshal(top)
	if err != nil {
		return b, nil
	}
	return out, nil
}

// movedOver sets, in p decoded from the permissions.toml text b, each moved
// key the file holds under its new name, unless the file sets the new name
// too, and converts retired switch settings into equivalent rules.
func movedOver(p *Policy, b []byte, md toml.MetaData) error {
	var patch map[string]json.RawMessage
	getPatch := func() error {
		if patch != nil {
			return nil
		}
		var all map[string]any
		if _, err := toml.Decode(string(b), &all); err != nil {
			return errors.New(wrongTypeTOML)
		}
		j, err := json.Marshal(all)
		if err != nil || json.Unmarshal(j, &patch) != nil {
			return errors.New(wrongTypeTOML)
		}
		return nil
	}
	for _, m := range movedKeys {
		if !md.IsDefined(strings.Split(m.From, ".")...) || md.IsDefined(strings.Split(m.To, ".")...) {
			continue
		}
		if err := getPatch(); err != nil {
			return err
		}
		v, _ := lookup(patch, m.From)
		out := map[string]json.RawMessage{}
		if err := place(out, m.To, v); err != nil {
			return errors.New(wrongTypeTOML)
		}
		j, err := json.Marshal(out)
		if err != nil || json.Unmarshal(j, p) != nil {
			return errors.New(wrongTypeTOML)
		}
	}
	hasTools := md.IsDefined("agent_api", "tools")
	hasSubagents := md.IsDefined("subagents")
	hasEdit := md.IsDefined("edit")

	if !hasTools && !hasSubagents && !hasEdit {
		return nil
	}

	toolsVal := true
	if hasTools {
		if err := getPatch(); err != nil {
			return err
		}
		if v, ok := lookup(patch, "agent_api.tools"); ok {
			if err := json.Unmarshal(v, &toolsVal); err != nil {
				return errors.New(wrongTypeTOML)
			}
		}
	}

	var subagentsVal bool
	if hasSubagents {
		if err := getPatch(); err != nil {
			return err
		}
		if v, ok := lookup(patch, "subagents"); ok {
			if err := json.Unmarshal(v, &subagentsVal); err != nil {
				return errors.New(wrongTypeTOML)
			}
		}
	}

	editVal := "session"
	if hasEdit {
		if err := getPatch(); err != nil {
			return err
		}
		if v, ok := lookup(patch, "edit"); ok {
			if err := json.Unmarshal(v, &editVal); err != nil {
				return errors.New(wrongTypeTOML)
			}
			if editVal != "session" && editVal != "none" {
				return errors.New(wrongTypeTOML)
			}
		}
	}

	// 1. Allow
	if (hasTools && !toolsVal) || (hasEdit && editVal == "none") {
		if p.Allow == nil {
			p.Allow = []string{}
		}
	}
	if toolsVal {
		if !slices.Contains(p.Forbid, "tool:*") && !slices.Contains(p.Ask, "tool:*") {
			p.Allow = addRule(p.Allow, "tool:*")
		}
	} else {
		p.Allow = removeRule(p.Allow, "tool:*")
	}
	if editVal == "session" {
		if !slices.Contains(p.Forbid, "tool:edit") && !slices.Contains(p.Ask, "tool:edit") {
			p.Allow = addRule(p.Allow, "tool:edit")
		}
	} else if editVal == "none" {
		p.Allow = removeRule(p.Allow, "tool:edit")
		p.Ask = addRule(p.Ask, "tool:edit")
	}
	if hasSubagents {
		if subagentsVal {
			p.Allow = addRule(p.Allow, "tool:subagent")
		} else {
			p.Allow = removeRule(p.Allow, "tool:subagent")
		}
	}

	// 2. Forbid
	if hasSubagents {
		if subagentsVal {
			if p.Forbid == nil {
				p.Forbid = []string{}
			}
			p.Forbid = removeRule(p.Forbid, "tool:subagent")
		} else {
			p.Forbid = addRule(p.Forbid, "tool:subagent")
		}
	} else if !slices.Contains(p.Allow, "tool:subagent") {
		p.Forbid = addRule(p.Forbid, "tool:subagent")
	}
	if hasTools && !toolsVal {
		p.Forbid = addRule(p.Forbid, "tool:*")
	}

	return nil
}

// policyBefore is the defaults as they were before step n: every step from
// n on undone. Keys an 0.4 file leaves out take these values on the import.
func policyBefore(n int) Policy {
	f := flatten(defaultPolicy())
	for i := len(upgradeSteps) - 1; i >= n && i >= 0; i-- {
		if !upgradeSteps[i].Retired && upgradeSteps[i].From == "" && upgradeSteps[i].Drop == "" {
			f[upgradeSteps[i].Key] = upgradeSteps[i].Old
		}
	}
	p, err := f.policy()
	if err != nil {
		panic(err) // the steps hold values of the policy's own types
	}
	return p
}
