package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/bitomule/simpool/internal/pool"
)

// A simulator nobody holds is shut down once it has been free for the
// release grace (SIMPOOL_RELEASE_GRACE, 60s by default), not when a schedule
// next looks: any simpool command that starts or is asked for the pool's
// state (sweepOwnerless), and every scheduled `reap`, shuts down the slots
// nobody has held for that long. Handing a slot back (releaseAll, `simpool
// release`) shuts nothing down, so the next `with` of a Bazel run reuses
// the booted simulator. With a grace of 0 the hand-back itself shuts down.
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

// EnvReleaseGrace is how long a simulator nobody holds stays booted after
// its last use: minutes (2) or a duration (60s, 2m), like --cold. 0 shuts it
// down the moment it is handed back.
const EnvReleaseGrace = "SIMPOOL_RELEASE_GRACE"

// DefaultReleaseGrace covers the gap between two test targets of one Bazel
// run, a few seconds when they are already built, without holding ~1 GB per
// simulator for minutes after the run ends.
const DefaultReleaseGrace = 60 * time.Second

// releaseGrace resolves EnvReleaseGrace. A value that does not parse falls
// back to the default: a typo must not turn into shutting everything down.
func releaseGrace() time.Duration {
	v := os.Getenv(EnvReleaseGrace)
	if v == "" {
		return DefaultReleaseGrace
	}
	d, err := parseIdleDuration(v)
	if err != nil {
		return DefaultReleaseGrace
	}
	return d
}

// shutdownIfOwnerless shuts down dir's simulator when nobody holds it and
// nobody has used it for the release grace. The caller must hold dir's
// flock. Reports whether it shut one down.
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
	free := reapNow().Sub(meta.LastUsed)
	if grace := releaseGrace(); grace > 0 && free < grace {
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
	if meta.LastUsed.IsZero() {
		fmt.Fprintf(stderr, "simpool: shut down %s (%s): nothing holds it\n", label, meta.UDID)
	} else {
		fmt.Fprintf(stderr, "simpool: shut down %s (%s): nothing holds it, last used %s ago\n", label, meta.UDID, roundAge(free))
	}
	return true
}

// bootedOnPurposeMode is the Meta.Mode of a slot somebody asked to keep
// booted while nobody holds it: `simpool preboot` and `reap --warm`.
const bootedOnPurposeMode = "preboot"

// shutdownReleasedSlot is shutdownIfOwnerless for the moment a session
// hands s back, with its flock still held, so nobody can be handed the slot
// halfway. Only with a grace of 0: otherwise the slot stays booted for the
// next consumer and a later sweep shuts it down. With another process
// waiting for a slot of the group the slot is about to be taken, and is
// left booted for it.
func shutdownReleasedSlot(s *pool.Slot, stderr io.Writer) {
	if releaseGrace() > 0 || pool.HasLiveWaiter(s.GroupDir) {
		return
	}
	shutdownIfOwnerless(s.Root, s.Dir, s.Number, stderr)
}

// shutdownReleasedLease is shutdownReleasedSlot for a slot whose lease was
// just dropped by `simpool release`, which holds no flock of its own. With a
// grace it stamps the release as the slot's last use instead, so the grace
// runs from now and not from when the lease was taken.
func shutdownReleasedLease(root, dir string, stderr io.Writer) {
	groupDir := filepath.Dir(dir)
	n, ok := pool.SlotNumberOf(dir)
	if !ok {
		return
	}
	grace := releaseGrace()
	if grace == 0 && pool.HasLiveWaiter(groupDir) {
		return
	}
	lock, err := pool.LockExistingSlot(groupDir, dir)
	if err != nil || lock == nil {
		return
	}
	defer lock.Release()
	if grace > 0 {
		meta := pool.ReadMeta(dir)
		meta.LastUsed = time.Now()
		_ = pool.WriteMeta(dir, meta)
		return
	}
	shutdownIfOwnerless(root, dir, n, stderr)
}

// sweepOwnerless shuts down every simulator of the pool that nobody has held
// for the release grace: the ones handed back that long ago, and the ones a
// session that died left booted, whose flock the kernel already released.
// One device listing serves the whole pass.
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
