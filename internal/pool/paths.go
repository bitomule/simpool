// Package pool manages the on-disk layout of the simulator pool: groups,
// slots, their flock-based locks and their informational metadata.
//
// The lock file is the single source of truth. meta.json is best-effort
// bookkeeping that can be lost or stale without the pool becoming incorrect:
// if flock says a slot is free, the slot is free.
package pool

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// EnvPoolHome overrides the pool root directory. Used by tests to avoid
// touching the real ~/Library/Developer/SimPool tree.
const EnvPoolHome = "SIMPOOL_HOME"

// Root returns the pool's root directory, creating it if necessary.
// SIMPOOL_HOME is honoured verbatim; no location is special to simpool.
//
// There used to be a guard here refusing any root under one hardcoded
// external volume, on the stated grounds that a pool of multi-GB simulators
// would starve the build cache sharing that volume. The rationale was
// wrong, and measuring it is what showed why: the pool root holds lock
// files (empty — flock lives on the inode) and small meta.json files, 32 KB
// in total for seven slots. The simulators are not in it and never were.
// simpool creates them through `simctl` in the default device set, which
// lives wherever CoreSimulator puts it; that tree measured 31 GB against
// the pool root's 32 KB. Moving SIMPOOL_HOME moves the bookkeeping, not a
// single byte of simulator.
//
// So the guard could not prevent the harm it named, went untested for its
// whole life, and anywhere but one filesystem layout matched nothing at all
// while reading like protection. Please do not reintroduce it: if a pool
// root ever does need refusing, measure the reason first.
func Root() (string, error) {
	root, err := RootPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	return root, nil
}

// RootPath is Root without creating the directory, for callers that must not
// touch the disk (a dry run).
func RootPath() (string, error) {
	if override := os.Getenv(EnvPoolHome); override != "" {
		return override, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Developer", "SimPool"), nil
}

type poolPathError string

func (e poolPathError) Error() string { return string(e) }

var sanitizeRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitize(s string) string {
	s = strings.TrimSpace(s)
	s = sanitizeRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

// groupSep joins the sanitized device and OS parts of a GroupName. It must
// be a character sanitize() can never produce (sanitize only ever emits
// [A-Za-z0-9._-]), or two different (device, osVersion) pairs can collapse
// onto the same GroupName: sanitize("iPhone 17", "Pro_26.3") and
// sanitize("iPhone 17_Pro", "26.3") both used to end in "...17_Pro_26.3"
// when the separator was "_", which sanitize passes through unchanged.
const groupSep = "@"

// GroupName returns the on-disk directory name for a given device+OS pair.
func GroupName(device, osVersion string) string {
	return sanitize(device) + groupSep + sanitize(osVersion)
}

// NamePrefix marks every simulator simpool owns in the (shared, default)
// device set. Every simulator simpool creates gets a name starting with
// this; reap and doctor must refuse to shut down, delete, or otherwise act
// on any device whose name doesn't start with it — the default set also
// holds the user's own simulators (34 of them on the host this was designed
// against),
// and they must never be touched.
const NamePrefix = "SIMPOOL_"

// RootTag returns a short, stable, filesystem- and simctl-name-safe
// fingerprint of a pool root directory. DeviceName folds this into every
// simulator name because the default device set (design decision "opción
// (b)") is a single, machine-wide namespace, while a pool root is not: two
// independent SIMPOOL_HOME roots (e.g. two test suites, or a real pool
// alongside one under test) otherwise produce byte-identical names for
// "their" slot-0, and the name-based recovery path in EnsureProvisioned
// would make the second root silently adopt — and reap could then delete —
// the first root's simulator out from under a live holder.
func RootTag(root string) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		abs = root
	}
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:])[:8]
}

// DeviceName returns the deterministic, pool-wide-unique name simpool gives
// the simulator for one slot of a given pool root, e.g.
// "SIMPOOL_a1b2c3d4_iPhone-17-Pro@26.3_slot-0" for slot 0 of the
// "iPhone 17 Pro" / 26.3 group under root. Deterministic and unique per
// (root, group, slot) so EnsureProvisioned can recover a slot's simulator by
// name alone if meta.json is lost or corrupted — all slots across all pool
// roots now share one device set, so a name collision would be a real leak
// (see RootTag), not just cosmetic.
func DeviceName(root, device, osVersion string, slotNumber int) string {
	return DeviceNameForGroup(root, GroupName(device, osVersion), slotNumber)
}

// DeviceNameForGroup is DeviceName for callers that know a slot only by
// where it lives on disk — its group directory name — rather than by the
// device/OS a caller asked for.
//
// Use this, not DeviceName, whenever the name is being computed to *check*
// a device's identity against meta.json. Deriving the expected name from
// meta.Device/meta.OSVersion makes the guard self-referential: it compares
// what meta claims against what meta claims, so it catches an incoherent
// meta.json but never a coherent one that simply points at another group's
// live simulator. The directory a slot sits in is the authority on which
// group it belongs to; meta.json is explicitly allowed to be stale or
// corrupt (see ReadMeta) and so can never be its own witness.
func DeviceNameForGroup(root, groupName string, slotNumber int) string {
	return fmt.Sprintf("%s%s_%s_slot-%d", NamePrefix, RootTag(root), groupName, slotNumber)
}

// IsPoolName reports whether name looks like a simulator simpool created
// (see NamePrefix). Anything else in the default device set is off-limits.
func IsPoolName(name string) bool {
	return strings.HasPrefix(name, NamePrefix)
}

// GroupDir returns the absolute path of a device+OS group under root.
func GroupDir(root, device, osVersion string) string {
	return filepath.Join(root, GroupName(device, osVersion))
}

var slotDirRe = regexp.MustCompile(`^slot-(\d+)$`)

// SlotDir returns the absolute path of slot N within a group.
func SlotDir(groupDir string, n int) string {
	return filepath.Join(groupDir, "slot-"+strconv.Itoa(n))
}

// SlotNumberOf returns the slot number a slot directory's own name encodes
// ("…/slot-3" -> 3). Reports false for anything that is not a slot
// directory name rather than guessing a number, so a caller handed some
// other path cannot silently act on slot 0.
func SlotNumberOf(dir string) (int, bool) {
	m := slotDirRe.FindStringSubmatch(filepath.Base(dir))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return n, true
}

// ListSlotNumbers returns the slot numbers that already have a directory
// under groupDir, sorted ascending. Missing/unreadable groupDir yields nil.
//
// This silently-empty contract is the right default for every read-only or
// best-effort call site (status, doctor, AcquireSlots/AcquireLease picking a
// free slot number, ReleaseLease's best-effort sweep) — none of them can
// mistake "nothing found" for "confirmed free" in a way that deletes
// anything. A caller that CAN delete something on the strength of this list
// (reapOrphans' `known` set) must not use this: see ListSlotNumbersChecked.
func ListSlotNumbers(groupDir string) []int {
	nums, _ := ListSlotNumbersChecked(groupDir)
	return nums
}

// ListSlotNumbersChecked is ListSlotNumbers but distinguishes "no slots"
// from "could not tell": a genuinely missing groupDir still yields (nil,
// nil), but any other failure (EACCES, EMFILE, ...) yields a non-nil error
// instead of being swallowed into an empty slice. Any caller for whom an
// incomplete listing must read as "still referenced, don't touch" rather
// than "nothing here" — the same fail-safe rule ReadLease and CheckPoison
// already apply to their own reads — must use this, not ListSlotNumbers.
func ListSlotNumbersChecked(groupDir string) ([]int, error) {
	entries, err := os.ReadDir(groupDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var nums []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		m := slotDirRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		nums = append(nums, n)
	}
	sortInts(nums)
	return nums, nil
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j-1] > a[j]; j-- {
			a[j-1], a[j] = a[j], a[j-1]
		}
	}
}

// ListGroupDirs returns all group directories under root.
func ListGroupDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(root, e.Name()))
		}
	}
	return dirs, nil
}

func lockPath(slotDir string) string { return filepath.Join(slotDir, "lock") }
func metaPath(slotDir string) string { return filepath.Join(slotDir, "meta.json") }

// allocLockPath is a group-wide (not per-slot) lock file that serializes
// structural changes to a group's slot directories: creating a brand-new
// slot (first MkdirAll+open of its lock file) and tearing one down
// (os.RemoveAll after a purge). See RemoveSlotDir — without this, a slot's
// lock file could be unlinked by reap in the narrow window after a second
// process has opened it but before it has flocked it, letting that second
// process end up "holding" a deleted, unlinked lock file while a third
// process creates a brand-new one for the same slot number.
func allocLockPath(groupDir string) string { return filepath.Join(groupDir, ".alloc.lock") }

// LockPath and MetaPath are exported accessors for callers (cli, tests)
// that only have a slot directory path, not a live *Slot.
func LockPath(slotDir string) string { return lockPath(slotDir) }
func MetaPath(slotDir string) string { return metaPath(slotDir) }

// IsSlotFree reports whether the slot at slotDir is currently unlocked.
func IsSlotFree(slotDir string) (bool, error) { return IsFree(lockPath(slotDir)) }
