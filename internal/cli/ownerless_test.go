package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bitomule/simpool/internal/pool"
	"github.com/bitomule/simpool/internal/simctl"
)

// twoHeldSlots acquires slots 0 and 1 of TestDevice@1.0, each with its own
// Booted simulator, the way a `with` leaves them while its test runs.
func twoHeldSlots(t *testing.T) (*idleFakes, string, []*pool.Slot) {
	t.Helper()
	root := t.TempDir()
	udids := []string{"held-udid-0", "held-udid-1"}
	f := installIdleFakes(t, root, "TestDevice@1.0",
		map[string]int{udids[0]: 0, udids[1]: 1},
		map[string]string{udids[0]: "Booted", udids[1]: "Booted"})
	slots, err := pool.AcquireSlots(root, "TestDevice", "1.0", 2, 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, s := range slots {
			s.Release()
		}
	})
	for _, s := range slots {
		s.Meta.UDID = udids[s.Number]
		s.Meta.Mode = "with"
		if err := s.SaveMeta(); err != nil {
			t.Fatal(err)
		}
	}
	return f, root, slots
}

func TestReleaseAll_ShutsDownTheSlotItHandsBackAndNotOneStillInUse(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "0")
	f, _, slots := twoHeldSlots(t)
	released, inUse := slots[0], slots[1]

	releaseAll([]*pool.Slot{released})

	if len(f.shut) != 1 || f.shut[0] != "held-udid-0" {
		t.Fatalf("the released slot's simulator must be shut down and the one in use left booted, shut=%v", f.shut)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("handing a slot back only shuts down, never deletes, deleted=%v", f.deleted)
	}
	if !f.markerOn[0] {
		t.Fatal("the shutdown ran without the marker that tells an acquirer to wait for it")
	}
	if _, err := os.Stat(pool.LockPath(inUse.Dir)); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseAll_LeavesTheSimulatorBootedWhenAnotherProcessWaitsForThatGroup(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "0")
	f, _, slots := twoHeldSlots(t)
	waiter := filepath.Join(slots[0].GroupDir, "waiting."+strconv.Itoa(os.Getppid()))
	if err := os.WriteFile(waiter, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	releaseAll([]*pool.Slot{slots[0]})

	if len(f.shut) != 0 {
		t.Fatalf("with a live waiter the slot is about to be taken and must stay booted for it, shut=%v", f.shut)
	}
}

func TestReleaseAll_IgnoresAWaiterThatIsDead(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "0")
	f, _, slots := twoHeldSlots(t)
	waiter := filepath.Join(slots[0].GroupDir, "waiting.2147483646")
	if err := os.WriteFile(waiter, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	releaseAll([]*pool.Slot{slots[0]})

	if len(f.shut) != 1 {
		t.Fatalf("a waiter that was killed must not keep a simulator booted, shut=%v", f.shut)
	}
	if _, err := os.Stat(waiter); !os.IsNotExist(err) {
		t.Fatalf("the dead waiter's marker must be cleaned up, stat err = %v", err)
	}
}

func TestAcquireSlots_LeavesAWaitingMarkerOnlyWhileItWaits(t *testing.T) {
	root := t.TempDir()
	held, err := pool.AcquireSlots(root, "TestDevice", "1.0", 1, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held[0].Release()
	groupDir := pool.GroupDir(root, "TestDevice", "1.0")
	marker := filepath.Join(groupDir, "waiting."+strconv.Itoa(os.Getpid()))

	done := make(chan error, 1)
	go func() {
		_, err := pool.AcquireSlots(root, "TestDevice", "1.0", 1, 1, 3*time.Second)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a process waiting for a slot never left its marker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := <-done; err == nil {
		t.Fatal("the wait should have given up at capacity")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the marker must be gone once the wait ended, stat err = %v", err)
	}
}

func lockedSlot(t *testing.T, dir string) {
	t.Helper()
	lock, err := pool.TryLock(pool.LockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Release() })
}

func shutIfOwnerless(root, dir string) (bool, string) {
	var stderr bytes.Buffer
	n, _ := pool.SlotNumberOf(dir)
	return shutdownIfOwnerless(root, dir, n, &stderr), stderr.String()
}

func TestShutdownIfOwnerless_NeverTouchesASlotThatSomebodyMayStillUse(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, root, dir string)
	}{
		{"a live lease", func(t *testing.T, root, dir string) {
			if err := pool.WriteLease(dir, pool.Lease{Key: "agent", ExpiresAt: time.Now().Add(5 * time.Minute)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"an expired lease", func(t *testing.T, root, dir string) {
			if err := pool.WriteLease(dir, pool.Lease{Key: "agent", ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"a slot kept booted by preboot or --warm", func(t *testing.T, root, dir string) {
			meta := pool.ReadMeta(dir)
			meta.Mode = bootedOnPurposeMode
			if err := pool.WriteMeta(dir, meta); err != nil {
				t.Fatal(err)
			}
		}},
		{"a device that is not the slot's own", func(t *testing.T, root, dir string) {
			findDevice = func(udid string) (simctl.DeviceEntry, bool, error) {
				return simctl.DeviceEntry{UDID: udid, Name: "My iPhone", State: "Booted", IsAvailable: true}, true, nil
			}
		}},
		{"a device that is already shut down", func(t *testing.T, root, dir string) {
			findDevice = func(udid string) (simctl.DeviceEntry, bool, error) {
				return simctl.DeviceEntry{UDID: udid, Name: pool.DeviceNameForGroup(root, "TestDevice@1.0", 0), State: "Shutdown", IsAvailable: true}, true, nil
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, root, dir, _ := coldPoolSlot(t, time.Hour)
			installBootedState(t, root)
			c.setup(t, root, dir)
			lockedSlot(t, dir)

			shut, out := shutIfOwnerless(root, dir)

			if shut || len(f.shut) != 0 || len(f.deleted) != 0 {
				t.Fatalf("must not shut down or delete, shut=%v deleted=%v\n%s", f.shut, f.deleted, out)
			}
		})
	}
}

// installBootedState makes the fixture's device read as Booted under its
// own correct name, which is the one state this feature acts on.
func installBootedState(t *testing.T, root string) {
	t.Helper()
	orig := findDevice
	t.Cleanup(func() { findDevice = orig })
	findDevice = func(udid string) (simctl.DeviceEntry, bool, error) {
		return simctl.DeviceEntry{UDID: udid, Name: pool.DeviceNameForGroup(root, "TestDevice@1.0", 0), State: "Booted", IsAvailable: true}, true, nil
	}
}

func TestShutdownIfOwnerless_NeverTouchesAQuarantinedSlot(t *testing.T) {
	f, root, dir := quarantinedPool(t, "Booted")
	lockedSlot(t, dir)

	shut, out := shutIfOwnerless(root, dir)

	if shut || len(f.shut) != 0 || len(f.deleted) != 0 {
		t.Fatalf("a quarantined slot is somebody's and must not be shut down here, shut=%v deleted=%v\n%s", f.shut, f.deleted, out)
	}
}

func TestShutdownIfOwnerless_ShutsDownASlotNobodyHolds(t *testing.T) {
	f, root, dir, udid := coldPoolSlot(t, time.Hour)
	installBootedState(t, root)
	lockedSlot(t, dir)

	shut, out := shutIfOwnerless(root, dir)

	if !shut || len(f.shut) != 1 || f.shut[0] != udid {
		t.Fatalf("a booted slot nobody holds must be shut down, shut=%v\n%s", f.shut, out)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("only shuts down, never deletes, deleted=%v", f.deleted)
	}
}

func TestSweepOwnerless_ShutsDownTheOrphanedSlotAndNotTheHeldOne(t *testing.T) {
	f, root, slots := twoHeldSlots(t)
	orphan, held := slots[0], slots[1]
	orphan.Release()
	lastUsedAgo(t, orphan.Dir, 2*DefaultReleaseGrace)

	var stderr bytes.Buffer
	sweepOwnerless(root, &stderr)

	if len(f.shut) != 1 || f.shut[0] != "held-udid-0" {
		t.Fatalf("the slot nobody holds must be shut down and the held one left booted (held=%s), shut=%v\n%s", held.Dir, f.shut, stderr.String())
	}
	if len(f.deleted) != 0 {
		t.Fatalf("the sweep only shuts down, deleted=%v", f.deleted)
	}
}

func TestSweepOwnerless_LeavesAGroupAloneWhileSomebodyWaitsForIt(t *testing.T) {
	f, root, slots := twoHeldSlots(t)
	slots[0].Release()
	lastUsedAgo(t, slots[0].Dir, 2*DefaultReleaseGrace)
	waiter := filepath.Join(slots[1].GroupDir, "waiting."+strconv.Itoa(os.Getppid()))
	if err := os.WriteFile(waiter, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	sweepOwnerless(root, &bytes.Buffer{})

	if len(f.shut) != 0 {
		t.Fatalf("a slot a waiter is about to take must stay booted, shut=%v", f.shut)
	}
}

func TestRunStatus_ShutsDownASlotNobodyHoldsBeforeListingIt(t *testing.T) {
	f, root, slots := twoHeldSlots(t)
	slots[0].Release()
	lastUsedAgo(t, slots[0].Dir, 2*DefaultReleaseGrace)
	t.Setenv(pool.EnvPoolHome, root)

	var stdout, stderr bytes.Buffer
	if code := RunStatus(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("status exited %d: %s", code, stderr.String())
	}

	if len(f.shut) != 1 || f.shut[0] != "held-udid-0" {
		t.Fatalf("status must shut down the orphaned slot and leave the held one, shut=%v\n%s", f.shut, stderr.String())
	}
	if !strings.Contains(stderr.String(), "nothing holds it") {
		t.Fatalf("status must say what it shut down, got:\n%s", stderr.String())
	}
}

func TestWarmFloor_MarksTheSlotItBootsSoNothingShutsItDownAgain(t *testing.T) {
	root := t.TempDir()
	groupDir := pool.GroupDir(root, "TestDevice", "1.0")
	dir := pool.SlotDir(groupDir, 0)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	udid := "warm-udid"
	if err := pool.WriteMeta(dir, pool.Meta{UDID: udid, Mode: "with", LastUsed: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	installIdleFakes(t, root, filepath.Base(groupDir), map[string]int{udid: 0}, map[string]string{udid: "Shutdown"})
	withFreeMemory(t, 0.9, true)

	enforceWarmFloor(root, groupDir, 1, false, &bytes.Buffer{}, &bytes.Buffer{})

	if got := pool.ReadMeta(dir).Mode; got != bootedOnPurposeMode {
		t.Fatalf("a slot --warm booted on purpose must be marked so, Mode = %q", got)
	}
}

func TestRunRelease_ShutsDownTheSlotWhoseLeaseItDropped(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "0")
	f, root, dir, udid := coldPoolSlot(t, time.Hour)
	installBootedState(t, root)
	if err := pool.WriteLease(dir, pool.Lease{Key: "agent", ExpiresAt: time.Now().Add(5 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(pool.EnvPoolHome, root)

	var stdout, stderr bytes.Buffer
	if code := RunRelease([]string{"--key", "agent"}, &stdout, &stderr); code != 0 {
		t.Fatalf("release exited %d: %s", code, stderr.String())
	}

	if len(f.shut) != 1 || f.shut[0] != udid {
		t.Fatalf("releasing a lease must shut the slot down at once, shut=%v\n%s%s", f.shut, stdout.String(), stderr.String())
	}
}

func TestRunRelease_LeavesTheSlotBootedWhenAnotherProcessWaitsForThatGroup(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "0")
	f, root, dir, _ := coldPoolSlot(t, time.Hour)
	installBootedState(t, root)
	if err := pool.WriteLease(dir, pool.Lease{Key: "agent", ExpiresAt: time.Now().Add(5 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	waiter := filepath.Join(filepath.Dir(dir), "waiting."+strconv.Itoa(os.Getppid()))
	if err := os.WriteFile(waiter, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(pool.EnvPoolHome, root)

	RunRelease([]string{"--key", "agent"}, &bytes.Buffer{}, &bytes.Buffer{})

	if len(f.shut) != 0 {
		t.Fatalf("with a waiter the slot is about to be taken, shut=%v", f.shut)
	}
}

func TestRunPreboot_ShutsDownASlotNobodyHoldsAndKeepsWhatItWarms(t *testing.T) {
	f, root, slots := twoHeldSlots(t)
	slots[0].Release()
	lastUsedAgo(t, slots[0].Dir, 2*DefaultReleaseGrace)
	t.Setenv(pool.EnvPoolHome, root)
	origProvision := provisionForPreboot
	t.Cleanup(func() { provisionForPreboot = origProvision })
	provisionForPreboot = func(*pool.Slot, string, string, string) error { return nil }

	var stdout, stderr bytes.Buffer
	if code := RunPreboot([]string{"--device", "OtherDevice", "--os", "1.0", "--max", "3"}, &stdout, &stderr); code != 0 {
		t.Fatalf("preboot exited %d: %s", code, stderr.String())
	}

	if len(f.shut) != 1 || f.shut[0] != "held-udid-0" {
		t.Fatalf("preboot must shut down the orphaned slot and leave the held one, shut=%v\n%s", f.shut, stderr.String())
	}
}

func TestAcquireAndProvision_ShutsDownASlotNobodyHoldsOnItsWayIn(t *testing.T) {
	f, root, slots := twoHeldSlots(t)
	slots[0].Release()
	lastUsedAgo(t, slots[0].Dir, 2*DefaultReleaseGrace)
	t.Setenv(pool.EnvPoolHome, root)
	origProvision := provisionForAcquire
	t.Cleanup(func() { provisionForAcquire = origProvision })
	provisionForAcquire = func(*pool.Slot, string, string, string) error { return nil }

	var stderr bytes.Buffer
	mine, runDir, err := acquireAndProvision("OtherDevice", "1.0", 1, 1, 0, "test", "with", &stderr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, s := range mine {
			s.Release()
		}
		_ = os.RemoveAll(runDir)
	})

	if len(f.shut) != 1 || f.shut[0] != "held-udid-0" {
		t.Fatalf("with must shut down the orphaned slot and leave the held one, shut=%v\n%s", f.shut, stderr.String())
	}
}

func TestReleaseAll_LeavesTheSimulatorBootedWhenKeepBootedIsSet(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "0")
	t.Setenv(EnvKeepBooted, "1")
	f, _, slots := twoHeldSlots(t)

	releaseAll([]*pool.Slot{slots[0]})

	if len(f.shut) != 0 {
		t.Fatalf("with %s=1 a released slot keeps its simulator booted for the next run, shut=%v", EnvKeepBooted, f.shut)
	}
}

func TestSweepOwnerless_LeavesTheOrphanedSlotBootedWhenKeepBootedIsSet(t *testing.T) {
	t.Setenv(EnvKeepBooted, "1")
	f, root, slots := twoHeldSlots(t)
	slots[0].Release()
	lastUsedAgo(t, slots[0].Dir, 2*DefaultReleaseGrace)

	var stderr bytes.Buffer
	sweepOwnerless(root, &stderr)

	if len(f.shut) != 0 {
		t.Fatalf("with %s=1 the sweep must not shut anything down, shut=%v", EnvKeepBooted, f.shut)
	}
}

func TestReleaseAll_ShutsDownWhenKeepBootedIsNotExactlyOne(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "0")
	t.Setenv(EnvKeepBooted, "0")
	f, _, slots := twoHeldSlots(t)

	releaseAll([]*pool.Slot{slots[0]})

	if len(f.shut) != 1 {
		t.Fatalf("only %s=1 keeps simulators booted, shut=%v", EnvKeepBooted, f.shut)
	}
}

// lastUsedAgo moves dir's last use d into the past, as if it had been handed
// back that long ago.
func lastUsedAgo(t *testing.T, dir string, d time.Duration) {
	t.Helper()
	meta := pool.ReadMeta(dir)
	meta.LastUsed = time.Now().Add(-d)
	if err := pool.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseAll_LeavesTheSimulatorBootedForTheNextConsumerDuringTheGrace(t *testing.T) {
	f, _, slots := twoHeldSlots(t)
	lastUsedAgo(t, slots[0].Dir, time.Hour)

	releaseAll([]*pool.Slot{slots[0]})

	if len(f.shut) != 0 {
		t.Fatalf("a slot handed back stays booted for the release grace, however long it was held, shut=%v", f.shut)
	}
	if free := time.Since(pool.ReadMeta(slots[0].Dir).LastUsed); free > time.Minute {
		t.Fatalf("the hand-back must count as the slot's last use, so the grace runs from it; last use %s ago", free)
	}
}

func TestSweepOwnerless_ShutsDownOnlyTheSlotFreeForLongerThanTheGrace(t *testing.T) {
	f, root, slots := twoHeldSlots(t)
	slots[0].Release()
	slots[1].Release()
	lastUsedAgo(t, slots[0].Dir, DefaultReleaseGrace+time.Second)
	lastUsedAgo(t, slots[1].Dir, DefaultReleaseGrace-10*time.Second)

	var stderr bytes.Buffer
	sweepOwnerless(root, &stderr)

	if len(f.shut) != 1 || f.shut[0] != "held-udid-0" {
		t.Fatalf("only the slot free for longer than %s is shut down, shut=%v\n%s", DefaultReleaseGrace, f.shut, stderr.String())
	}
}

func TestSweepOwnerless_UsesTheGraceFromTheEnvironment(t *testing.T) {
	t.Setenv(EnvReleaseGrace, "5m")
	f, root, slots := twoHeldSlots(t)
	slots[0].Release()
	lastUsedAgo(t, slots[0].Dir, 2*time.Minute)

	sweepOwnerless(root, &bytes.Buffer{})

	if len(f.shut) != 0 {
		t.Fatalf("with %s=5m a slot free for 2m stays booted, shut=%v", EnvReleaseGrace, f.shut)
	}
}

func TestRunRelease_LeavesTheSlotBootedAndStartsTheGraceFromTheRelease(t *testing.T) {
	f, root, dir, _ := coldPoolSlot(t, time.Hour)
	installBootedState(t, root)
	if err := pool.WriteLease(dir, pool.Lease{Key: "agent", ExpiresAt: time.Now().Add(5 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(pool.EnvPoolHome, root)

	var stdout, stderr bytes.Buffer
	if code := RunRelease([]string{"--key", "agent"}, &stdout, &stderr); code != 0 {
		t.Fatalf("release exited %d: %s", code, stderr.String())
	}

	if len(f.shut) != 0 {
		t.Fatalf("a dropped lease leaves its simulator booted for the release grace, shut=%v\n%s", f.shut, stderr.String())
	}
	if free := time.Since(pool.ReadMeta(dir).LastUsed); free > time.Minute {
		t.Fatalf("the grace must run from the release, not from when the lease was taken an hour ago; last use %s ago", free)
	}
}

func TestReleaseGrace_ReadsMinutesOrADurationAndIgnoresATypo(t *testing.T) {
	cases := map[string]time.Duration{
		"":     DefaultReleaseGrace,
		"0":    0,
		"90s":  90 * time.Second,
		"2":    2 * time.Minute,
		"1min": DefaultReleaseGrace,
		"-5s":  DefaultReleaseGrace,
	}
	for v, want := range cases {
		t.Setenv(EnvReleaseGrace, v)
		if got := releaseGrace(); got != want {
			t.Errorf("%s=%q: got %s, want %s", EnvReleaseGrace, v, got, want)
		}
	}
}
