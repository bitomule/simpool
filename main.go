// Command simpool is a broker for iOS simulators shared by several agents
// on one machine. See the design doc for the full rationale; in short:
// simpool holds an exclusive flock per slot, launches the consumer as a
// child process with the lock fd never inherited, and kills the child's
// whole process group on the way out.
package main

import (
	"fmt"
	"os"

	"github.com/bitomule/simpool/internal/cli"
)

func usage() {
	fmt.Fprintln(os.Stderr, `simpool — iOS simulator pool broker

Usage:
  simpool with [--device D] [--os V] [--count N] [--max M] [--wait D] [--need C] -- <cmd>
      Acquire N slots, export the environment, run <cmd>, release on exit.

  simpool acquire [--device D] [--os V] [--count N] [--max M] [--wait D] [--need C]
      Print the environment for N slots and hold the lock until signaled.
      Signal it (SIGINT/SIGTERM/SIGHUP) to hand the slots back; there is
      no 'release' for these, because a kernel lock has no key. On the way
      out it kills the idb_companion / log-stream processes its own
      session left attached, so the slot goes straight back to free.

  --need asks for a capability a slot does not have by default, because
  slots boot slim (see README "Slim slots"). Use the name of the thing you
  are doing, not the daemon:
      --need photos      xcrun simctl addmedia, the photo picker
                         (without it: PHPhotosErrorDomain 3301)
      --need spotlight   CSSearchableIndex.indexAppEntities, CoreSpotlight
                         (without it: CSIndexErrorDomain -1003)
  Comma-separate several; any simslim category ID also works; an unknown
  name is an error, never a slot quietly missing what you asked for. Works
  on with/acquire/lease/preboot, env SIMPOOL_NEED. The first acquisition
  that changes a slot's profile reboots its simulator; later ones do not.

  simpool lease --device D --os V [--key K] [--ttl D] [--max M] [--need C]
      Print just a UDID and exit. For short, independent commands in a
      hot loop (mav tap/swipe/screenshot, wired as MAV's target_command)
      that have nothing to hold "with"'s lock across. Sticky per --key
      (default: git repo root, else cwd): repeated calls with the same
      key return the same slot, renewing a TTL — NOT a flock, see README.

  simpool release [--key K]
      Drop --key's lease immediately instead of waiting out its TTL, and
      kill the idb_companion / "simctl spawn <udid> log stream" processes
      that session left attached to the slot — idb never reaps its own
      companion, and one left behind quarantines the slot against every
      other caller until something happens to try to acquire it. Only
      ever --key's own residue, on a slot --key's own lease held.
      LEASES ONLY, and this is the line to read before concluding it is
      broken: a slot taken with 'with'/'acquire' is held by a kernel lock,
      which carries no key, so there is nothing here for --key to match
      and nothing for this command to drop. That is not a failure and it
      is not an orphaned slot — those sessions reclaim their own residue
      as they exit, and the kernel frees their lock the moment they do.
      When nothing matched, this says which slots are held and by whom.

  simpool preboot --device D --os V [--count N] [--max M] [--need C]
      Warm up N slots (boot their simulators) without a consumer, then
      release them immediately, so the next with/acquire/lease/bazel-test
      call finds a warm slot instead of paying a cold boot itself. Never
      waits for capacity — a full group is left as-is, not blocked on.

  A simulator nobody holds is shut down as soon as that happens: when a
  with/acquire hands its slot back or release drops a lease (unless
  somebody is waiting for a slot of that group), and when with/acquire/
  lease/preboot/status find one a dead session left booted. Never deletes.

  simpool status
      List every slot: whether it can be handed out right now and what
      stands in the way if not (free/busy/leased/quarantined), plus its
      lease and device boot state. Same verdict with/acquire/lease
      decide by — see README "Why a slot can be refused".

  simpool reap [--max N] [--cold N] [--stuck-after D] [--purge N] [--purge-bazel-test-sims D] [--prune-runs-after D] [--warm N] [--orphans] [--purge-orphans] [--dry-run]
      Recycle free+cold slots; never touches one with a live owner or an
      active lease. Also clears expired lease files. --max (on by default)
      deletes the slots a group holds beyond its cap, newest kept: it is
      the only thing that ever brings an oversized group back down, since
      the acquisition paths only refuse to create slot max+1. --warm caps
      how many free simulators stay booted per group, independent of --max.
      --orphans reports pool-named simulators no slot references;
      --purge-orphans deletes them (only on that explicit request).

  simpool doctor
      Check pool coherence. Exits non-zero if anything looks wrong.

  simpool setup [--dry-run] [--replace] [--bin PATH] [--agents-dir DIR]
      Install the LaunchAgent that runs 'reap' every minute, for a simpool
      that is not run by 'brew services'. --dry-run lists every step and
      changes nothing. Every file written is recorded in a manifest in the
      pool root. Never runs launchctl: it prints the command to load it.

  simpool undo [--dry-run]
      Reverse what setup recorded: restore or remove each file it wrote, and
      leave alone one that changed since.

  simpool version [--short]
      Print this binary's version, commit, Go version and platform.
      Worth asking when a pool is shared: versions disagree about
      defaults (--max is 6 for a slim pool since v0.17.0, 3 before it),
      and an older copy reaping a newer copy's slots looks like a bug
      in neither of them.`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, rest := os.Args[1], os.Args[2:]
	var code int
	switch cmd {
	case "with":
		code = cli.RunWith(rest, os.Stdout, os.Stderr)
	case "acquire":
		code = cli.RunAcquire(rest, os.Stdout, os.Stderr)
	case "lease":
		code = cli.RunLease(rest, os.Stdout, os.Stderr)
	case "release":
		code = cli.RunRelease(rest, os.Stdout, os.Stderr)
	case "preboot":
		code = cli.RunPreboot(rest, os.Stdout, os.Stderr)
	case "status":
		code = cli.RunStatus(rest, os.Stdout, os.Stderr)
	case "reap":
		code = cli.RunReap(rest, os.Stdout, os.Stderr)
	case "doctor":
		code = cli.RunDoctor(rest, os.Stdout, os.Stderr)
	case "setup":
		code = cli.RunSetup(rest, os.Stdout, os.Stderr)
	case "undo":
		code = cli.RunUndo(rest, os.Stdout, os.Stderr)
	case "version", "--version", "-version":
		code = cli.RunVersion(rest, os.Stdout, os.Stderr)
	case "-h", "--help", "help":
		usage()
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "simpool: unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
	os.Exit(code)
}
