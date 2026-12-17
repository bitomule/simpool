package pool

import (
	"strings"
	"testing"

	"github.com/bitomule/simpool/internal/simctl/simctltest"
)

func fakeHostWithRuntime(t *testing.T) *simctltest.Fake {
	t.Helper()
	fake := simctltest.Install(t)
	fake.AddRuntime(simctltest.Runtime{
		Identifier: "com.apple.CoreSimulator.SimRuntime.iOS-26-3", Platform: "iOS", Version: "26.3", IsAvailable: true,
		DeviceTypes: []simctltest.DeviceType{{Name: "iPhone 17 Pro", Identifier: "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}},
	})
	return fake
}

func TestProvisioningReportsAFailedCreateAndLeavesNoSimulator(t *testing.T) {
	fake := fakeHostWithRuntime(t)
	fake.FailOn("create", simctltest.Failure{Message: "CoreSimulator is wedged"})
	slot := fakeSlot(t, "iPhone 17 Pro", "26.3", "")

	err := EnsureProvisioned(slot, "test", "", "")
	if err == nil || !strings.Contains(err.Error(), "CoreSimulator is wedged") {
		t.Fatalf("the create failure must reach the caller, got %v", err)
	}
	if len(fake.Devices()) != 0 {
		t.Fatalf("nothing may be left behind, got %+v", fake.Devices())
	}
}

func TestProvisioningReportsAFailedListing(t *testing.T) {
	fake := fakeHostWithRuntime(t)
	fake.FailOn("list devices", simctltest.Failure{Message: "simctl timed out"})
	slot := fakeSlot(t, "iPhone 17 Pro", "26.3", "KNOWN-UDID")

	err := EnsureProvisioned(slot, "test", "", "")
	if err == nil || !strings.Contains(err.Error(), "simctl timed out") {
		t.Fatalf("the listing failure must reach the caller, got %v", err)
	}
	for _, call := range fake.Calls() {
		if call[0] == "create" {
			t.Fatalf("a simulator that could not be looked up must not be created: %v", fake.Calls())
		}
	}
}
