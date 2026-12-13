package pool

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bitomule/simpool/internal/procs"
)

// A process waiting for a slot of a group leaves a marker in the group's
// directory for as long as it waits. A process that is about to hand its
// slot back reads the markers: with somebody waiting, the slot is about to
// be taken, and shutting its simulator down would only make that waiter pay
// a cold boot for nothing.
const waitingPrefix = "waiting."

func waitingPath(groupDir string, pid int) string {
	return filepath.Join(groupDir, waitingPrefix+strconv.Itoa(pid))
}

// markWaiting records that the calling process is waiting for a slot of
// groupDir. The returned func removes the marker. A marker that cannot be
// written is not an error: the only cost is a waiter that does not hold off
// a shutdown.
func markWaiting(groupDir string) func() {
	path := waitingPath(groupDir, os.Getpid())
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		return func() {}
	}
	return func() { _ = os.Remove(path) }
}

// HasLiveWaiter reports whether another live process is waiting for a slot
// of groupDir. Markers of dead processes (a waiter that was killed) are
// removed on the way.
func HasLiveWaiter(groupDir string) bool {
	entries, err := os.ReadDir(groupDir)
	if err != nil {
		return false
	}
	found := false
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), waitingPrefix)
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(rest)
		if err != nil || pid == os.Getpid() {
			continue
		}
		if procs.Alive(pid) {
			found = true
			continue
		}
		_ = os.Remove(filepath.Join(groupDir, e.Name()))
	}
	return found
}
