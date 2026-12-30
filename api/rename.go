package api

// PATCH /api/v0/sessions/{id}: name a session, or archive it. Each rename is a
// session.renamed event, so the earlier names stay in the record; the latest
// names the session in the snapshot (store.Rename). An archive is a
// session.archived event (store.SetArchived), and the decision by which each
// machine removes the session's home and copy (jobs/lifecycle.go). It takes the
// sessions below it too, those it opened by asking, at any depth: who may
// archive is asked of the session named only. Close is
// retired (B14): closed:true maps to archive.

import (
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// SessionUpdate is the body of PATCH /api/v0/sessions/{id}: title, archived,
// closed, or a mix. closed is the retired name for archived.
type SessionUpdate struct {
	Title    *string `json:"title,omitempty" doc:"The session's new name: 1 to 120 characters on one line. Spaces at either end are dropped."`
	Archived *bool   `json:"archived,omitempty" doc:"true archives the session and every session below it, those it opened by asking for work whose result comes back, at any depth: each leaves the default list, and its home is removed from every machine, and its scratch too, with the work in it, once no open session works there. A person's folder is not touched, and neither is a copy a release before 0.7.7 made. Their history and names stay. Only an API key may send true: a turn token gets 403. false brings this one back, not those below it, without its old home or scratch."`
	Closed   *bool   `json:"closed,omitempty" doc:"Retired: close is gone. true archives the session, as archived true does; false is refused. Send archived instead."`
}

// Renamed is the answer to PATCH /api/v0/sessions/{id}.
type Renamed struct {
	ID       string `json:"id"`
	Seq      int64  `json:"seq,omitempty" doc:"The seq of the session.renamed stored. Absent when no title was sent."`
	Title    string `json:"title,omitempty" doc:"The new name, as stored."`
	OldTitle string `json:"old_title,omitempty" doc:"The name the session had before. Absent when it had none."`
	Archived bool   `json:"archived,omitempty" doc:"The session is archived."`
}

const (
	badRename    = "the body must be one JSON object with title, archived, closed, or a mix"
	titleEmpty   = "title must hold at least one character that is not a space"
	titleTooLong = "title is at most 120 characters"
	titleNotLine = "title is one line: no newline, line separator, tab or other control character"
	// turnArchiveRefused: an archive removes the session's files, so only the
	// person's own hand makes one (DESIGN_session_lifecycle).
	turnArchiveRefused = "only a person's API key archives a session, since that removes its home and its scratch; a turn may rename one, or bring one back with archived false. Nothing was changed"
)

// breaksLine says r ends a line or is a control character. Unicode's line and
// paragraph separators are neither control characters nor allowed.
func breaksLine(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}

// PATCH /api/v0/sessions/{id}
func (a *API) updateSession(w http.ResponseWriter, r *http.Request, id string) {
	var body SessionUpdate
	if !decodeObject(r, &body) || (body.Title == nil && body.Archived == nil && body.Closed == nil) {
		writeError(w, http.StatusBadRequest, badRename)
		return
	}
	// Resolve the archive intent from archived (preferred) or the retired
	// closed. closed:true archives; closed:false is refused; a mix that
	// disagrees is refused.
	var archive *bool
	if body.Archived != nil {
		archive = body.Archived
	}
	if body.Closed != nil {
		if !*body.Closed {
			writeError(w, http.StatusBadRequest, "closed is retired and may only be true, which archives the session; send archived:false to un-hide one")
			return
		}
		if archive != nil && !*archive {
			writeError(w, http.StatusBadRequest, "archived:false and closed:true disagree")
			return
		}
		yes := true
		archive = &yes
	}
	// Before anything is written, so a title sent with it changes nothing.
	if c := callerOf(r); archive != nil && *archive && (c.Turn != "" || c.KeyID == "") {
		writeError(w, http.StatusForbidden, turnArchiveRefused)
		return
	}
	var t string
	if body.Title != nil {
		var msg string
		if t, msg = normalizeTitle(*body.Title); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	}
	known, err := a.cfg.Store.Known(id)
	if err != nil {
		a.internal(w)
		return
	}
	// A title needs the session in the record (to attach the session.renamed).
	// Check it before any archive, so a request carrying both does not change
	// archived and then fail the rename.
	if body.Title != nil && !known {
		writeError(w, http.StatusNotFound, "no such session")
		return
	}
	var out Renamed
	out.ID = id
	if archive != nil {
		// It works on any session this service knows -- through the record,
		// or through the queue when its first turn is still queued and has no
		// record yet. It is never refused for busy work: what it removes goes
		// once that work ends.
		exists := known
		if !exists && a.cfg.Queue != nil {
			hasWork, werr := a.cfg.Queue.SessionHasWork(queue.DefaultTeam, id)
			if werr != nil {
				a.internal(w)
				return
			}
			exists = hasWork
		}
		if !exists {
			writeError(w, http.StatusNotFound, "no such session")
			return
		}
	}
	write := func() error {
		if archive != nil {
			if _, _, err := a.cfg.Store.SetArchived(event.Event{ID: newEventID(), Time: a.cfg.Now().UTC(), Session: id, Archived: *archive,
				ArchiveWhy: event.ArchivePerson, By: jobs.EventBy(askedBy(r))}); err != nil {
				return err
			}
			out.Archived = *archive
		}
		if body.Title == nil {
			return nil
		}
		// known is true here: checked above when a title was sent.
		ev, err := a.cfg.Store.Rename(event.Event{ID: newEventID(), Time: a.cfg.Now().UTC(), Session: id, Title: t})
		if err != nil {
			return err
		}
		out.Seq, out.Title, out.OldTitle = ev.Seq, ev.Title, ev.OldTitle
		return nil
	}
	change := func() error { return a.withLive(r, write) }
	if archive != nil {
		err = a.lifecycle().Change(change)
	} else {
		err = change()
	}

	if a.writeKeyEnded(w, r, err) {
		return
	}
	if err != nil {
		a.internal(w)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// lifecycle is control's part in the life of sessions' files.
func (a *API) lifecycle() *jobs.Lifecycle {
	return &jobs.Lifecycle{Queue: a.cfg.Queue, Record: a.cfg.Store}
}

// normalizeTitle trims a session title and says what is wrong with it, or ""
// and the trimmed title. POST /api/v0/sessions and PATCH /api/v0/sessions/{id}
// both use it, so a title is validated and stored one way: a whitespace-only
// title is refused, and leading or trailing spaces are dropped (his rule,
// 2026-11-21: share one implementation, do not re-check titles per handler).
func normalizeTitle(raw string) (title, msg string) {
	title = strings.TrimSpace(raw)
	return title, checkTitle(title)
}

// checkTitle says what is wrong with a session's new name, or "".
func checkTitle(t string) string {
	switch {
	case t == "":
		return titleEmpty
	case utf8.RuneCountInString(t) > store.TitleRunes:
		return titleTooLong
	case strings.IndexFunc(t, breaksLine) >= 0:
		return titleNotLine
	}
	return ""
}
