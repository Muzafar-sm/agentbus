package integration

// The integrations control keeps: rows of its jobs.db, beside the agents and
// the keys (queue/integrations.go), read and written through Backend, as the
// saved agents are. An add or a removal and the mark that its event is due are
// one transaction, so after a stop at any point the record comes to say what is
// kept, once. Nothing here undoes a change: one that fails was never made.
//
// A row holds no address (Row). Where an integration's calls go is read each
// time from the package of its name in this release, so no request and no row
// can send a secret anywhere else.
//
// The secret an integration takes is in a store of its own (package
// credentials), so the two cannot share a transaction. An add keeps no secret.
// A removal removes the secret first, then the integration: a stop between
// leaves an integration with no secret, which is not ready, sends nothing, and
// is removed by the next try.

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/staysup/agentbus/integrationrow"
)

// MaxIntegrations bounds how many are kept.
const MaxIntegrations = 50

// Errors.
var (
	ErrExists   = errors.New("integration: one of that name is kept already")
	ErrNotFound = errors.New("integration: no such integration")
	ErrGone     = errors.New("integration: its package is not in this release")
	ErrNoSecret = errors.New("integration: it takes no secret")
	ErrFull     = errors.New("integration: too many integrations")
	ErrUnread   = errors.New("integration: a stored integration cannot be read")
)

// Backend keeps the integrations: control's queue (queue/integrations.go).
type Backend interface {
	// Integrations are every integration kept, as JSON.
	Integrations() ([]json.RawMessage, error)
	// ChangeIntegration runs fn and writes the change it answers in one
	// transaction, with its event due, and refuses a caller whose key has ended.
	ChangeIntegration(asker integrationrow.Asker, fn func() (*integrationrow.Change, error)) error
}

// Caller is who asks for a change.
type Caller struct {
	// Asker is who asks, as the queue knows them; nil is the person with no key.
	Asker integrationrow.Asker
	// By is the same as the record's event.By in JSON.
	By json.RawMessage
}

// Row is an integration as jobs.db keeps it: what its package does not say.
type Row struct {
	Name          string    `json:"name"`
	Secret        string    `json:"secret,omitempty"` // as its package said at the add
	SecretVersion string    `json:"secret_version,omitempty"`
	From          *From     `json:"from,omitempty"`
	Added         time.Time `json:"added"`
	// Tools are the tools as its server described them.
	Tools []ServerTool `json:"tools,omitempty"`
}

func rowOf(r Record) Row {
	w := Row{Name: r.Name, Secret: r.Secret, SecretVersion: r.SecretVersion, From: r.From, Added: r.Added}
	if r.MCP != nil {
		w.Tools = r.MCP.Tools
	}
	return w
}

// Store keeps the integrations.
type Store struct {
	b Backend
	// bundled is the integration a package of this release makes, a new one each
	// time (packages.Set.Integration).
	bundled func(name string) (Record, bool)
	// one is held by one change from before its transaction until list says what
	// it wrote, so the next change starts from that. What a change runs in its
	// transaction must not change the store again.
	one  sync.Mutex
	mu   sync.Mutex // list
	list []Row      // by name
}

// Open reads the integrations from b, whose packages are bundled.
func Open(b Backend, bundled func(name string) (Record, bool)) (*Store, error) {
	rows, err := b.Integrations()
	if err != nil {
		return nil, err
	}
	s := &Store{b: b, bundled: bundled}
	for _, data := range rows {
		var r Row
		if json.Unmarshal(data, &r) != nil || r.Name == "" {
			return nil, ErrUnread
		}
		s.list = append(s.list, r)
	}
	sort.Slice(s.list, func(i, j int) bool { return s.list[i].Name < s.list[j].Name })
	return s, nil
}

// List is every integration, by name.
func (s *Store) List() []Record {
	if s == nil {
		return nil
	}
	var out []Record
	for _, w := range s.rows() {
		out = append(out, s.record(w))
	}
	return out
}

// Get is the integration named name.
func (s *Store) Get(name string) (Record, bool) {
	if s == nil {
		return Record{}, false
	}
	w, has := find(s.rows(), name)
	if !has {
		return Record{}, false
	}
	return s.record(w), true
}

func (s *Store) rows() []Row {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Row(nil), s.list...)
}

// record is the integration w keeps, as the package of its name makes it now.
// With no such package it has no form (Record.Gone).
func (s *Store) record(w Row) Record {
	r, ok := s.bundled(w.Name)
	if !ok {
		r = Record{Name: w.Name, Secret: w.Secret}
	}
	r.From, r.Added = w.From, w.Added
	if r.Secret != "" {
		r.SecretVersion = w.SecretVersion
	}
	if r.MCP != nil {
		for i, t := range r.MCP.Tools {
			for _, read := range w.Tools {
				if read.Name == t.Name {
					r.MCP.Tools[i].Description, r.MCP.Tools[i].Inputs = read.Description, read.Inputs
				}
			}
		}
	}
	return r
}

// change makes one change: edit, run in the change's transaction with what is
// kept, answers what it writes and the integration it leaves (nil: none), or no
// change. What edit refuses, or what cannot be written, changes nothing.
func (s *Store) change(c Caller, edit func(kept []Row) (*integrationrow.Change, *Row, error)) error {
	s.one.Lock()
	defer s.one.Unlock()
	var next []Row
	wrote := false
	err := s.b.ChangeIntegration(c.Asker, func() (*integrationrow.Change, error) {
		kept := s.rows()
		row, now, err := edit(kept)
		if err != nil || row == nil {
			return nil, err
		}
		row.By = c.By
		if now != nil {
			if row.Data, err = json.Marshal(now); err != nil {
				return nil, fmt.Errorf("integration: write: %w", err)
			}
			next = append(next, *now)
		}
		for _, r := range kept {
			if r.Name != row.Name {
				next = append(next, r)
			}
		}
		sort.Slice(next, func(i, j int) bool { return next[i].Name < next[j].Name })
		wrote = true
		return row, nil
	})
	if err != nil || !wrote {
		return err
	}
	s.mu.Lock()
	s.list = next
	s.mu.Unlock()
	return nil
}

// Add keeps r. check, when set, runs first, in the same transaction: its error
// keeps nothing.
func (s *Store) Add(c Caller, r Record, check func() error) error {
	return s.change(c, func(kept []Row) (*integrationrow.Change, *Row, error) {
		if check != nil {
			if err := check(); err != nil {
				return nil, nil, err
			}
		}
		if _, has := find(kept, r.Name); has {
			return nil, nil, ErrExists
		}
		if len(kept) >= MaxIntegrations {
			return nil, nil, ErrFull
		}
		row := &integrationrow.Change{Kind: integrationrow.Added, Name: r.Name}
		if r.From != nil {
			var err error
			if row.Package, err = json.Marshal(r.From); err != nil {
				return nil, nil, fmt.Errorf("integration: write: %w", err)
			}
		}
		w := rowOf(r)
		return row, &w, nil
	})
}

// Remove forgets the integration named name. before, when set, runs first, in
// the same transaction, with the name of the secret it takes, "" for none: its
// error keeps the integration.
func (s *Store) Remove(c Caller, name string, before func(secret string) error) error {
	return s.change(c, func(kept []Row) (*integrationrow.Change, *Row, error) {
		r, has := find(kept, name)
		if !has {
			return nil, nil, ErrNotFound
		}
		if before != nil {
			if err := before(r.Secret); err != nil {
				return nil, nil, err
			}
		}
		return &integrationrow.Change{Kind: integrationrow.Removed, Name: name}, nil, nil
	})
}

// Refresh gives the integration kept the tools of r, as its server listed
// them again. Only if it is the one r was read from, still at that version of
// its secret: otherwise nothing changes. before, when set, runs first, in the
// same transaction.
func (s *Store) Refresh(c Caller, r Record, before func()) error {
	return s.change(c, func(kept []Row) (*integrationrow.Change, *Row, error) {
		if before != nil {
			before()
		}
		now, has := find(kept, r.Name)
		if !has || !s.record(now).Same(r) || now.SecretVersion != r.SecretVersion {
			return nil, nil, nil
		}
		now.Tools = rowOf(r).Tools
		return &integrationrow.Change{Kind: integrationrow.Set, Name: r.Name}, &now, nil
	})
}

// Bind binds the integration named name to the version of its secret
// (Record.SecretVersion) that set makes, as a person sets the secret again
// or for the first time. set runs in the same transaction, before the integration
// is written: its error changes nothing. A stop, or a write that fails, once set
// is done leaves the integration bound to the version before, so its calls are
// refused until the secret is set again. set is not run for none of that name
// (ErrNotFound), one whose package is gone (ErrGone), or one that takes no
// secret (ErrNoSecret).
func (s *Store) Bind(c Caller, name string, set func() (version string, err error)) error {
	return s.change(c, func(kept []Row) (*integrationrow.Change, *Row, error) {
		now, has := find(kept, name)
		if !has {
			return nil, nil, ErrNotFound
		}
		r := s.record(now)
		if r.Gone() {
			return nil, nil, ErrGone
		}
		if r.Secret == "" {
			return nil, nil, ErrNoSecret
		}
		version, err := set()
		if err != nil {
			return nil, nil, err
		}
		now.Secret, now.SecretVersion = r.Secret, version
		return &integrationrow.Change{Kind: integrationrow.Set, Name: name}, &now, nil
	})
}

func find(list []Row, name string) (Row, bool) {
	for _, r := range list {
		if r.Name == name {
			return r, true
		}
	}
	return Row{}, false
}
