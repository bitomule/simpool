package simctltest

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/bitomule/simpool/internal/simctl"
)

const (
	runtimeID    = "com.apple.CoreSimulator.SimRuntime.iOS-26-3"
	deviceTypeID = "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"
)

func withRuntime(f *Fake) {
	f.AddRuntime(Runtime{Identifier: runtimeID, Platform: "iOS", Version: "26.3", IsAvailable: true,
		DeviceTypes: []DeviceType{{Name: "iPhone 17 Pro", Identifier: deviceTypeID}}})
}

func TestSimulatorsLiveInTheJSONFileAndEveryCallIsLogged(t *testing.T) {
	fake := Install(t)
	withRuntime(fake)

	runtime, deviceType, err := simctl.ResolveRuntime("iPhone 17 Pro", "26.3")
	if err != nil || runtime != runtimeID || deviceType != deviceTypeID {
		t.Fatalf("resolve: %q %q %v", runtime, deviceType, err)
	}
	udid, err := simctl.Create("SIMPOOL_one", deviceType, runtime)
	if err != nil {
		t.Fatal(err)
	}
	if err := simctl.Boot(udid); err != nil {
		t.Fatal(err)
	}
	if state, found, _ := simctl.State(udid); !found || state != "Booted" {
		t.Fatalf("state %q found %v", state, found)
	}
	if err := simctl.Delete(udid); err != nil {
		t.Fatal(err)
	}
	if len(fake.Devices()) != 0 {
		t.Fatalf("delete left %v", fake.Devices())
	}
	var verbs []string
	for _, call := range fake.Calls() {
		verbs = append(verbs, call[0])
	}
	want := []string{"list", "create", "boot", "list", "delete"}
	if !reflect.DeepEqual(verbs, want) {
		t.Fatalf("calls %v, want %v", verbs, want)
	}
}

func TestACreateThatFailsLeavesNoSimulator(t *testing.T) {
	fake := Install(t)
	fake.FailOn("create", Failure{Message: "CoreSimulator is wedged"})

	_, err := simctl.Create("SIMPOOL_one", deviceTypeID, runtimeID)
	if err == nil || !strings.Contains(err.Error(), "CoreSimulator is wedged") {
		t.Fatalf("want the programmed failure, got %v", err)
	}
	if len(fake.Devices()) != 0 {
		t.Fatalf("a failed create left %v", fake.Devices())
	}
}

func TestAFailureCanSkipSomeCallsAndEndAfterTheNext(t *testing.T) {
	fake := Install(t)
	fake.AddDevice(Device{UDID: "A", Name: "a", RuntimeID: runtimeID, IsAvailable: true})
	fake.AddDevice(Device{UDID: "B", Name: "b", RuntimeID: runtimeID, IsAvailable: true})
	fake.AddDevice(Device{UDID: "C", Name: "c", RuntimeID: runtimeID, IsAvailable: true})
	fake.FailOn("delete", Failure{Skip: 1, Times: 1, Message: "disk is busy"})

	results := []error{simctl.Delete("A"), simctl.Delete("B"), simctl.Delete("C")}
	if results[0] != nil || results[1] == nil || results[2] != nil {
		t.Fatalf("want ok, fail, ok; got %v", results)
	}
	if got := len(fake.Devices()); got != 1 || fake.Devices()[0].UDID != "B" {
		t.Fatalf("only B should be left: %v", fake.Devices())
	}
}

func TestAListThatFailsIsReportedNotParsed(t *testing.T) {
	fake := Install(t)
	fake.FailOn("list devices", Failure{Message: "simctl timed out"})

	if _, err := simctl.ListDevices(); err == nil || errors.Is(err, simctl.ErrSimctlTimeout) {
		t.Fatalf("want the programmed list failure, got %v", err)
	}
	if _, err := simctl.ListRuntimes(); err != nil {
		t.Fatalf("listing runtimes is a different command: %v", err)
	}
}

func TestDeletingAnUnknownDeviceFails(t *testing.T) {
	Install(t)
	if err := simctl.Delete("NOPE"); err == nil {
		t.Fatal("deleting a device that does not exist must fail like simctl")
	}
}
