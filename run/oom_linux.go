//go:build linux

package run

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// runnerOOMScore is this process's own oom_score_adj, read once: what a
// turn's value is set above. 0, the kernel's default, when it cannot be read.
var runnerOOMScore = sync.OnceValue(func() int {
	v, _ := readOOMScore("/proc/self/oom_score_adj")
	return v
})

// oomPasses bounds how often raiseOOM reads the process table for one start.
const oomPasses = 10

// raiseOOM sets the oom_score_adj of root, a turn's or a command's process
// the runner has just started, above the runner's own (turnOOMScore), and
// says whether root has it, or is gone. Go runs no code of ours between fork
// and exec, so the value is written just after the start returns, and by then
// root may have started others, and they others. Every process a raised one
// starts inherits the value, so the table is read again until a pass finds
// nothing left to raise, as Kubernetes' kubelet does for a container's
// processes: all in root's session, which the runner gave it, and all whose
// parent is one of them. Nothing fails a start.
func raiseOOM(root int) bool {
	return raiseOOMWith(root, turnOOMScore(runnerOOMScore()), readProcs, writeOOMScore)
}

// raiseOOMWith is raiseOOM with the process table and the writer handed in.
func raiseOOMWith(root, v int, read func(minStart int64) ([]proc, error), write func(pid, v int) (raised, ok bool)) bool {
	_, rootOK := write(root, v)
	ours := map[int]bool{root: true}
	for range oomPasses {
		procs, err := read(0)
		if err != nil {
			break
		}
		again := false
		for _, p := range procs {
			if !ours[p.pid] && (p.sid == root || ours[p.ppid]) {
				ours[p.pid], again = true, true
			}
			if p.pid != root && ours[p.pid] {
				if raised, _ := write(p.pid, v); raised {
					again = true
				}
			}
		}
		if !again {
			break
		}
	}
	return rootOK
}

// writeOOMScore raises pid's oom_score_adj to v, and never lowers it: a
// process that set its own higher keeps that. raised: it wrote v; ok: the
// value is v or higher now, or the process is gone.
func writeOOMScore(pid, v int) (raised, ok bool) {
	return raiseOOMFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", v)
}

// raiseOOMFile is writeOOMScore on the file at path.
func raiseOOMFile(path string, v int) (raised, ok bool) {
	cur, read := readOOMScore(path)
	if !read {
		_, err := os.Stat(path)
		return false, os.IsNotExist(err)
	}
	if cur >= v {
		return false, true
	}
	err := os.WriteFile(path, []byte(strconv.Itoa(v)), 0)
	return err == nil, err == nil
}

func readOOMScore(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return v, err == nil
}

// memoryKills is the oom_kill count in memory.events of this process's own
// cgroup (cgroup v2): how many of its processes, and of the cgroups below
// it, any memory killer stopped, the kernel's for the whole machine too
// (Documentation/admin-guide/cgroup-v2.rst). Readable by anyone. False
// where there is no such file: cgroup v1, or no memory controller there.
func memoryKills() (int64, bool) {
	return memoryKillsAt("/proc/self/cgroup", "/sys/fs/cgroup")
}

// memoryKillsAt is memoryKills with the files it reads handed in: self, a
// /proc/<pid>/cgroup, and root, where the cgroup v2 tree is mounted.
func memoryKillsAt(self, root string) (int64, bool) {
	b, err := os.ReadFile(self)
	if err != nil {
		return 0, false
	}
	var dir string
	for _, line := range strings.Split(string(b), "\n") {
		if p, ok := strings.CutPrefix(line, "0::"); ok {
			dir = p
		}
	}
	// A path a cgroup namespace shows from outside it reads "/../..."; it
	// names no folder under root.
	if !strings.HasPrefix(dir, "/") || strings.Contains(dir, "/..") {
		return 0, false
	}
	ev, err := os.ReadFile(filepath.Join(root, dir, "memory.events"))
	if err != nil {
		return 0, false
	}
	sc := bufio.NewScanner(bytes.NewReader(ev))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "oom_kill "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}
