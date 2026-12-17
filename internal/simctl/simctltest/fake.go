// Package simctltest is a stand-in for `xcrun simctl` that keeps its simulators
// in a JSON file, records every call and fails on request, so the error paths of
// code that creates, deletes and lists simulators run without a simulator.
package simctltest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bitomule/simpool/internal/simctl"
)

type Device struct {
	UDID         string `json:"udid"`
	Name         string `json:"name"`
	State        string `json:"state"`
	IsAvailable  bool   `json:"isAvailable"`
	DeviceTypeID string `json:"deviceTypeIdentifier"`
	RuntimeID    string `json:"runtimeIdentifier"`
	DataPath     string `json:"dataPath,omitempty"`
}

type Runtime struct {
	Identifier  string       `json:"identifier"`
	Platform    string       `json:"platform"`
	Version     string       `json:"version"`
	IsAvailable bool         `json:"isAvailable"`
	DeviceTypes []DeviceType `json:"supportedDeviceTypes"`
}

type DeviceType struct {
	Name       string `json:"name"`
	Identifier string `json:"identifier"`
}

// Failure makes the calls whose arguments start with Command fail: the first
// Skip matches succeed, then the next Times fail (every later one when Times is 0).
type Failure struct {
	Command string `json:"command"`
	Skip    int    `json:"skip"`
	Times   int    `json:"times"`
	Message string `json:"message"`
	seen    int
}

type state struct {
	Runtimes []Runtime  `json:"runtimes"`
	Devices  []Device   `json:"devices"`
	Calls    [][]string `json:"calls"`
	Next     int        `json:"next"`
}

type Fake struct {
	mu       sync.Mutex
	path     string
	failures []*Failure
}

// Install points simctl at a new fake whose state lives in a JSON file under
// t.TempDir, and restores the real xcrun when the test ends.
func Install(t testing.TB) *Fake {
	t.Helper()
	fake := &Fake{path: filepath.Join(t.TempDir(), "simctl.json")}
	fake.write(state{})
	t.Cleanup(simctl.UseRunner(fake.run))
	return fake
}

// StatePath is the JSON file holding the simulators and the call log.
func (f *Fake) StatePath() string { return f.path }

func (f *Fake) AddRuntime(runtime Runtime) {
	f.update(func(s *state) { s.Runtimes = append(s.Runtimes, runtime) })
}

func (f *Fake) AddDevice(device Device) {
	f.update(func(s *state) { s.Devices = append(s.Devices, device) })
}

// FailOn makes simctl calls starting with command (for example "create" or
// "list devices") fail with message.
func (f *Fake) FailOn(command string, failure Failure) {
	failure.Command = command
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures = append(f.failures, &failure)
}

func (f *Fake) Devices() []Device { return f.read().Devices }

// Calls returns every simctl invocation, without the leading "simctl".
func (f *Fake) Calls() [][]string { return f.read().Calls }

func (f *Fake) read() state {
	var s state
	bytes, err := os.ReadFile(f.path)
	if err == nil {
		err = json.Unmarshal(bytes, &s)
	}
	if err != nil {
		panic(fmt.Sprintf("simctltest: reading %s: %v", f.path, err))
	}
	return s
}

func (f *Fake) write(s state) {
	bytes, err := json.MarshalIndent(s, "", "  ")
	if err == nil {
		err = os.WriteFile(f.path, bytes, 0o600)
	}
	if err != nil {
		panic(fmt.Sprintf("simctltest: writing %s: %v", f.path, err))
	}
}

func (f *Fake) update(change func(*state)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.read()
	change(&s)
	f.write(s)
}

func (f *Fake) injected(args []string) error {
	line := strings.Join(args, " ")
	for _, failure := range f.failures {
		if line != failure.Command && !strings.HasPrefix(line, failure.Command+" ") {
			continue
		}
		failure.seen++
		if failure.seen <= failure.Skip {
			continue
		}
		if failure.Times > 0 && failure.seen > failure.Skip+failure.Times {
			continue
		}
		return errors.New(failure.Message)
	}
	return nil
}

func (f *Fake) run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(args) == 0 || args[0] != "simctl" {
		return nil, fmt.Errorf("simctltest: only simctl is faked, got %v", args)
	}
	args = args[1:]
	s := f.read()
	s.Calls = append(s.Calls, args)
	defer func() { f.write(s) }()
	if err := f.injected(args); err != nil {
		return nil, err
	}
	return s.handle(args)
}

func (s *state) handle(args []string) ([]byte, error) {
	switch {
	case len(args) >= 2 && args[0] == "list" && args[1] == "runtimes":
		return json.Marshal(map[string]any{"runtimes": s.Runtimes})
	case len(args) >= 2 && args[0] == "list" && args[1] == "devices":
		byRuntime := map[string][]Device{}
		for _, device := range s.Devices {
			byRuntime[device.RuntimeID] = append(byRuntime[device.RuntimeID], device)
		}
		return json.Marshal(map[string]any{"devices": byRuntime})
	case len(args) == 4 && args[0] == "create":
		s.Next++
		udid := fmt.Sprintf("FAKE%04d-0000-0000-0000-000000000000", s.Next)
		s.Devices = append(s.Devices, Device{UDID: udid, Name: args[1], State: "Shutdown", IsAvailable: true, DeviceTypeID: args[2], RuntimeID: args[3]})
		return []byte(udid + "\n"), nil
	case len(args) == 2 && args[0] == "delete":
		return nil, s.remove(args[1])
	case len(args) == 2 && args[0] == "boot":
		return nil, s.setState(args[1], "Booted")
	case len(args) == 2 && args[0] == "shutdown":
		return nil, s.setState(args[1], "Shutdown")
	case len(args) >= 2 && args[0] == "bootstatus":
		return nil, s.requireDevice(args[1])
	case len(args) >= 3 && args[0] == "spawn":
		return []byte("PID\tStatus\tLabel\n123\t0\tcom.apple.SpringBoard\n"), nil
	}
	return nil, fmt.Errorf("simctltest: unsupported simctl %s", strings.Join(args, " "))
}

func (s *state) requireDevice(udid string) error {
	for _, device := range s.Devices {
		if device.UDID == udid {
			return nil
		}
	}
	return fmt.Errorf("Invalid device: %s", udid)
}

func (s *state) setState(udid, value string) error {
	for i := range s.Devices {
		if s.Devices[i].UDID == udid {
			s.Devices[i].State = value
			return nil
		}
	}
	return fmt.Errorf("Invalid device: %s", udid)
}

func (s *state) remove(udid string) error {
	for i := range s.Devices {
		if s.Devices[i].UDID == udid {
			s.Devices = append(s.Devices[:i], s.Devices[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("Invalid device: %s", udid)
}
