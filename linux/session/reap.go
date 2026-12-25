//go:build unix

package session

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// reapGrace is how long a marked process gets to exit after SIGTERM.
const reapGrace = 3 * time.Second

// markers returns the arguments that identify the processes a host starts
// outside its own process group: the runtime and its children name the root
// directory, and the crash handlers name the database each keeps under it
// (the host keeps the database at <root>/crashinfo and links the place the
// runtime opens by itself, <parent>/crashinfo, to it, so both are named).
func markers(rootDir string) []string {
	root, err := filepath.Abs(rootDir)
	if err != nil {
		root = filepath.Clean(rootDir)
	}
	return []string{
		"--wmpf_root_dir=" + root,
		"--database=" + filepath.Join(filepath.Dir(root), "crashinfo"),
		"--database=" + filepath.Join(root, "crashinfo"),
	}
}

// reap ends every process that carries one of the markers. The runtime's crash
// handler daemonises itself and a GPU process that is starting while the host
// exits can outlive the group signal.
func reap(rootDir string) {
	wanted := markers(rootDir)
	pids := marked(wanted)
	if len(pids) == 0 {
		return
	}
	signalAll(pids, syscall.SIGTERM)
	deadline := time.Now().Add(reapGrace)
	for {
		time.Sleep(100 * time.Millisecond)
		pids = marked(wanted)
		if len(pids) == 0 || !time.Now().Before(deadline) {
			break
		}
	}
	signalAll(pids, syscall.SIGKILL)
}

// marked lists the processes, other than this one, that carry a marker as one
// of their arguments.
func marked(wanted []string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		if carriesMarker(raw, wanted) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// carriesMarker reports whether a command line names a marker as a whole
// argument. The runtime rewrites its command line into one space-separated
// string, so there an argument is a word between spaces.
func carriesMarker(cmdline []byte, wanted []string) bool {
	words := strings.ReplaceAll(string(cmdline), "\x00", " ") + " "
	for _, marker := range wanted {
		if strings.Contains(words, " "+marker+" ") {
			return true
		}
	}
	return false
}

func signalAll(pids []int, signal syscall.Signal) {
	for _, pid := range pids {
		_ = syscall.Kill(pid, signal)
	}
}
