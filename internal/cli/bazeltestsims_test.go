package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bitomule/simpool/internal/simctl"
)

// bazelTestSimsHours is what the scheduled service passes to
// --purge-bazel-test-sims. A runner creates and deletes its simulator within
// one test action and Bazel's longest test timeout is an hour, so six hours
// leaves six times that before a shut-down simulator counts as a leftover.
const bazelTestSimsHours = 6

type bazelSimFakes struct {
	devices []simctl.DeviceEntry
	touched map[string]time.Time
	deleted []string
	now     time.Time
}

func installBazelSimFakes(t *testing.T, devices ...simctl.DeviceEntry) *bazelSimFakes {
	t.Helper()
	f := &bazelSimFakes{devices: devices, touched: map[string]time.Time{}, now: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)}
	origList, origFind, origDelete, origTouched, origNow := listPoolDevices, findDevice, deletePurged, deviceTouchedAt, reapNow
	t.Cleanup(func() {
		listPoolDevices, findDevice, deletePurged, deviceTouchedAt, reapNow = origList, origFind, origDelete, origTouched, origNow
	})
	listPoolDevices = func() ([]simctl.DeviceEntry, error) { return f.devices, nil }
	findDevice = func(udid string) (simctl.DeviceEntry, bool, error) {
		for _, d := range f.devices {
			if d.UDID == udid {
				return d, true, nil
			}
		}
		return simctl.DeviceEntry{}, false, nil
	}
	deletePurged = func(udid string) error {
		f.deleted = append(f.deleted, udid)
		return nil
	}
	deviceTouchedAt = func(d simctl.DeviceEntry) (time.Time, error) {
		at, ok := f.touched[d.UDID]
		if !ok {
			return time.Time{}, errors.New("no device.plist")
		}
		return at, nil
	}
	reapNow = func() time.Time { return f.now }
	return f
}

func bazelSim(udid, name, state string) simctl.DeviceEntry {
	return simctl.DeviceEntry{UDID: udid, Name: name, State: state, IsAvailable: true}
}

func purgeBazelSims(minAge time.Duration, dryRun bool) string {
	var stdout, stderr bytes.Buffer
	purgeBazelTestSims(minAge, dryRun, &stdout, &stderr)
	return stdout.String() + stderr.String()
}

const leftoverName = "BAZEL_TEST_iPhone 17 Pro_26.3.1_b77597d7b5a0"

func TestPurgeBazelTestSims_DeletesAShutDownLeftoverPastTheThreshold(t *testing.T) {
	f := installBazelSimFakes(t, bazelSim("old", leftoverName, "Shutdown"))
	f.touched["old"] = f.now.Add(-30 * time.Hour)

	out := purgeBazelSims(bazelTestSimsHours*time.Hour, false)

	if len(f.deleted) != 1 || f.deleted[0] != "old" {
		t.Fatalf("a BAZEL_TEST_ simulator shut down for 30h must be deleted, deleted=%v\n%s", f.deleted, out)
	}
}

func TestPurgeBazelTestSims_KeepsOneUntilTheThresholdIsReached(t *testing.T) {
	f := installBazelSimFakes(t, bazelSim("edge", leftoverName, "Shutdown"))
	threshold := bazelTestSimsHours * time.Hour

	f.touched["edge"] = f.now.Add(-threshold + time.Second)
	if out := purgeBazelSims(threshold, false); len(f.deleted) != 0 {
		t.Fatalf("one second short of the threshold the simulator must survive, deleted=%v\n%s", f.deleted, out)
	}

	f.touched["edge"] = f.now.Add(-threshold)
	if out := purgeBazelSims(threshold, false); len(f.deleted) != 1 {
		t.Fatalf("at the threshold the simulator is deleted, deleted=%v\n%s", f.deleted, out)
	}
}

func TestPurgeBazelTestSims_NeverDeletesABootedSimulator(t *testing.T) {
	f := installBazelSimFakes(t, bazelSim("booted", leftoverName, "Booted"))
	f.touched["booted"] = f.now.Add(-30 * 24 * time.Hour)

	out := purgeBazelSims(bazelTestSimsHours*time.Hour, false)

	if len(f.deleted) != 0 {
		t.Fatalf("a booted simulator may be in use by a test and must never be deleted, deleted=%v\n%s", f.deleted, out)
	}
}

func TestPurgeBazelTestSims_NeverDeletesASimulatorThatIsNotTheRunners(t *testing.T) {
	names := map[string]string{
		"mine":      "My iPhone",
		"pool":      "SIMPOOL_dbb2dfc3_iPhone-17-Pro@26.3_slot-1",
		"lowercase": "bazel_test_iPhone 17 Pro_26.3.1_b77597d7b5a0",
		"embedded":  "My BAZEL_TEST_iPhone",
	}
	var devices []simctl.DeviceEntry
	for udid, name := range names {
		devices = append(devices, bazelSim(udid, name, "Shutdown"))
	}
	f := installBazelSimFakes(t, devices...)
	for udid := range names {
		f.touched[udid] = f.now.Add(-30 * 24 * time.Hour)
	}

	out := purgeBazelSims(bazelTestSimsHours*time.Hour, false)

	if len(f.deleted) != 0 {
		t.Fatalf("only a name that starts with BAZEL_TEST_ is the runner's, deleted=%v\n%s", f.deleted, out)
	}
}

func TestPurgeBazelTestSims_DryRunDeletesNothing(t *testing.T) {
	f := installBazelSimFakes(t, bazelSim("old", leftoverName, "Shutdown"))
	f.touched["old"] = f.now.Add(-30 * time.Hour)

	out := purgeBazelSims(bazelTestSimsHours*time.Hour, true)

	if len(f.deleted) != 0 {
		t.Fatalf("--dry-run must not delete, deleted=%v", f.deleted)
	}
	if !strings.Contains(out, "PURGE") {
		t.Fatalf("--dry-run must still say what it would delete, got:\n%s", out)
	}
}

func TestPurgeBazelTestSims_DisabledAtZero(t *testing.T) {
	f := installBazelSimFakes(t, bazelSim("old", leftoverName, "Shutdown"))
	f.touched["old"] = f.now.Add(-30 * 24 * time.Hour)

	purgeBazelSims(0, false)

	if len(f.deleted) != 0 {
		t.Fatalf("a zero threshold disables the purge, deleted=%v", f.deleted)
	}
}

func TestPurgeBazelTestSims_LeavesASimulatorWhoseAgeCannotBeRead(t *testing.T) {
	f := installBazelSimFakes(t, bazelSim("unknown", leftoverName, "Shutdown"))

	out := purgeBazelSims(bazelTestSimsHours*time.Hour, false)

	if len(f.deleted) != 0 {
		t.Fatalf("without a readable age the simulator must be left alone, deleted=%v\n%s", f.deleted, out)
	}
}

func TestPurgeBazelTestSims_LeavesASimulatorBootedSinceItWasListed(t *testing.T) {
	f := installBazelSimFakes(t, bazelSim("racing", leftoverName, "Shutdown"))
	f.touched["racing"] = f.now.Add(-30 * time.Hour)
	findDevice = func(udid string) (simctl.DeviceEntry, bool, error) {
		return bazelSim(udid, leftoverName, "Booted"), true, nil
	}

	out := purgeBazelSims(bazelTestSimsHours*time.Hour, false)

	if len(f.deleted) != 0 {
		t.Fatalf("a simulator a runner booted after the listing must survive, deleted=%v\n%s", f.deleted, out)
	}
}

func TestDeviceTouchedAt_ReadsDevicePlistNextToTheDataDirectory(t *testing.T) {
	deviceDir := t.TempDir()
	plist := filepath.Join(deviceDir, "device.plist")
	if err := os.WriteFile(plist, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	if err := os.Chtimes(plist, want, want); err != nil {
		t.Fatal(err)
	}

	got, err := deviceTouchedAt(simctl.DeviceEntry{DataPath: filepath.Join(deviceDir, "data")})

	if err != nil || !got.Equal(want) {
		t.Fatalf("deviceTouchedAt = %v, %v; want %v", got, err, want)
	}
}

func TestScheduledService_PassesTheSameBazelTestPurgeAsTheTests(t *testing.T) {
	cases := []struct {
		file    string
		pattern *regexp.Regexp
	}{
		{"../../contrib/com.simpool.reap.plist", regexp.MustCompile(`<string>--purge-bazel-test-sims</string>\s*<string>(\d+)h</string>`)},
		{"../../.github/workflows/release.yml", regexp.MustCompile(`"--purge-bazel-test-sims", "(\d+)h"`)},
	}
	for _, c := range cases {
		raw, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		m := c.pattern.FindSubmatch(raw)
		if m == nil {
			t.Errorf("%s does not pass --purge-bazel-test-sims to the scheduled reap, so runner leftovers pile up forever", c.file)
			continue
		}
		if string(m[1]) != "6" {
			t.Errorf("%s passes --purge-bazel-test-sims %sh, want %dh", c.file, m[1], bazelTestSimsHours)
		}
	}
}
