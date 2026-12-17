package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type setupFixture struct {
	agents   string
	manifest string
}

func newSetupFixture(t *testing.T) setupFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SIMPOOL_HOME", filepath.Join(home, "pool"))
	return setupFixture{agents: filepath.Join(home, "agents"), manifest: filepath.Join(home, "pool", setupManifestName)}
}

func (f setupFixture) setup(t *testing.T, extra ...string) (int, string, string) {
	t.Helper()
	args := append([]string{"--bin", "/opt/simpool/bin/simpool", "--agents-dir", f.agents}, extra...)
	var stdout, stderr bytes.Buffer
	return RunSetup(args, &stdout, &stderr), stdout.String(), stderr.String()
}

func undo(t *testing.T, extra ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	return RunUndo(extra, &stdout, &stderr), stdout.String(), stderr.String()
}

func listTree(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil {
			found = append(found, path)
		}
		return nil
	})
	return found
}

func TestSetupDryRunListsTheStepsAndWritesNothing(t *testing.T) {
	f := newSetupFixture(t)
	before := listTree(t, filepath.Dir(f.agents))

	code, stdout, stderr := f.setup(t, "--dry-run")

	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "would write "+filepath.Join(f.agents, reapAgentFile)) || !strings.Contains(stdout, "would record every change in "+f.manifest) {
		t.Fatalf("every step must be listed, got:\n%s", stdout)
	}
	if after := listTree(t, filepath.Dir(f.agents)); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("a dry run created %v", after)
	}
}

func TestSetupWritesTheAgentAndUndoRemovesIt(t *testing.T) {
	f := newSetupFixture(t)
	if code, _, stderr := f.setup(t); code != 0 {
		t.Fatalf("setup: %s", stderr)
	}
	plist, err := os.ReadFile(filepath.Join(f.agents, reapAgentFile))
	if err != nil || !strings.Contains(string(plist), "<string>/opt/simpool/bin/simpool</string>") {
		t.Fatalf("agent not written with the binary path: %v\n%s", err, plist)
	}

	if code, _, stderr := undo(t); code != 0 {
		t.Fatalf("undo: %s", stderr)
	}
	if _, err := os.Stat(filepath.Join(f.agents, reapAgentFile)); !os.IsNotExist(err) {
		t.Fatalf("undo left the agent behind: %v", err)
	}
	if _, err := os.Stat(f.manifest); !os.IsNotExist(err) {
		t.Fatalf("undo left the manifest behind: %v", err)
	}
}

func TestSetupRefusesAForeignAgentUntilReplaceAndUndoRestoresIt(t *testing.T) {
	f := newSetupFixture(t)
	if err := os.MkdirAll(f.agents, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(f.agents, reapAgentFile)
	if err := os.WriteFile(target, []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if code, _, _ := f.setup(t); code == 0 {
		t.Fatal("setup must not overwrite a file it did not write")
	}
	if content, _ := os.ReadFile(target); string(content) != "mine\n" {
		t.Fatalf("the refusal changed the file: %q", content)
	}
	if code, _, stderr := f.setup(t, "--replace"); code != 0 {
		t.Fatalf("replace: %s", stderr)
	}
	if code, _, stderr := undo(t); code != 0 {
		t.Fatalf("undo: %s", stderr)
	}
	if content, _ := os.ReadFile(target); string(content) != "mine\n" {
		t.Fatalf("undo must put back exactly what was there, got %q", content)
	}
}

func TestUndoLeavesAnEditedAgentAloneAndKeepsItInTheManifest(t *testing.T) {
	f := newSetupFixture(t)
	f.setup(t)
	target := filepath.Join(f.agents, reapAgentFile)
	if err := os.WriteFile(target, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, stdout, _ := undo(t)

	if code != 0 || !strings.Contains(stdout, "changed since setup") {
		t.Fatalf("exit %d, output:\n%s", code, stdout)
	}
	if content, _ := os.ReadFile(target); string(content) != "edited\n" {
		t.Fatalf("undo touched a file it does not own: %q", content)
	}
	if _, err := os.Stat(f.manifest); err != nil {
		t.Fatalf("the manifest must keep naming what was left: %v", err)
	}
}

func TestUndoDryRunChangesNothing(t *testing.T) {
	f := newSetupFixture(t)
	f.setup(t)
	before := listTree(t, filepath.Dir(f.agents))

	code, stdout, _ := undo(t, "--dry-run")

	if code != 0 || !strings.Contains(stdout, "would remove") {
		t.Fatalf("exit %d, output:\n%s", code, stdout)
	}
	if after := listTree(t, filepath.Dir(f.agents)); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("a dry run changed %v", after)
	}
}

func TestSetupTwiceIsANoOp(t *testing.T) {
	f := newSetupFixture(t)
	f.setup(t)
	code, stdout, _ := f.setup(t)
	if code != 0 || !strings.Contains(stdout, "already installed") {
		t.Fatalf("exit %d, output:\n%s", code, stdout)
	}
}
