package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/bitomule/simpool/internal/pool"
)

const (
	setupManifestName = "setup-manifest.json"
	reapAgentFile     = "com.simpool.reap.plist"
)

// setupChange is one file setup wrote: what was there before (nil when the
// file did not exist) and the digest of what setup left, so undo can tell its
// own file from one somebody edited afterwards.
type setupChange struct {
	Path        string  `json:"path"`
	Before      *string `json:"before,omitempty"`
	AfterSHA256 string  `json:"after_sha256"`
}

type setupManifest struct {
	Changes []setupChange `json:"changes"`
}

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func reapAgentPlist(binary string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>com.simpool.reap</string>
  <key>ProgramArguments</key><array>
    <string>` + binary + `</string>
    <string>reap</string>
    <string>--purge-orphan-runtimes</string>
    <string>--cold</string><string>5m</string>
    <string>--full-every</string><string>30m</string>
    <string>--scrub</string><string>120</string>
    <string>--purge</string><string>5760</string>
    <string>--purge-bazel-test-sims</string><string>6h</string>
  </array>
  <key>StartInterval</key><integer>60</integer>
  <key>RunAtLoad</key><true/>
  <key>ProcessType</key><string>Background</string>
  <key>LowPriorityIO</key><true/>
  <key>StandardOutPath</key><string>/tmp/simpool-reap.log</string>
  <key>StandardErrorPath</key><string>/tmp/simpool-reap.log</string>
</dict></plist>
`)
}

func readManifest(path string) (setupManifest, error) {
	var manifest setupManifest
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return manifest, nil
	}
	if err != nil {
		return manifest, err
	}
	return manifest, json.Unmarshal(raw, &manifest)
}

func manifestPath() (string, error) {
	root, err := pool.RootPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, setupManifestName), nil
}

// RunSetup installs the user LaunchAgent that runs `simpool reap` every minute
// when simpool is not installed through Homebrew, recording every file it
// writes in a manifest that `simpool undo` reverses. It never runs launchctl.
func RunSetup(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "list every step setup would take and change nothing")
	replace := fs.Bool("replace", false, "overwrite a LaunchAgent file this setup did not write; undo puts the original back")
	binary := fs.String("bin", "", "absolute path of the simpool binary the agent runs (default: this binary)")
	agents := fs.String("agents-dir", "", "directory for the LaunchAgent (default ~/Library/LaunchAgents)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *binary == "" {
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintln(stderr, "simpool setup:", err)
			return 1
		}
		*binary = exe
	}
	if !filepath.IsAbs(*binary) {
		fmt.Fprintln(stderr, "simpool setup: --bin must be absolute: a launchd job inherits almost no PATH")
		return 2
	}
	if *agents == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintln(stderr, "simpool setup:", err)
			return 1
		}
		*agents = filepath.Join(home, "Library", "LaunchAgents")
	}
	manifestFile, err := manifestPath()
	if err != nil {
		fmt.Fprintln(stderr, "simpool setup:", err)
		return 1
	}
	manifest, err := readManifest(manifestFile)
	if err != nil {
		fmt.Fprintln(stderr, "simpool setup: reading the manifest:", err)
		return 1
	}

	target := filepath.Join(*agents, reapAgentFile)
	content := reapAgentPlist(*binary)
	existing, readErr := os.ReadFile(target)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		fmt.Fprintln(stderr, "simpool setup:", readErr)
		return 1
	}
	exists := readErr == nil
	ours := false
	for _, change := range manifest.Changes {
		ours = ours || (change.Path == target && exists && change.AfterSHA256 == digest(existing))
	}
	switch {
	case exists && bytes.Equal(existing, content):
		fmt.Fprintf(stdout, "%s is already installed\n", target)
		return 0
	case exists && !ours && !*replace:
		fmt.Fprintf(stderr, "simpool setup: %s exists and was not written by setup; inspect it with --dry-run --replace, then use --replace\n", target)
		return 1
	}

	verb := "write"
	if exists {
		verb = "replace"
	}
	if *dryRun {
		fmt.Fprintf(stdout, "would %s %s (runs %s reap every minute)\n", verb, target, *binary)
		fmt.Fprintf(stdout, "would record every change in %s\n", manifestFile)
		return 0
	}

	change := setupChange{Path: target, AfterSHA256: digest(content)}
	kept := manifest.Changes[:0]
	for _, previous := range manifest.Changes {
		if previous.Path == target {
			change.Before = previous.Before
			continue
		}
		kept = append(kept, previous)
	}
	if exists && change.Before == nil && !ours {
		original := string(existing)
		change.Before = &original
	}
	manifest.Changes = append(kept, change)
	if err := saveManifest(manifestFile, manifest); err != nil {
		fmt.Fprintln(stderr, "simpool setup: recording the manifest:", err)
		return 1
	}
	if err := os.MkdirAll(*agents, 0o755); err != nil {
		fmt.Fprintln(stderr, "simpool setup:", err)
		return 1
	}
	if err := os.WriteFile(target, content, 0o644); err != nil {
		fmt.Fprintln(stderr, "simpool setup:", err)
		return 1
	}
	fmt.Fprintf(stdout, "simpool: installed; load it with: launchctl load %s\n", target)
	return 0
}

func saveManifest(path string, manifest setupManifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

// RunUndo reverses what `simpool setup` recorded: a file setup wrote and nobody
// touched since is restored to what it was (or removed); one that changed is
// left alone and named.
func RunUndo(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("undo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "list what undo would restore or remove and change nothing")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	manifestFile, err := manifestPath()
	if err != nil {
		fmt.Fprintln(stderr, "simpool undo:", err)
		return 1
	}
	manifest, err := readManifest(manifestFile)
	if err != nil {
		fmt.Fprintln(stderr, "simpool undo: reading the manifest:", err)
		return 1
	}
	if len(manifest.Changes) == 0 {
		fmt.Fprintln(stdout, "simpool: setup has nothing to undo")
		return 0
	}

	var remaining []setupChange
	code := 0
	for _, change := range manifest.Changes {
		keep, err := revert(change, *dryRun, stdout)
		if err != nil {
			fmt.Fprintf(stderr, "simpool undo: %s: %v\n", change.Path, err)
			code = 1
		}
		if keep || err != nil {
			remaining = append(remaining, change)
		}
	}
	if *dryRun {
		return code
	}
	if len(remaining) == 0 {
		if err := os.Remove(manifestFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "simpool undo:", err)
			return 1
		}
	} else if err := saveManifest(manifestFile, setupManifest{Changes: remaining}); err != nil {
		fmt.Fprintln(stderr, "simpool undo:", err)
		return 1
	}
	fmt.Fprintln(stdout, "simpool: undone; if the agent is loaded, unload it with: launchctl unload "+filepath.Join(filepath.Dir(manifest.Changes[0].Path), reapAgentFile))
	return code
}

// revert undoes one change. keep says the manifest must go on listing it
// because the file was left alone.
func revert(change setupChange, dryRun bool, stdout io.Writer) (keep bool, err error) {
	current, err := os.ReadFile(change.Path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stdout, "%s is already gone\n", change.Path)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if digest(current) != change.AfterSHA256 {
		fmt.Fprintf(stdout, "%s changed since setup; leaving it alone\n", change.Path)
		return true, nil
	}
	if change.Before != nil {
		fmt.Fprintf(stdout, "%s to what it was before setup\n", phrase(dryRun, "would restore", "restored", change.Path))
		if dryRun {
			return false, nil
		}
		return false, os.WriteFile(change.Path, []byte(*change.Before), 0o644)
	}
	fmt.Fprintf(stdout, "%s\n", phrase(dryRun, "would remove", "removed", change.Path))
	if dryRun {
		return false, nil
	}
	return false, os.Remove(change.Path)
}

func phrase(dryRun bool, planned, done, path string) string {
	if dryRun {
		return planned + " " + path
	}
	return done + " " + path
}
