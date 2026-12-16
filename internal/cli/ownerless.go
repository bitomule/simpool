package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/bitomule/simpool/internal/pool"
)

// A simulator nobody holds is shut down the moment that becomes true, not
// when a schedule next looks: a session handing its slot back (releaseAll,
// `simpool release`), and any simpool command that starts or is asked for
// the pool's state (sweepOwnerless) and finds a slot whose holder died
// without handing it back.
//
// This only ever shuts a simulator down. Deleting stays with `reap --purge`.
//
// "Nobody holds it" is deliberately narrow, because an earlier sweep that
// guessed wider shut down live sessions' simulators (see "Idle shutdown" in
// the README): the slot's flock is free, no lease.json exists at all (an
// expired one is not proof that nobody is driving the slot: that stays with
// `--cold`), it is not quarantined, and the device is the slot's own.

// EnvKeepBooted turns the shutdown of free simulators off when set to 1: a
// machine with memory to spare, such as a CI runner that is discarded after the
// build, keeps released simulators booted so the next `with` skips the cold boot
// (about 12s on a quiet Mac, more on a loaded one). The scheduled `reap --cold`
// is not affected: it only runs where somebody installed it.
const EnvKeepBooted = "SIMPOOL_KEEP_BOOTED"

func keepBooted() bool {
	return os.Getenv(EnvKeepBooted) == "1"
}

// shutdownIfOwnerless shuts down dir's simulator when nobody holds it.
// The caller must hold dir's flock. Reports whether it shut one down.
func shutdownIfOwnerless(root, dir string, n int, stderr io.Writer) bool {
	if keepBooted() {
		return false
	}
	groupDir := filepath.Dir(dir)
	label := filepath.Base(groupDir) + "/" + filepath.Base(dir)

	if lease, err := pool.ReadLease(dir); err != nil || lease.Key != "" {
		return false
	}
	meta := pool.ReadMeta(dir)
	if meta.UDID == "" || meta.Mode == bootedOnPurposeMode || pool.CheckPoison(meta).Poisoned() {
		return false
	}
	entry, found, err := findDevice(meta.UDID)
	if err != nil || !found || entry.State != "Booted" {
		return false
	}
	if entry.Name != pool.DeviceNameForGroup(root, filepath.Base(groupDir), n) {
		return false
	}
	if err := idleShutdown(dir, label, meta.UDID, stderr); err != nil {
		fmt.Fprintf(stderr, "simpool: shutting down %s (%s): %v\n", label, meta.UDID, err)
		return false
	}
	fmt.Fprintf(stderr, "simpool: shut down %s (%s): nothing holds it\n", label, meta.UDID)
	return true
}

// bootedOnPurposeMode is the Meta.Mode of a slot somebody asked to keep
// booted while nobody holds it: `simpool preboot` and `reap --warm`.
const bootedOnPurposeMode = "preboot"

// shutdownReleasedSlot is shutdownIfOwnerless for the moment a session
// hands s back, with its flock still held, so nobody can be handed the slot
// halfway. With another process waiting for a slot of the group the slot is
// about to be taken, and is left booted for it.
func shutdownReleasedSlot(s *pool.Slot, stderr io.Writer) {
	if pool.HasLiveWaiter(s.GroupDir) {
		return
	}
	shutdownIfOwnerless(s.Root, s.Dir, s.Number, stderr)
}

// shutdownReleasedLease is shutdownReleasedSlot for a slot whose lease was
// just dropped by `simpool release`, which holds no flock of its own.
func shutdownReleasedLease(root, dir string, stderr io.Writer) {
	groupDir := filepath.Dir(dir)
	n, ok := pool.SlotNumberOf(dir)
	if !ok || pool.HasLiveWaiter(groupDir) {
		return
	}
	lock, err := pool.LockExistingSlot(groupDir, dir)
	if err != nil || lock == nil {
		return
	}
	defer lock.Release()
	shutdownIfOwnerless(root, dir, n, stderr)
}

// sweepOwnerless shuts down every simulator of the pool that nobody holds:
// the ones a session that died left booted, whose flock the kernel already
// released. One device listing serves the whole pass.
func sweepOwnerless(root string, stderr io.Writer) {
	if keepBooted() {
		return
	}
	groups, err := pool.ListGroupDirs(root)
	if err != nil || len(groups) == 0 {
		return
	}
	restore := snapshotDevices()
	defer restore()
	for _, groupDir := range groups {
		if pool.HasLiveWaiter(groupDir) {
			continue
		}
		for _, n := range pool.ListSlotNumbers(groupDir) {
			dir := pool.SlotDir(groupDir, n)
			lock, err := pool.TryLock(pool.LockPath(dir))
			if err != nil {
				continue
			}
			shutdownIfOwnerless(root, dir, n, stderr)
			lock.Release()
		}
	}
}
