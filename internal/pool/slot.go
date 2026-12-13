package pool

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"time"
)

// DefaultMaxSlotsPerGroup caps how many simulators of the same device+OS
// pair simpool will ever have resident at once. Measured cost is ~1.75GB
// booted per slot (design doc §3); on a machine with only a few GB of spare
// budget, an unbounded pool turns ordinary contention into the exact jetsam
// scenario simpool exists to prevent. Override with SIMPOOL_MAX_SLOTS.
const DefaultMaxSlotsPerGroup = 3

// DefaultMaxSlotsPerGroupSlim is the same cap for a pool that slims its
// simulators (see slim.go), where the measured per-slot cost drops by
// ~4.5x: 265 processes and 4.90GB of phys_footprint stock, 73 and 1.09GB
// slim, on this project's own hardware. Doubling rather than quadrupling
// the cap is deliberate — the saving is measured on an idle simulator, and
// what a slot actually costs under a test run (the app itself, its host
// process, a simulator mid-install) is not a number this project has
// measured yet. Raise it with SIMPOOL_MAX_SLOTS once a machine has proven
// it has the headroom; the point of the default is to be the value nobody
// has to think about, and a default that reaches jetsam is worse than one
// that leaves a little memory unused.
const DefaultMaxSlotsPerGroupSlim = 6

// EnvMaxSlots overrides DefaultMaxSlotsPerGroup.
const EnvMaxSlots = "SIMPOOL_MAX_SLOTS"

// ErrAtCapacity is returned by AcquireSlots when a device+OS group already
// has `max` slots, all busy, and none freed up within the wait window.
var ErrAtCapacity = errors.New("simpool: pool at capacity")

const acquirePollInterval = 2 * time.Second

// firstWaitNotice is how long AcquireSlots stays quiet before saying it is
// queued, and waitNoticeInterval how often it repeats afterwards.
//
// The first one is deliberately short — one poll — because the silence that
// costs is the silence at the start. A node that is told at four seconds
// that six slots are taken and why waits calmly; a node looking at a still
// screen for two minutes gets treated as hung. That is not hypothetical:
// queueing was measured at 21-79ms whenever a slot was usable, so any wait
// long enough to be noticed at all means the group really has nothing free,
// and one acquisition reported 2m01s of it with nothing printed in between.
// Several nodes were peeked, messaged and reported as stuck on exactly that
// evidence, all of them merely in the queue.
//
// Then every 15s rather than every poll: eight lines a minute is a log
// nobody reads, and the point is a heartbeat with a reason attached, not a
// progress bar.
const (
	firstWaitNotice    = acquirePollInterval
	waitNoticeInterval = 15 * time.Second
)

// waitNotice is where AcquireSlots' queue notices are written, as a
// package-level var so tests can capture them without a real pool and
// without racing os.Stderr. Stderr, not stdout: `acquire`'s stdout is the
// shell `export` lines a caller evaluates, and a progress line in there
// would be evaluated too.
var waitNotice io.Writer = os.Stderr

// MaxSlotsPerGroup resolves the effective per-group slot cap:
// SIMPOOL_MAX_SLOTS if set to a positive integer, else the default for
// whichever kind of simulator this pool provisions — slim slots cost a
// fraction of stock ones, so the same machine safely holds more of them.
//
// Every process that applies this cap must resolve it the same way (see
// `reap --max`, which is the enforcement half of the claim-time check), so
// this reads SIMPOOL_SLIM rather than taking a parameter: a launchd job
// inherits almost no environment, and a reaper that thought the pool was
// stock would delete the very slots a slim pool is entitled to keep.
func MaxSlotsPerGroup() int {
	if v := os.Getenv(EnvMaxSlots); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	if SlimEnabled() {
		return DefaultMaxSlotsPerGroupSlim
	}
	return DefaultMaxSlotsPerGroup
}

// Slot is one locked (or lockable) unit of the pool: a device set plus its
// flock and informational metadata.
type Slot struct {
	Root     string
	GroupDir string
	Dir      string
	Number   int
	Device   string
	OSVer    string

	// Renewed marks a slot handed back to a caller that was already
	// holding it — `simpool lease`'s sticky renewal, which is what every
	// `mav tap`/`mav screenshot` in a hot loop hits. It is a property of
	// the claim, not of the slot, which is why it travels on the value the
	// claim returns rather than in meta.json.
	//
	// It exists for exactly one decision: whether hand-out may reset this
	// slot's presentation (see presentation.go). Resetting it on a renewal
	// would be a bug with teeth — a screenshot matrix does `mav sim
	// language set de-DE` and then takes a capture through another
	// `simpool lease` call, so a reconcile on the renewal would put the
	// slot back into Spanish between the two and the matrix would silently
	// shoot fourteen identical languages.
	Renewed bool

	// SharedWith names the OTHER live session already driving this slot
	// under the same lease key, when there is one — the contaminated-
	// readings failure, caught at the moment it happens. Nil in every
	// normal case, including a hot loop renewing its own slot; see
	// ConcurrentLeaseDriver for what it takes to be non-nil. A property of
	// the claim, like Renewed, which is why it travels on the returned
	// value rather than in meta.json.
	//
	// It is information, never a refusal: sharing a key is a legitimate
	// thing to do on purpose (that is what stickiness is), and simpool
	// cannot tell one agent's two tools from two agents. Only the caller
	// knows which it meant.
	SharedWith *LeaseDriver

	lock *Lock
	Meta Meta
}

// DeviceName is the deterministic, pool-wide-unique name of this slot's
// simulator in the (shared, default) device set. See pool.DeviceName.
func (s *Slot) DeviceName() string { return DeviceName(s.Root, s.Device, s.OSVer, s.Number) }

// LockPath is this slot's lock file — the pool's single source of truth.
func (s *Slot) LockPath() string { return lockPath(s.Dir) }

// MetaPath is this slot's informational, non-authoritative metadata file.
func (s *Slot) MetaPath() string { return metaPath(s.Dir) }

// SaveMeta best-effort persists s.Meta to disk.
func (s *Slot) SaveMeta() error { return WriteMeta(s.Dir, s.Meta) }

// LoadMeta refreshes s.Meta from disk.
func (s *Slot) LoadMeta() { s.Meta = ReadMeta(s.Dir) }

// Release drops this slot's lock. After this call the slot may be picked
// up by any other process; the caller must not touch its simulator again.
// It also stamps Meta.LastUsed with the actual release time (best-effort)
// so `reap --cold` measures idleness since the slot was freed, not since it
// was first provisioned at the start of a long-running job.
func (s *Slot) Release() error {
	if s.lock == nil {
		return nil
	}
	s.Meta.LastUsed = time.Now()
	_ = s.SaveMeta()
	err := s.lock.Release()
	s.lock = nil
	return err
}

// AcquireSlots locks `count` slots in the device+osVersion group under
// root. It creates new slot directories as needed but never more than
// `max` total for the group — beyond that it polls (every 2s) for a slot to
// free up until waitTimeout elapses, at which point it returns
// ErrAtCapacity. waitTimeout <= 0 means fail immediately instead of
// polling. On any error, all slots acquired so far in this call are
// released before returning.
//
// Directory creation races between concurrent simpool processes are
// harmless: mkdir merely proposes a slot number, flock() is what actually
// decides ownership, so two processes racing to create slot-N just means
// one of them wins the mkdir and both then race fairly for the lock.
func AcquireSlots(root, device, osVersion string, count, max int, waitTimeout time.Duration) ([]*Slot, error) {
	if count < 1 {
		return nil, fmt.Errorf("count must be >= 1, got %d", count)
	}
	if max < count {
		return nil, fmt.Errorf("--max (%d) must be >= --count (%d)", max, count)
	}

	start := time.Now()
	deadline := start.Add(waitTimeout)
	nextNotice := start.Add(firstWaitNotice)
	var stopWaiting func()
	defer func() {
		if stopWaiting != nil {
			stopWaiting()
		}
	}()
	for {
		slots, err := tryAcquireSlots(root, device, osVersion, count, max)
		if !errors.Is(err, ErrAtCapacity) {
			return slots, err
		}
		if waitTimeout > 0 && stopWaiting == nil {
			stopWaiting = markWaiting(GroupDir(root, device, osVersion))
		}
		if waitTimeout > 0 && !time.Now().After(deadline) && !time.Now().Before(nextNotice) {
			// The refusal this loop is sitting on already enumerates, slot
			// by slot, WHY each one could not be handed over — that is what
			// atCapacityError builds. Until now it was only ever printed
			// when the wait gave up, so the whole time it would have been
			// useful nobody saw it. Printing it here is not new information,
			// it is the same information at the moment it answers the
			// question the caller actually has.
			//
			// The per-slot reason is the load-bearing half, not the elapsed
			// time: "three quarantined, three leased" tells a reader
			// something is wrong, and "six busy" tells them to wait. A bare
			// "still waiting" would have prevented none of the confusion
			// this exists for.
			reason := "no slot available"
			var ce *capacityError
			if errors.As(err, &ce) {
				reason = ce.Summary()
			}
			fmt.Fprintf(waitNotice, "simpool: waiting %s for a slot in %s — %s\n", time.Since(start).Round(time.Second), GroupName(device, osVersion), reason)
			nextNotice = time.Now().Add(waitNoticeInterval)
		}
		if waitTimeout <= 0 || time.Now().After(deadline) {
			// tryAcquireSlots' own error already names the group, the cap
			// and — one line per slot — why each individual slot was
			// refused (see atCapacityError). It used to be replaced here
			// with a flat "%s has %d slot(s), all busy", which threw that
			// away and asserted "all busy" about slots that were often
			// quarantined or leased rather than busy at all.
			if waitTimeout > 0 {
				// On its own line, not appended to the message's closing
				// advice sentence: that message is multi-line now, and a
				// trailing "(waited 30s)" read as if waiting were part of
				// the remediation rather than what this call just did.
				return nil, fmt.Errorf("%w\ngave up after waiting %s", err, time.Since(start).Round(time.Second))
			}
			return nil, err
		}
		time.Sleep(acquirePollInterval)
	}
}

func tryAcquireSlots(root, device, osVersion string, count, max int) ([]*Slot, error) {
	groupDir := GroupDir(root, device, osVersion)
	if err := os.MkdirAll(groupDir, 0o755); err != nil {
		return nil, err
	}

	var acquired []*Slot
	release := func() {
		for _, s := range acquired {
			s.Release()
		}
	}

	// resident tracks every slot number that has (or, by the end of this
	// call, will have) a directory under groupDir — free, busy, purged, or
	// mid-creation, it doesn't matter: a directory existing at all is what
	// costs a slot number against `max`. Seeded from disk once and kept in
	// sync locally as this call creates new ones, so `max` is enforced
	// against the group's actual footprint instead of the previous
	// highest-numbered slot ever created (which undercounted after a purge
	// freed up a low-numbered gap, and overcounted a group that simply
	// hasn't used its low numbers yet).
	existing := ListSlotNumbers(groupDir)
	resident := make(map[int]bool, len(existing))
	for _, n := range existing {
		resident[n] = true
	}

	// refusals records why each slot this call could not take was refused,
	// so ErrAtCapacity can name the actual obstacle per slot — see
	// atCapacityError.
	// taken records the slot numbers this call already holds, so the
	// later passes never re-claim one. flock is per open file description,
	// so a second claim from this same process would succeed.
	taken := map[int]bool{}

	// One entry per slot, not one per attempt. Acquisition walks `existing`
	// more than once — pass one takes only slots that already satisfy the
	// request, pass three reconsiders the rest — and a slot refused in pass
	// one is not in `taken`, so it was refused again in pass three and
	// listed twice. Harmless while this text only appeared once, on giving
	// up; now that the same enumeration is printed every 15s while queueing,
	// a group of six busy slots would report twelve. The later verdict
	// replaces the earlier one: it is the more recent observation of the
	// same slot.
	var refusals []SlotRefusal
	refusedAt := map[int]int{}
	refuse := func(n int, av Availability) (bool, error) {
		r := SlotRefusal{Number: n, Availability: av}
		if i, seen := refusedAt[n]; seen {
			refusals[i] = r
			return false, nil
		}
		refusedAt[n] = len(refusals)
		refusals = append(refusals, r)
		return false, nil
	}

	// atUseCap records that a claim was refused because the GROUP is at its
	// --max slots in use, not because anything is wrong with the slot that
	// was asked for. Every loop below stops on it: once the group is full
	// there is nothing for a later pass to find, and walking on would build
	// a refusal list describing slots as obstacles when they are simply
	// other people's work in progress.
	var atUseCap []slotUse
	capped := false

	take := func(n int) (bool, error) {
		dir := SlotDir(groupDir, n)

		lock, outcome, uses, err := claimSlotLockCapped(groupDir, dir, n, max, taken, "")
		if err != nil {
			return false, err
		}
		if outcome == claimOverUseCap {
			capped, atUseCap = true, uses
			return false, nil
		}
		if lock == nil {
			return refuse(n, Availability{State: SlotBusy})
		}

		// The same computation `simpool status` reports and
		// claimSlotForLease decides by (see SlotState), minus the flock
		// this call now holds. Two things it decides here that this path
		// has always had to decide for itself: an unreadable lease.json is
		// never read as "no lease" (SlotUnverifiable), and a live lease
		// belonging to someone else reserves the slot even though a lease
		// deliberately never holds the flock — `with`/`acquire` would
		// otherwise silently steal a slot out from under an active MAV
		// hot-loop session. Safe to check outside the allocation lock: our
		// TryLock above already succeeded inside it, so no concurrent
		// AcquireLease call can write a *new* lease for this slot from
		// here on (its own claimSlotForLease would see the flock we hold as
		// busy) — only a lease written before we got here can be found, and
		// the allocation lock's ordering guarantees we would see it.
		//
		// The key passed is "": `with`/`acquire` hold no lease of their
		// own, so they never qualify for ownLeaseResidue's same-key
		// exemption — a slot carrying a lease session's live residue stays
		// quarantined against them exactly as before.
		av := slotAvailabilityLocked(dir, "")
		meta := av.Meta
		switch av.State {
		case SlotFree:
		case SlotQuarantined:
			// The previous holder died abruptly (SIGKILL to simpool itself,
			// not its process group — design doc §4's one accepted failure
			// window) and its consumer may still be running even though the
			// flock is free. Handing this slot to a new owner as-is would
			// put two consumers on one simulator, exactly what simpool
			// exists to prevent — so try to reclaim it first: only ever
			// kills a `with`-spawned process group whose recorded identity
			// (its own start time, fingerprinted under a fixed,
			// locale/timezone-independent environment — see
			// procs.ProcessStartTime) still matches a currently-alive
			// leader process (see AttemptRecovery); never based on
			// LiveConsumers alone, and never when the liveness check itself
			// failed to complete (PoisonedByCheckFailure).
			if !AttemptRecovery(root, dir, n, GroupName(device, osVersion), &meta, av.Poison) {
				// Couldn't verify identity (or the kill didn't stick, or
				// the check itself failed) — quarantine exactly as before
				// this feature existed and skip to the next candidate slot.
				lock.Release()
				return refuse(n, av)
			}
		default:
			lock.Release()
			return refuse(n, av)
		}

		s := &Slot{
			Root:     root,
			GroupDir: groupDir,
			Dir:      dir,
			Number:   n,
			Device:   device,
			OSVer:    osVersion,
			lock:     lock,
			Meta:     meta,
		}
		acquired = append(acquired, s)
		taken[n] = true
		return true, nil
	}

	matching, reconfigurable := dispatchOrder(groupDir, existing)

	// Pass one takes only slots that already satisfy the request, so the
	// common case is the 1.5s path and nothing is reconfigured.
	for _, n := range matching {
		if len(acquired) >= count || capped {
			break
		}
		ok, err := take(n)
		if err != nil {
			release()
			return nil, err
		}
		_ = ok
	}

	// Then new slot numbers, while the group is under its cap: a request
	// nothing resident can serve should ADD a slot that can, not strip one
	// that already serves somebody else. The cap is unchanged by any of
	// this — a profile is a property of a slot inside the device+OS group,
	// never a group of its own — so the group still tops out at `max`
	// simulators however many distinct profiles are in play.
	// This is the one branch of acquisition that ADDS a simulator to the
	// machine, and therefore the only one where a free-memory floor can
	// decline without failing a job that could have run: everything below
	// it, plus AcquireSlots' own poll loop, waits for a resident slot
	// instead. coldBootFloor has the whole reasoning, including what it
	// deliberately does not decline.
	//
	// Measured once per tryAcquireSlots call, not once per slot: the
	// simulators this loop's slots eventually cost are booted later, by
	// EnsureProvisioned, so nothing inside the loop moves the number. The
	// poll loop re-enters this function every 2s, which is where the
	// re-reading happens.
	coldFloorNote := ""
	if len(acquired) < count && len(resident) < max && !capped {
		// A fallback is a resident slot this call could still end up on
		// without creating one — either because a later pass can take it,
		// or because waiting for it is something that ends.
		fallbacks := 0
		for _, n := range existing {
			if taken[n] {
				continue
			}
			i, refused := refusedAt[n]
			if !refused {
				// Never refused, only skipped for not matching --need: the
				// reconfigure pass below can still take it, with no wait
				// and nothing created.
				fallbacks++
				continue
			}
			switch refusals[i].Availability.State {
			case SlotBusy, SlotLeased:
				// Somebody else's work in progress, and work in progress
				// ends. This is the queue the floor is choosing over a boot.
			default:
				// Quarantined and unverifiable are deliberately absent: they
				// do not clear by waiting, so counting them would let this
				// decline a request that then has nothing to wait for.
				continue
			}
			fallbacks++
		}
		coldFloorNote = coldBootFloor(fallbacks, count-len(acquired))
	}

	next := 0
	for coldFloorNote == "" && len(acquired) < count && len(resident) < max && !capped {
		for resident[next] {
			next++
		}
		ok, err := take(next)
		if err != nil {
			release()
			return nil, err
		}
		resident[next] = true
		next++
		_ = ok
	}

	// Only with the group full does a request reconfigure a slot that does
	// not match — the 25-40s path, and the last resort rather than the
	// default it used to be. EnsureProvisioned does the actual reconcile.
	// Slots this call already holds are skipped by number: flock is per
	// open file description, so a second claim from this same process would
	// succeed and hand one slot out twice. Matching slots refused in pass one
	// are walked again so their refusal reflects the latest observation.
	for _, n := range append(append([]int{}, matching...), reconfigurable...) {
		if len(acquired) >= count || capped {
			break
		}
		if taken[n] {
			continue
		}
		ok, err := take(n)
		if err != nil {
			release()
			return nil, err
		}
		_ = ok
	}

	if len(acquired) < count {
		// Every slot this call already claimed is about to be given back by
		// release() below, purely because acquisition is all-or-nothing and
		// the group came up short of count — that is not a refusal, but
		// atCapacityError's enumeration must still account for it, or it
		// silently lists fewer slots than the max it names in the same
		// sentence (see SlotRefusal).
		for _, s := range acquired {
			refusals = append(refusals, SlotRefusal{Number: s.Number, TakenThenReleased: true})
		}
		release()
		if capped {
			// The group is not short of slots, it is short of FREE ones:
			// somebody else is using --max of them right now. Reporting
			// that as the residency cap would send the reader to `reap` or
			// to raising --max, when what they are actually in is a queue
			// that clears on its own.
			return nil, atUseCapError(GroupName(device, osVersion), "", max, atUseCap)
		}
		if coldFloorNote != "" {
			// The group is NOT at its cap — it could have grown and chose
			// not to. Reporting that as capacity would advise raising --max,
			// the one remedy that cannot help here.
			return nil, atMemoryFloorError(GroupName(device, osVersion), refusals, coldFloorNote)
		}
		return nil, atCapacityError(GroupName(device, osVersion), "", max, refusals)
	}

	return acquired, nil
}

// dispatchOrder splits a group's resident slots into the order every
// acquisition path — `with`, `acquire` and `lease` alike — walks them.
//
// matching holds the slots that already satisfy --need, leanest first and
// most-recently-used first within that. A warm slot still has its simulator
// booted and the consumer's app installed, so reusing it skips a ~30s boot
// and a reinstall. Leanest first because a capability costs real memory —
// measured idle, a slim slot sums 229-345 MB of resident memory and the same
// slot with photos and spotlight both enabled sums 1260 MB — and an ordinary
// run must not land on the group's only photos slot and force the next photo
// job to pay a reconfigure for it.
//
// reconfigurable holds the rest, least-recently-used first. Reconfiguring
// reboots the simulator, so warmth buys nothing there, and the most recently
// used slot is the one most likely to still be in somebody's hands without a
// live lease — a MAV session pinned by UDID, a lease that lapsed a minute
// ago. A `lease --need photos` on the iPhone Duo group rebooted exactly that
// slot while another, already capable, sat free.
func dispatchOrder(groupDir string, existing []int) (matching, reconfigurable []int) {
	want := RequestedCategories()
	metas := make(map[int]Meta, len(existing))
	for _, n := range existing {
		metas[n] = ReadMeta(SlotDir(groupDir, n))
		if Satisfies(metas[n].Capabilities, want) {
			matching = append(matching, n)
		} else {
			reconfigurable = append(reconfigurable, n)
		}
	}
	sort.SliceStable(matching, func(i, j int) bool {
		mi, mj := metas[matching[i]], metas[matching[j]]
		si, sj := SurplusCategories(mi.Capabilities, want), SurplusCategories(mj.Capabilities, want)
		if si != sj {
			return si < sj
		}
		return mi.LastUsed.After(mj.LastUsed)
	})
	sort.SliceStable(reconfigurable, func(i, j int) bool {
		return metas[reconfigurable[i]].LastUsed.Before(metas[reconfigurable[j]].LastUsed)
	})
	return matching, reconfigurable
}

// AcquireSlotByNumber locks EXACTLY slot n of the device+osVersion group
// under root — never any other slot number, and never AcquireSlots' own
// most-recently-used-first substitution. Returns (nil, nil) if that exact
// slot is currently busy (held by someone else); the caller decides what to
// do (see RunPreboot).
//
// This exists for `simpool preboot`: it reserves --count distinct slot
// numbers with a single AcquireSlots(count) call (the only moment more than
// one of this group's flocks is ever held at once, and only for the near-
// instant directory-bookkeeping step, not the ~110s each one then spends
// booting), immediately releases all of them, and re-claims them one at a
// time — by NUMBER, through this function — right before provisioning each
// one. Re-claiming through AcquireSlots itself instead would not work: its
// most-recently-used-first policy (the right choice for `with`/`acquire`/
// `lease`, which want a warm slot back) would simply keep handing preboot
// the one slot it just warmed and released, since that slot is now the
// most-recently-used free one in the group — --count 3 would silently warm
// the same single slot three times and never touch the other two numbers
// this call already reserved.
func AcquireSlotByNumber(root, device, osVersion string, n int) (*Slot, error) {
	groupDir := GroupDir(root, device, osVersion)
	dir := SlotDir(groupDir, n)
	lock, err := claimSlotLock(groupDir, dir)
	if err != nil {
		return nil, err
	}
	if lock == nil {
		return nil, nil // busy
	}
	return &Slot{
		Root:     root,
		GroupDir: groupDir,
		Dir:      dir,
		Number:   n,
		Device:   device,
		OSVer:    osVersion,
		lock:     lock,
		Meta:     ReadMeta(dir),
	}, nil
}

// withGroupAllocLock serializes structural mutations to a group's slot
// directories — creating a brand-new one, or removing a purged one (see
// RemoveSlotDir) — under a single, group-wide lock file distinct from any
// individual slot's own lock. See allocLockPath for why this exists.
func withGroupAllocLock(groupDir string, fn func() error) error {
	l, err := lockBlocking(allocLockPath(groupDir))
	if err != nil {
		return err
	}
	defer l.Release()
	return fn()
}

// claimSlotLock ensures dir exists and returns an exclusive lock on its
// lock file, or (nil, nil) if it's currently busy — never an error for
// that case. The mkdir+open+flock-attempt runs inside the group's short-
// lived allocation lock (see allocLockPath), which is released again
// before this returns: it is serialized against reap's RemoveAll of a
// purged slot directory (see RemoveSlotDir) — without that, a process that
// has opened but not yet flocked a slot's lock file could end up holding a
// flock on an inode reap has since unlinked, while a third process creates
// a brand-new lock file for the same slot number — two holders, one slot.
//
// Deliberately scoped to just that brief structural step, not to whatever
// the caller does with the returned lock afterward: holding the group-wide
// allocation lock across a caller's own, potentially slow follow-up work
// (a poisoned-slot recovery's synchronous `simctl shutdown`, measured at
// ~1s) used to mean one stuck recovery blocked every *other* acquisition
// attempt in the same group — not just for the slot in question, but the
// mkdir+TryLock step of any concurrent take()/claimSlotForLease call for
// any slot number, since they all funnel through this same allocation
// lock. See AcquireLease's history (lease.go) for where that used to bite.
func claimSlotLock(groupDir, dir string) (*Lock, error) {
	lock, _, _, err := claimSlotLockCapped(groupDir, dir, -1 /*n, unused*/, 0 /*max: no use cap*/, nil, "")
	return lock, err
}

// mkdirAllSlot is the slot-directory creation step claimSlotLockCapped runs
// inside the group allocation lock. Named rather than inlined only so that
// step reads as one thing next to the census beside it.
func mkdirAllSlot(dir string) error { return os.MkdirAll(dir, 0o755) }

// LockExistingSlot is claimSlotLock for a caller that must NOT create the
// slot it is locking: it takes the group allocation lock, confirms dir still
// exists, and only then opens and flocks its lock file, releasing the
// allocation lock again before returning. (nil, nil) means "busy, or gone" —
// neither is an error for the one caller this exists for.
//
// The difference from a bare TryLock matters only for a caller that goes on
// to DELETE the slot, which is why nothing needed it until reap's --max pass.
// RemoveSlotDir's contract is that a slot's lock file is never unlinked in
// the window after another process has opened it but before it has flocked
// it — but that guarantee only covers openers whose open+flock is itself
// inside the allocation lock, which is exactly what claimSlotLock does and
// what a bare TryLock does not. Without it: a peer holding slot n's flock
// RemoveAll's the directory; this caller's TryLock opens the still-linked
// lock file; the peer unlinks it and releases; this caller's flock then
// succeeds on an orphaned inode while a fresh claimant takes the recreated
// slot n through claimSlotLock on the new one — two processes each holding
// "the" lock for slot n, one of them about to delete its simulator.
//
// Deliberately no MkdirAll: resurrecting a directory a peer just removed
// would recreate the very slot the group is trying to shed.
func LockExistingSlot(groupDir, dir string) (*Lock, error) {
	var lock *Lock
	err := withGroupAllocLock(groupDir, func() error {
		if _, serr := os.Stat(dir); serr != nil {
			if os.IsNotExist(serr) {
				return nil // a peer removed it; nothing to lock
			}
			return serr
		}
		l, terr := TryLock(lockPath(dir))
		if terr != nil {
			if terr == ErrBusy {
				return nil
			}
			return terr
		}
		lock = l
		return nil
	})
	if err != nil {
		return nil, err
	}
	return lock, nil
}

// RemoveSlotDirAbove deletes dir only if, re-counted INSIDE the group
// allocation lock at the moment of removal, the group still has more than
// max slots. Reports whether it removed anything.
//
// The re-count has to happen here, under this exact lock, and not in the
// caller: every peer's RemoveSlotDir funnels through the same allocation
// lock, so this is the only place where "how many slots does this group
// have" and "remove one" are a single atomic decision. A caller that counts
// first and calls RemoveSlotDir second leaves a window in which a peer's
// removal lands between the two, and the group ends up one slot BELOW its
// own cap — a healthy simulator deleted for nothing, and an acquisition
// paying a cold boot to put it back.
//
// The caller must still hold dir's own lock across this call, exactly as
// RemoveSlotDir requires.
func RemoveSlotDirAbove(groupDir, dir string, max int) (removed bool, err error) {
	err = withGroupAllocLock(groupDir, func() error {
		nums, lerr := ListSlotNumbersChecked(groupDir)
		if lerr != nil {
			return lerr
		}
		if len(nums) <= max {
			return nil
		}
		removed = true
		return os.RemoveAll(dir)
	})
	return removed, err
}

// RemoveSlotDir deletes a slot directory in its entirety. Callers (reap)
// must hold that slot's own lock across this call — this only additionally
// serializes against AcquireSlots' take() via the group allocation lock, so
// a slot's lock file is never unlinked in the window after some other
// process has opened it but before it has flocked it (see
// allocLockPath/withGroupAllocLock).
func RemoveSlotDir(groupDir, dir string) error {
	return withGroupAllocLock(groupDir, func() error {
		return os.RemoveAll(dir)
	})
}
