package main

// The tags of the machine's processes, read outside the runner's namespace
// (proctag.Through). In its own user namespace a runner cannot read the
// environment of a process in another namespace but those below its own:
// /proc/<pid>/environ answers EPERM, though the process's stat and a signal
// to it work. Each start makes a new namespace, so a restarted runner read
// no tag of what its earlier namespace's turns left, and the sweep from the
// record stopped none of it (found 2026-12-23 on Linux 5.15, where the
// runner ran in a namespace; GitHub's runners, outside one, never showed
// it). The parent that made the namespace stays outside it for the child's
// whole life (the child ends with it, by Pdeathsig), owns every namespace
// it made, and so reads them all. The child asks it over a socket pair, fd
// 4 of the child; the child takes it before anything starts, with
// close-on-exec, so no agent inherits it.

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/staysup/agentbus/proctag"
)

// procsFD is the child's end of the socket pair.
const procsFD = 4

// procsAsk is the one byte the child sends for each read.
const procsAsk = 'l'

// procsReply is the parent's answer to one ask: proctag.List outside the
// namespace, or OK false when it could not read the processes.
type procsReply struct {
	OK    bool           `json:"ok"`
	Procs []proctag.Proc `json:"procs,omitempty"`
}

// errProcsUnread: the parent did not answer, or could not read the
// processes. Fixed wording.
var errProcsUnread = errors.New("the processes could not be read outside the runner's namespace")

// procsPair makes the socket pair: the parent's end, and the child's end to
// pass as procsFD. Both are close-on-exec here; exec.Cmd hands the child's
// on.
func procsPair() (parent, child *os.File, err error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(fds[0]), "userns-procs"), os.NewFile(uintptr(fds[1]), "userns-procs-child"), nil
}

// serveProcs answers the child's asks on conn with list until the child
// closes its end or asks something else.
func serveProcs(conn io.ReadWriteCloser, list func() ([]proctag.Proc, error)) {
	defer conn.Close()
	enc := json.NewEncoder(conn)
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(conn, b); err != nil || b[0] != procsAsk {
			return
		}
		ps, err := list()
		if err != nil {
			ps = nil
		}
		if enc.Encode(procsReply{OK: err == nil, Procs: ps}) != nil {
			return
		}
	}
}

// procsLimit is how long the parent has to answer one read. A listing takes
// milliseconds; a parent that is paused answers none, and what ends a turn or
// stops the service must not wait on it.
const procsLimit = 5 * time.Second

// procsThrough is the child's read of the processes: one ask to the parent
// on conn at a time. A read with no answer within procsLimit, its wait for
// an earlier ask included, fails as one the parent could not make. That ask
// goes on alone and takes its answer when it comes, so a late answer is never
// taken for a later read's. Once the connection fails, every read does: a
// read that found nothing is never taken for no process running. after is
// time.After, or a stand-in in tests.
func procsThrough(conn io.ReadWriter, after func(time.Duration) <-chan time.Time) func() ([]proctag.Proc, error) {
	asking := make(chan struct{}, 1) // holds one while an ask is out; guards dec and broken
	dec := json.NewDecoder(conn)
	broken := false
	ask := func() (rep procsReply) {
		if broken {
			return procsReply{}
		}
		if _, err := conn.Write([]byte{procsAsk}); err != nil || dec.Decode(&rep) != nil {
			broken = true
			return procsReply{}
		}
		return rep
	}
	return func() ([]proctag.Proc, error) {
		limit := after(procsLimit)
		select {
		case asking <- struct{}{}:
		case <-limit:
			return nil, errProcsUnread
		}
		answer := make(chan procsReply, 1)
		go func() {
			rep := ask()
			<-asking
			answer <- rep
		}()
		select {
		case rep := <-answer:
			if !rep.OK {
				return nil, errProcsUnread
			}
			return rep.Procs, nil
		case <-limit:
			return nil, errProcsUnread
		}
	}
}

// takeProcsFD takes the child's end of the pair, fd procsFD, as a
// connection with close-on-exec, and closes the fd as inherited. nil when
// the parent passed none.
func takeProcsFD() net.Conn {
	var st unix.Stat_t
	if unix.Fstat(procsFD, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return nil
	}
	f := os.NewFile(procsFD, "userns-procs")
	defer f.Close()
	c, err := net.FileConn(f) // a dup, close-on-exec
	if err != nil {
		return nil
	}
	return c
}
