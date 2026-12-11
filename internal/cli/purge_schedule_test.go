package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/bitomule/simpool/internal/pool"
	"github.com/bitomule/simpool/internal/simctl"
)

// servicePurgeMinutes is what the scheduled service passes to --purge: four
// days, because the longest quiet stretch of a normal week is a long weekend
// (Friday evening to Tuesday morning, about 87 hours) and a slot purged over
// a weekend comes back on Monday as a different simulator.
const servicePurgeMinutes = 4 * 24 * 60

func coldPoolSlot(t *testing.T, idle time.Duration) (*idleFakes, string, string, string) {
	t.Helper()
	root := t.TempDir()
	groupDir := pool.GroupDir(root, "TestDevice", "1.0")
	dir := pool.SlotDir(groupDir, 0)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	udid := "purge-udid-a"
	if err := pool.WriteMeta(dir, pool.Meta{UDID: udid, LastUsed: time.Now().Add(-idle)}); err != nil {
		t.Fatal(err)
	}
	f := installIdleFakes(t, root, filepath.Base(groupDir), map[string]int{udid: 0}, map[string]string{udid: "Shutdown"})
	return f, root, dir, udid
}

func reapAsScheduled(root, dir string) string {
	var stdout, stderr bytes.Buffer
	reapSlot(root, dir, 0, 5*time.Minute, servicePurgeMinutes, time.Hour, 3*time.Minute, false, false, 0, nil, false, &stdout, &stderr)
	return stdout.String() + stderr.String()
}

func TestScheduledPurge_DeletesAColdSlotPastTheThreshold(t *testing.T) {
	f, root, dir, udid := coldPoolSlot(t, 4*24*time.Hour+time.Hour)

	out := reapAsScheduled(root, dir)

	if len(f.deleted) != 1 || f.deleted[0] != udid {
		t.Fatalf("a slot cold for 4d1h must be purged, deleted=%v\n%s", f.deleted, out)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the purged slot's directory must be gone, stat err = %v", err)
	}
}

func TestScheduledPurge_KeepsASlotUntilTheThresholdIsReached(t *testing.T) {
	f, root, dir, _ := coldPoolSlot(t, 0)
	used := pool.ReadMeta(dir).LastUsed
	orig := reapNow
	t.Cleanup(func() { reapNow = orig })
	threshold := time.Duration(servicePurgeMinutes) * time.Minute

	reapNow = func() time.Time { return used.Add(threshold - time.Second) }
	if out := reapAsScheduled(root, dir); len(f.deleted) != 0 {
		t.Fatalf("one second short of the threshold the slot must survive, deleted=%v\n%s", f.deleted, out)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the slot directory must survive below the threshold: %v", err)
	}

	reapNow = func() time.Time { return used.Add(threshold) }
	if out := reapAsScheduled(root, dir); len(f.deleted) != 1 {
		t.Fatalf("at the threshold the slot is purged, deleted=%v\n%s", f.deleted, out)
	}
}

func TestScheduledPurge_NeverDeletesAHeldSlot(t *testing.T) {
	f, root, dir, _ := coldPoolSlot(t, 30*24*time.Hour)
	lock, err := pool.TryLock(pool.LockPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	out := reapAsScheduled(root, dir)

	if len(f.deleted) != 0 {
		t.Fatalf("a slot whose flock is held must never be purged, deleted=%v\n%s", f.deleted, out)
	}
}

func TestScheduledPurge_NeverDeletesALeasedSlot(t *testing.T) {
	f, root, dir, _ := coldPoolSlot(t, 30*24*time.Hour)
	if err := pool.WriteLease(dir, pool.Lease{Key: "agent", ExpiresAt: time.Now().Add(5 * time.Minute)}); err != nil {
		t.Fatal(err)
	}

	out := reapAsScheduled(root, dir)

	if len(f.deleted) != 0 {
		t.Fatalf("a slot under a live lease must never be purged, deleted=%v\n%s", f.deleted, out)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a leased slot's directory must survive: %v", err)
	}
}

func TestScheduledPurge_NeverDeletesAQuarantinedSlot(t *testing.T) {
	f, root, dir := quarantinedPool(t, "Shutdown")
	meta := pool.ReadMeta(dir)
	meta.LastUsed = time.Now().Add(-30 * 24 * time.Hour)
	if err := pool.WriteMeta(dir, meta); err != nil {
		t.Fatal(err)
	}

	out := reapAsScheduled(root, dir)

	if len(f.deleted) != 0 {
		t.Fatalf("a quarantined slot must never be purged, deleted=%v\n%s", f.deleted, out)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a quarantined slot's directory must survive: %v", err)
	}
}

func TestScheduledPurge_NeverDeletesASimulatorThatIsNotThePoolsOwn(t *testing.T) {
	f, root, dir, udid := coldPoolSlot(t, 30*24*time.Hour)
	findDevice = func(string) (simctl.DeviceEntry, bool, error) {
		return simctl.DeviceEntry{UDID: udid, Name: "My iPhone", State: "Shutdown", IsAvailable: true}, true, nil
	}

	out := reapAsScheduled(root, dir)

	if len(f.deleted) != 0 {
		t.Fatalf("a simulator not named for this slot is somebody else's and must never be deleted, deleted=%v\n%s", f.deleted, out)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the slot directory must survive: %v", err)
	}
}

func TestScheduledService_PassesTheSamePurgeAsTheTests(t *testing.T) {
	cases := []struct {
		file    string
		pattern *regexp.Regexp
	}{
		{"../../contrib/com.simpool.reap.plist", regexp.MustCompile(`<string>--purge</string>\s*<string>(\d+)</string>`)},
		{"../../.github/workflows/release.yml", regexp.MustCompile(`"--purge", "(\d+)"`)},
	}
	for _, c := range cases {
		raw, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		m := c.pattern.FindSubmatch(raw)
		if m == nil {
			t.Errorf("%s does not pass --purge to the scheduled reap, so cold slots pile up forever", c.file)
			continue
		}
		if got, _ := strconv.Atoi(string(m[1])); got != servicePurgeMinutes {
			t.Errorf("%s passes --purge %d, want %d", c.file, got, servicePurgeMinutes)
		}
	}
}
