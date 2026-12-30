package runner

// The folder jobs of a runner's own machine. A runner holds its machine's folders
// (Config.Folders) and does their jobs through package folders, which alone
// opens one by its path: it checks and registers a folder a person typed, and lists or
// makes one as they browse. A runner never touches a folder of another machine,
// and a session's work comes only to the runner of its folder's machine
// (queue.Take).

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
)

// folderWork does a folder job of this machine. It stops reading the folder once
// the job is cancelled, the attempt is no longer current, or the runner stops.
func (r *Runner) folderWork(ctx context.Context, at *attempt) queue.Finish {
	ctx, stop := attemptContext(ctx, at)
	defer stop()
	sp := at.job.Spec
	refuse := func(msg string) queue.Finish {
		return queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup, Result: mustJSON(queue.Result{Refused: msg, Status: http.StatusConflict})}
	}
	if r.cfg.Folders == nil || sp.Machine != r.cfg.Folders.Machine() {
		return refuse("this runner is not on the machine of the job's folder")
	}
	if sp.FolderOp != "" {
		return r.browseWork(ctx, sp)
	}
	paths := sp.TypedFolders
	if len(paths) == 0 && sp.Folder != "" {
		paths = []string{sp.Folder}
	}
	if len(paths) == 0 {
		// Control keeps a typed path in memory only, and hands it out
		// once: it restarted since, or an earlier attempt took it.
		return refuse("the folder's path is no longer known; send it again")
	}
	// One folder that cannot be used refuses the whole job. Those
	// checked before it stay registered on this machine, as any typed
	// folder does.
	refs := make([]string, 0, len(paths))
	for _, p := range paths {
		ref, err := r.checkFolder(ctx, p)
		if err != nil {
			return queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
				Result: mustJSON(queue.Result{Refused: err.Error(), Status: http.StatusBadRequest})}
		}
		refs = append(refs, ref)
	}
	// Reported before the job ends, so GET /api/v0/folders lists them
	// by the time the job's result says they are registered.
	r.beat(ctx)
	res := queue.Result{FolderRef: refs[0]}
	if len(refs) > 1 {
		res.FolderRef, res.FolderRefs = "", refs
	}
	return queue.Finish{Status: queue.Finished, Result: mustJSON(res)}
}

// browseWork does a folder list or make job of this machine: its folder (and
// a make's name) came with the take (Spec.FolderArgs). It answers the
// listing or the new folder's path, or why not in one sentence.
func (r *Runner) browseWork(ctx context.Context, sp queue.Spec) queue.Finish {
	refuse := func(msg string) queue.Finish {
		return queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
			Result: mustJSON(queue.Result{Refused: msg, Status: http.StatusBadRequest})}
	}
	args := sp.FolderArgs
	switch {
	case sp.FolderOp == queue.FolderList && len(args) == 1:
		l, err := r.listFolder(ctx, args[0])
		if err != nil {
			return refuse(err.Error())
		}
		return queue.Finish{Status: queue.Finished, Result: mustJSON(queue.Result{Listing: &l})}
	case sp.FolderOp == queue.FolderMake && len(args) == 2:
		made, err := r.makeFolder(ctx, args[0], args[1])
		if err != nil {
			return refuse(err.Error())
		}
		return queue.Finish{Status: queue.Finished, Result: mustJSON(queue.Result{Made: made})}
	case len(args) == 0:
		// Held in control's memory only, and handed out once.
		return refuse("the folder's path is no longer known; send it again")
	}
	return refuse("this runner does not know that folder job; update agentbus on this machine")
}

// checkFolder does a folder job: a folder a person typed,
// checked and registered. A leading ~ is this machine's home (folders.Expand),
// and the folder is registered by its expanded path. Its errors are one
// sentence each, naming no path. A job stopped while the folder was checked
// registers nothing.
func (r *Runner) checkFolder(ctx context.Context, path string) (string, error) {
	path, err := folders.Expand(path, r.userHome())
	if err != nil {
		return "", err
	}
	if err := folders.Check(path); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", errors.New("the folder job was stopped")
	}
	return r.cfg.Folders.Register(path)
}

// listFolder is folders.List, for a folder list job: the folders inside the
// folder at path, on this machine, with this machine's home. It reads names
// only and registers nothing.
func (r *Runner) listFolder(ctx context.Context, path string) (queue.FolderListing, error) {
	home := r.userHome()
	l, err := folders.List(path, home, queue.MaxListed, queue.MaxListedBytes)
	if err != nil {
		return queue.FolderListing{}, err
	}
	if err := ctx.Err(); err != nil {
		return queue.FolderListing{}, errors.New("the folder job was stopped")
	}
	return queue.FolderListing{Path: l.Path, Parent: l.Parent, Home: home, Folders: l.Folders, More: l.More}, nil
}

// makeFolder is folders.Make, for a folder make job: a new folder, name, inside
// the folder at parent on this machine. It registers nothing. A job stopped
// before it ran makes nothing.
func (r *Runner) makeFolder(ctx context.Context, parent, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", errors.New("the folder job was stopped")
	}
	return folders.Make(parent, name, r.userHome())
}

// userHome is the person's home folder on this machine, the ~ of a folder they
// typed: Config.UserHome, or the process's own.
func (r *Runner) userHome() string {
	if r.cfg.UserHome != "" {
		return r.cfg.UserHome
	}
	h, _ := os.UserHomeDir()
	return h
}

// attemptContext is ctx, ended also when the attempt's job is cancelled or
// the attempt is no longer current.
func attemptContext(ctx context.Context, at *attempt) (context.Context, context.CancelFunc) {
	c, stop := context.WithCancel(ctx)
	go func() {
		select {
		case <-at.cancel:
		case <-at.stale:
		case <-c.Done():
		}
		stop()
	}()
	return c, stop
}
