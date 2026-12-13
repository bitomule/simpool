package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bitomule/simpool/internal/simctl"
)

// bazelTestSimPrefix is how the Apple test runner of Bazel names the
// simulator it creates for one test action. The runner deletes it when the
// action ends; an action that is cut short never does.
const bazelTestSimPrefix = "BAZEL_TEST_"

// deviceTouchedAt is when the device last changed state, read from its
// device.plist. simctl rewrites that file on boot and shutdown, so for a
// shut-down device it is the shutdown. The data directory is no use: a
// booted simulator keeps writing under it.
var deviceTouchedAt = func(d simctl.DeviceEntry) (time.Time, error) {
	info, err := os.Stat(filepath.Join(filepath.Dir(d.DataPath), "device.plist"))
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}

// purgeBazelTestSims deletes the shut-down BAZEL_TEST_* simulators that have
// not changed state for minAge. A runner creates and deletes its simulator
// within one action, so one that old is a leftover nobody will collect.
//
// It never touches a booted device (a test may be using it), a device whose
// name does not start with the runner's prefix, or a runtime. A device whose
// age cannot be read is left alone.
func purgeBazelTestSims(minAge time.Duration, dryRun bool, stdout, stderr io.Writer) {
	if minAge <= 0 {
		return
	}
	devices, err := listPoolDevices()
	if err != nil {
		fmt.Fprintf(stderr, "reap --purge-bazel-test-sims: listing devices: %v\n", err)
		return
	}
	for _, d := range devices {
		if !strings.HasPrefix(d.Name, bazelTestSimPrefix) || d.State != "Shutdown" {
			continue
		}
		touched, err := deviceTouchedAt(d)
		if err != nil {
			fmt.Fprintf(stderr, "reap --purge-bazel-test-sims: reading the age of %s (%s): %v — not touching\n", d.Name, d.UDID, err)
			continue
		}
		age := reapNow().Sub(touched)
		if age < minAge {
			continue
		}
		fmt.Fprintf(stdout, "PURGE %s  deleting %s, a runner leftover shut down for %s (>= --purge-bazel-test-sims %s)\n", d.Name, d.UDID, age.Round(time.Minute), minAge)
		if dryRun {
			continue
		}
		current, found, err := findDevice(d.UDID)
		if err != nil || !found || current.State != "Shutdown" || current.Name != d.Name {
			fmt.Fprintf(stdout, "SKIP  %s  changed since it was listed — not touching\n", d.Name)
			continue
		}
		if err := deletePurged(d.UDID); err != nil {
			fmt.Fprintf(stderr, "reap --purge-bazel-test-sims: deleting %s: %v\n", d.UDID, err)
		}
	}
}
