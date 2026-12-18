# simpool


A broker for iOS simulators shared by several agents, test runners and
people on one machine.

- **One simulator per slot, in the default device set** — the same set
  Xcode, your own simulators, MAV, `axe` and `idb` already use, with no
  special flag. Slots are told apart by a deterministic name,
  `SIMPOOL_<roottag>_<device>@<os>_slot-<n>` (see [Pool layout](#pool-layout)).
- **Arbitration is a real `flock()`** held by a live process — not a PID
  file, not a heuristic, not a central daemon. The kernel releases it the
  instant its holder dies, with no cleanup step of its own.
- **A slot is never handed to two consumers.** The one gap `flock` leaves is
  a `SIGKILL` to `simpool` itself rather than its process group: the lock
  frees while the child survives. That is not silently unsafe — nothing
  hands out a lock-free slot whose previous consumer is provably still
  alive, so at worst a slot sits quarantined, never corrupted.
- **Recovery is automatic wherever it can be proven safe.**
  `with`/`acquire`/`lease` reclaim a quarantined slot the moment anything
  next tries to acquire it, and `reap` does the same for everything it
  walks — provided the old consumer's identity can still be verified. That
  identity is its process-group leader's own start time, fingerprinted
  under a fixed, locale- and timezone-independent environment, which is
  what makes killing it safe despite macOS recycling pids (see
  [Architecture](#architecture-why-simpool-is-the-parent-not-execd-away)).
- **Your own simulators are untouchable.** `reap` and `doctor` refuse to
  shut down, delete or otherwise act on any device in the default set whose
  name does not start with `SIMPOOL_`.
- **Slots are slimmed, so more of them fit.** A stock simulator boots ~265
  processes of Siri, Spotlight, iCloud and Wallet that no test runner ever
  talks to. simpool disables them once per slot, which measured here cuts a
  slot from 265 processes and 4.90GB to 73 and 1.09GB — and that memory is
  the only reason the pool has a concurrency cap at all (see
  [Slim slots](#slim-slots-why-the-cap-is-6-and-not-3)).

Shutting down idle simulators is `reap`'s job, not something `with` does on
exit — see [Architecture](#architecture-why-simpool-is-the-parent-not-execd-away)
for why that boundary is deliberate, and [Build](#build) for the Homebrew
service that runs it on a schedule.

## Contents

- [Build](#build) — install, and start the cleanup service
- [Usage](#usage) — every subcommand and flag
- [Why a slot can be refused](#why-a-slot-can-be-refused) — what
  `free`/`busy`/`leased`/`quarantined` mean, and why `--max 1` works
- [Slim slots](#slim-slots-why-the-cap-is-6-and-not-3) — why slots boot
  slimmed, what it saves, and how to turn it off
- [Idle shutdown](#idle-shutdown-five-minutes-and-no-warm-pool) — why a
  free simulator goes down after five minutes, what happens to a lease that
  arrives meanwhile, and why there is no warm pool
- [Recycling](#recycling-shut-down-scrub-purge) — `--cold`, `--scrub` and
  `--purge`, and why scrubbing is not purging
- [Ghost slots and unused runtimes](#ghost-slots-and-unused-runtimes) —
  what `reap` prunes, what `doctor` only reports, and why simpool never
  deletes a runtime
- [A clean slot](#a-clean-slot-language-region-appearance-text-size) — what
  the pool resets between consumers, and why at hand-out rather than on
  release
- [Dependencies and licenses](#dependencies-and-licenses) — simslim (MIT),
  and the Go 1.26 minimum
- [Bazel](#bazel-simpool_ios_test_runner) — the `simpool_ios_test_runner` rule
- [Pool layout](#pool-layout) — what lives on disk
- [Architecture](#architecture-why-simpool-is-the-parent-not-execd-away) —
  why simpool stays the parent, and how quarantine and recovery work
- [Testing](#testing)
- [Out of scope](#whats-out-of-scope-here)

## Why not a private device set

Isolation by private device set was the original design (see git history)
and was dropped after implementing and running it:

- `Simulator.app` is single-instance and tied to one set at a time, and
  quitting it kills every simulator booted from that set.
- `axe` — MAV's accessibility-tree and tap provider — cannot see a device
  in a non-default set at all (`Simulator with UDID ... not found in set`).

Neither is compatible with a person occasionally taking the wheel of an
agent's simulator, which this tool has to support. Isolation is by name
instead, enforced by the `SIMPOOL_` prefix.

See the design doc (§1–§10) for the full rationale. In short: this tool
exists because five different repositories had the same simulator UDID
hardcoded, and two agents launching at once would install over each other
silently.
## Build

```
brew install bitomule/tap/simpool
```

or from source:

```
go build -o simpool .
```

Go 1.26+, single binary, macOS only (uses BSD `flock`,
`xcrun simctl`, `pgrep`, `lsof`, `ps`), and one Go dependency — see
[Dependencies and licenses](#dependencies-and-licenses).
`simpool_ios_test_runner` (see
Bazel, below) looks for the Homebrew install path first
(`/opt/homebrew/bin/simpool` or `/usr/local/bin/simpool`), so that's the
path of least resistance for CI/agent machines too.

Then start the cleanup service — installing the binary alone leaves the
pool with no maintenance at all:

```
brew services start simpool
```

Every minute it runs `reap --purge-orphan-runtimes --cold 5m --full-every
30m --scrub 120 --purge 5760 --purge-bazel-test-sims 6h`: shut down a free simulator five minutes after its last use
(see [Idle shutdown](#idle-shutdown-five-minutes-and-no-warm-pool)), and
every 30 minutes also collect the processes of simulators that no longer
exist and reclaim a slot's generated caches and logs (1.3-1.9GB each,
measured here) once it has been cold for two hours, without deleting the
simulator, and delete a slot outright once it has been cold for four days
(see [Recycling](#recycling-shut-down-scrub-purge)), and delete the
`BAZEL_TEST_*` simulators a cut-short Bazel run left shut down for six hours
(see [Runner leftovers](#runner-leftovers-bazel_test_-simulators)). `reap --max` is on by default, so that half-hourly pass also
brings any group that has drifted above its slot cap back down to it,
deleting the excess simulators. Logs to `/tmp/simpool-reap.log` (a
minute's pass logs only what it did); stop with `brew services stop
simpool`.

This is not optional housekeeping. A slot is shut down a minute after its holder hands
it back (see [Idle shutdown](#idle-shutdown-five-minutes-and-no-warm-pool)),
but expired leases, disk reclaim and leftovers of other tools are only
cleaned by the schedule. Left unscheduled
on a busy 18 GB workstation, that produced seven pool simulators still
booted with no holder — four of them idle for 25 to 46 hours — 24 GB of
swap in use and the disk down to 0.1 GB free. One pass of the service took
swap back to 8.8 GB.

Without Homebrew, `simpool setup` writes that LaunchAgent for you
(`~/Library/LaunchAgents/com.simpool.reap.plist`, running the binary you ran it
from): `--dry-run` lists every step and changes nothing, `--replace` overwrites
a file setup did not write, and every file it writes is recorded in
`setup-manifest.json` in the pool root. `simpool undo` restores or removes
exactly those files, and leaves alone any that changed since (`--dry-run` shows
what it would do). Neither runs `launchctl`; setup prints the load command.

It is a service you start rather than something `brew install` sets up on
its own: putting something on a machine that runs on login is a decision to
make explicitly. Adjust the flags, or run it under a non-Homebrew install,
by copying `contrib/com.simpool.reap.plist` into `~/Library/LaunchAgents`
instead.

## Usage

```
simpool with [--device D] [--os V] [--count N] [--max M] [--wait D] -- <cmd>
    Acquire N slots, export the environment, run <cmd>, release on exit.
    This is the normal way to use simpool — wrap your command in it.

simpool acquire [--device D] [--os V] [--count N] [--max M] [--wait D]
    Print the environment for N slots as shell `export` lines and hold
    the lock until signaled (SIGINT/SIGTERM/SIGHUP). For scripts that
    want the UDIDs up front and will manage the workload themselves.

simpool lease --device D --os V [--key K] [--ttl D] [--max M]
    Print just a UDID and exit — for many short, independent commands
    (mav tap/swipe/screenshot) that have nothing to hold `with`'s lock
    across. Sticky per --key (default: SIMPOOL_LEASE_KEY, else the git
    WORKTREE root, else cwd); NOT a flock — see "MAV in the hot loop"
    below. Two concurrent callers sharing a key share a simulator.

simpool release [--key K]
    Drop --key's lease immediately instead of waiting out its TTL, and
    reclaim the residue that session left on the slot — see "Releasing
    also reclaims what the session left behind" below. Leases only: a slot
    held by `with`/`acquire` is held by a kernel lock, which has no key and
    is not this command's to drop. It names those slots and their holders
    rather than reporting nothing found and looking like a failure.

simpool preboot --device D --os V [--count N] [--max M]
    Warm up N slots (boot their simulators) with no consumer attached,
    then release them immediately — see "Warming up ahead of time" above.

simpool status
    List every slot: whether it can be handed to a new consumer right
    now (AVAILABLE) and what stands in the way if not (WHY), plus its
    lease and device boot state. AVAILABLE is the same computation the
    acquisition paths decide by, not a separate opinion — see "Why a
    slot can be refused" below.

simpool reap [--max N] [--cold D] [--full-every D] [--stuck-after D] [--scrub N] [--purge N] [--purge-bazel-test-sims D] [--prune-runs-after D] [--warm N] [--orphans] [--purge-orphans] [--purge-orphan-runtimes] [--disown-poisoned] [--dry-run]
    Recycle free+cold slots. A free slot whose previous consumer still has
    a live process attached is reclaimed — killed and shut down — if its
    recorded identity (the process-group leader's own start time) still
    checks out, and left alone (quarantined) otherwise; never based on a
    bare UDID-in-argv match alone (see "Architecture" below). Also kills a
    stuck `with` holder that has no live work left under it (never an
    `acquire` holder — see "Capacity" below), prunes old run directories,
    clears expired lease files, and, with --purge, deletes long-cold
    simulators outright *and their slot directory* to reclaim disk — the
    only subcommand that actually deletes anything, by design. This is
    also the only command that ever shuts down an otherwise-idle simulator
    (`--cold N`) — schedule it (cron/launchd) if you want that to happen
    without a human running it by hand; see "Architecture" for why `with`
    doesn't do this on its own exit. Never touches a device whose name
    doesn't start with `SIMPOOL_`, no matter what meta.json says: the
    default device set also holds the user's own simulators.

    --purge N deletes a slot whose simulator has been shut down for N
    minutes. The Homebrew service passes 5760 (four days; see "Recycling"
    below for why not fewer).

    --purge-bazel-test-sims D deletes the BAZEL_TEST_* simulators the Bazel
    Apple test runner leaves behind when a run is cut short, once they have
    been shut down for D (the Homebrew service passes 6h). Only a shut-down
    device whose name starts with BAZEL_TEST_: never a booted one, never a
    runtime, never a SIMPOOL_ slot. 0 (the default) disables it.

    --scrub N is the step between --cold and --purge: it deletes a cold
    slot's generated caches, logs and temporary files WITHOUT deleting the
    simulator. Measured on this pool's own slots, each ~4GB simulator was
    holding 1.3-1.9GB of exactly that, over a gigabyte of it unified logs,
    and until now the only way to get it back was --purge — which destroys
    the slot, costs a re-provision, and hands back a *different* simulator
    whose renderer may not be the one a repo's snapshot baselines were
    recorded against. Scrubbing keeps the device, its UDID and its
    installed apps. It only ever runs on a slot that is free, unleased,
    unquarantined, confirmed to own its device, and already shut down —
    every guard --purge needs, since it reuses the same path. Categories
    are fixed by --scrub-categories (default caches,logs,temporary: the
    ones iOS regenerates locally). Installed apps, documents, app data and
    user media are not cleanup categories and are never touched. Respects
    --dry-run, which reports what each slot would give back.

    --disown-poisoned is the manual, explicit-only escape from a
    *permanent* quarantine: a slot whose recorded consumer keeps testing
    "alive" forever because its pid was recycled by an unrelated process,
    or because it belongs to another user entirely (`kill(-pgid, 0)` fails
    with EPERM) — neither of which the identity fingerprint can ever
    resolve, so ordinary `reap`/the next acquisition would SKIP it forever.
    It never signals the process behind that pgid — if it's still alive,
    it is left running, untouched, just no longer tracked by simpool — it
    only forgets this slot's identity and deletes its device (verified
    first to really be this slot's own) so the next acquisition provisions
    a genuinely new simulator. Only ever eligible for a `with` slot whose
    poison reason is the unverifiable process-group fingerprint itself —
    never a live lease/`acquire` consumer, never a liveness check that
    merely failed to run. See "Architecture" for the full reasoning,
    including why this forgets rather than force-kills.

    --max N is the enforcement half of the same `--max` the acquisition
    paths apply, and the only thing that ever makes the pool a real
    ceiling rather than a ratchet. `AcquireSlots`/`AcquireLease` refuse to
    CREATE slot number N+1; nothing else ever removed one, so any moment a
    group was allowed past the cap — someone raising `--max` or
    `SIMPOOL_MAX_SLOTS` once to get past an `ErrAtCapacity`, or the
    default being lowered later — was permanent. This pass deletes the
    excess: simulator and slot directory both, most-recently-used kept,
    coldest first. Unlike `--purge` it is ON by default (3, or `SIMPOOL_MAX_SLOTS` if that is set in the reaper's own
    environment); `0` disables it. A slot is only ever evicted if it is free, carries no
    live lease, is not quarantined, has been idle for over 30 minutes,
    and its device's real name in the default set matches what this exact
    slot is supposed to own. Slots that fail any of those still count
    against the cap, so the eviction pressure lands on what is genuinely
    idle rather than being silently dropped. Two things that are less
    obvious than they look: a slot with no meta.json at all has no recorded
    last-use, so the grace falls back to its directory's mtime, measured
    BEFORE the pass locks the slot (taking the flock creates the lock file,
    which bumps that same mtime — read it afterwards and such a slot looks
    freshly touched on every run, forever); and the group is re-counted
    before every eviction rather than trusted from the opening snapshot,
    because nothing serializes two `reap` processes and a peer reaper
    holding a flock reads here as a live consumer, which would otherwise
    cost one healthy slot for every slot the peer removes.

    One caveat worth stating plainly: `--max` is resolved independently by
    every process that reads it, and a launchd job inherits almost no
    environment. If your acquirers run with `SIMPOOL_MAX_SLOTS` set,
    make the scheduled `reap` resolve the same value — otherwise the
    reaper will keep collecting simulators the acquirers keep recreating.
    The 30-minute idle grace is what keeps that misconfiguration loud and
    slow instead of silent and immediate.

    That caveat got sharper when `--max` started bounding use as well as
    residency, and it is worth knowing even though nothing here fixes it.
    A disagreement used to be wasteful: a reaper resolving a smaller
    `--max` than the acquirers deletes healthy slots they promptly
    recreate. It is now also restrictive in a way nobody asked for —
    every process applies its own idea of the cap at claim time, so a
    reaper with `SIMPOOL_MAX_SLOTS=2` against acquirers at 6 both deletes
    their slots and does nothing to stop six of them running, while an
    acquirer that resolves 2 against a pool run at 6 queues where nobody
    intended a queue. One value, everywhere, including the launchd job.

    --warm N caps how many free simulators stay booted per device+OS
    group, independent of --max (which caps how many slots exist and how
    many are in use, not how many stay booted — see "Capacity" above):
    the N most-recently-used are kept, the rest are shut down regardless
    of --cold. 0 (default) disables it.

    --orphans scans the default device set for pool-named simulators no
    slot under this pool root currently references by name (a purged
    slot directory that left its simulator behind, a vanished pool root's
    leftovers) and reports them — read-only by itself. --purge-orphans
    additionally deletes what it finds, only after re-verifying no live
    process still references each device, and only on this explicit
    request — never automatically, and never as a side effect of an
    ordinary scheduled `reap`.

    --purge-orphan-runtimes kills the still-running processes of
    simulators that no longer exist. Deleting a device does not reliably
    stop the userland it booted: if the device loses its parent first
    (CoreSimulator crashing, a force-kill, a delete racing a boot), its
    entire launchd_sim tree — ~25 processes per device — is reparented to
    launchd and keeps running forever, and nothing on the machine ever
    collects it. Every `reap` REPORTS these without being asked, and
    `doctor` warns about them; this flag is what actually kills them. See
    "Orphaned simulator userlands" below.

simpool doctor
    Read-only coherence check. Exits non-zero if anything looks wrong.

simpool version [--short]
    Print this binary's version, commit, Go version and platform.
    --short prints only the version, for scripts.
```

Worth asking whenever one pool is shared by copies of simpool that were
not installed together: versions disagree about defaults — `--max` is 6
for a slim pool since v0.17.0 and 3 before it — so an older reaper can
delete slots a newer acquirer was entitled to create, which looks like a
bug in neither of them. Asking the package manager is not the same
check: it knows what it installed, not what is on `PATH`.

A build that the release workflow did not stamp reports `dev`, never a
release number. That is deliberate: `go build` from a checkout derives a
version from the nearest reachable tag, so unreleased work one commit
past `v0.16.0` would otherwise introduce itself as `v0.16.0`. The commit
is printed underneath and identifies such a build properly.

### Provisioning: a UDID is only handed out once it's usable

Every path that hands out a slot (`with`, `acquire`, `lease`) routes through
the same provisioning step before returning: it makes sure the slot's
simulator exists, then blocks until `xcrun simctl bootstatus <udid> -b`
reports the device finished booting, plus a fixed 3s settle margin —
bootstatus's own "done" signal isn't quite enough by itself (rules_apple's
`simulator_creator.py`, the runner Bazel's own `apple_test` rules use, hits
the identical gap independently and works around it the same way). A
simulator that's slow to start makes the caller **wait**, it never fails
and it never hands back a UDID for a device that isn't actually ready yet —
this used to be a real, reproduced bug (`simpool lease` returning a UDID
whose simulator was still mid-boot, so the very next command against it
failed).

That wait is bounded: a device that never finishes booting fails with a
clear, actionable error instead of hanging forever (default 3 minutes,
override with `SIMPOOL_BOOT_TIMEOUT`, e.g. `SIMPOOL_BOOT_TIMEOUT=5m`). It's
also free when it can be: a slot whose simulator is already booted (the
common case for `lease` in a hot loop, or `with`/`acquire` reusing a warm
slot) skips the wait entirely instead of re-confirming a device that's
already known-ready.

This never holds the pool's group-wide allocation lock while it waits —
only the one slot being provisioned is affected, so a slow cold boot for
one slot never blocks acquisition attempts for any other slot, in this
group or any other.

### Observability

`with`/`acquire`/`lease` write a handful of lines to stderr on every call:
the resolved pool root, and how long acquiring the slot vs. provisioning
its simulator each took. `with`/`acquire` additionally scan the device set
for pool-named simulators tagged for a different (or vanished) pool root
and name them if found — `lease` skips that extra scan since it's called
roughly once a minute per mav action and can't afford another `simctl`
subprocess on every call. None of this changes exit codes or stdout
contracts; it's meant to make a slow or wrong acquisition diagnosable
straight from a `bazel test` log, without re-running anything.

### Slim slots: why the cap is 6 and not 3

A stock simulator boots around 265 processes. Almost none of them are
anything a test runner talks to: Siri and the on-device ML stack,
Spotlight, iCloud sync and keychain, Wallet, Health, News, Game Center,
PosterBoard redrawing a wallpaper nobody is looking at. simpool disables
them through [simslim](https://github.com/MobAI-App/simslim), which writes
the disables into the simulator's own launchd overrides database.

Measured on this project's hardware (iPhone 17 Pro, iOS 26.3, a device
created outside the pool for the test):

| | processes | phys_footprint |
|---|---|---|
| stock | 265 | 4.90 GB |
| slim | 73 | 1.09 GB |

Read that as "what this machine got", not as a spec. It is one device
(iPhone 17 Pro), one runtime (iOS 26.3), one host (18GB Apple silicon),
one measurement each, idle — no app installed, no test running — and
`phys_footprint` double-counts shared memory, so it overstates what the
machine actually gets back. simslim's own benchmark reports 2.5x across
its fleet; this came out at 4.5x. Expect your own number to land somewhere
between them, and measure before betting a cap on it:

```
simslim measure <udid>     # booted device, stock and then slim
```

That memory is the whole reason `--max` exists, so slimming is what moves it: a
slim pool defaults to 6 slots per group instead of 3. The default is
deliberately not quadrupled — the saving is measured on an idle simulator,
and what a slot costs mid-test (the app, its host process, an install in
flight) is not a number measured here yet. `SIMPOOL_MAX_SLOTS` still wins
over both defaults.

The overrides persist across reboot on iOS 18.5+, so a slot pays for this
exactly once in its life: measured at 51s for a slot's first
provisioning (1m18s before simslim v0.18.0), against 1.5s for every
acquisition after it, which finds the overrides already in place and
reboots nothing.

The simulator is created shut down, so simslim v0.18.0 writes the overrides
before its first boot: a new slot is born slim and boots once, instead of
booting stock, rebooting and keeping the data the stock boot generated.
Measured with `simpool lease` on a fresh pool (iPhone 17 Pro, iOS 26.3, no
apps, one measurement), a new slot took 339 MB on disk after that first
boot and 379 MB after being booted again for 60s, against 749 MB with
simslim v0.8.0. Slots created before the upgrade keep what they already
hold until `--cold` / `--scrub` reclaim it or `--purge` deletes them. Runtimes older than that
cannot persist them, and are reported as an error rather than silently
slimmed for one boot — a pool whose capacity maths assumes slim slots must
not quietly be handing out stock ones.

#### What slimming does not fix

It does not touch rendering, and it does not fix the slot-to-slot
renderer differences this project has spent real days on. Verified rather
than assumed: the same device was screenshotted before and after
slimming, and the system palette is identical down to the exact bytes —
the system greys (242,242,247) and the accent blue (0,136,255) are the
same pixels either way.

That is deliberately a *negative* result worth writing down. Two slots of
the same device and runtime can still render system colours differently,
which makes a snapshot suite pass on one slot and fail on another, and
the pool's leases are sticky per checkout, so whoever lands on the wrong
slot sees red on every run and goes looking in their own code. Slimming
changes none of that. It remains a provisioning problem — which slot a
consumer gets, and which slot a repo's baselines were recorded against —
and it is still open.

#### Asking for what you need: `--need`

A slim slot is missing daemons, and the two that people actually hit are
Photos and Spotlight. Ask for them by the name of the operation, not the
daemon:

```
simpool with --device 'iPhone 17 Pro' --os 26.3 --need photos -- ./script.sh
simpool with --device 'iPhone 17 Pro' --os 26.3 --need spotlight -- ./script.sh
simpool with ... --need photos,spotlight -- ./script.sh
```

| `--need` | What stops failing | The error without it |
|---|---|---|
| `photos` | `xcrun simctl addmedia`, the photo picker, anything reading the photo library | `PHPhotosErrorDomain 3301` |
| `spotlight` | `CSSearchableIndex.indexAppEntities`, CoreSpotlight indexing and App Entity donation | `CSIndexErrorDomain -1003` |

Both were established by running the operation on a real slot until it
returned successfully, not by reading a daemon list — and the second one
corrects a belief this pool carried for a week. The daemon
`indexAppEntities` needs is `com.apple.corespotlightservice`, in simslim's
`search` category; it is **not** `com.apple.linkd`. Measured both ways:
keeping `linkd` alone still fails `-1003`, and the `search` category alone
succeeds with `linkd` still disabled.

`--need` also takes any simslim category ID verbatim (`store`, `icloud`,
`pim`, …), so a need with no name here yet does not have to wait for a
release. An unknown name is a hard error at flag time, listing the real
ones: a slot handed back silently missing what was asked for is worse than
no answer, because it reads as "a pooled simulator cannot do this" and
sends people off to `xcrun simctl create`.

`--need` exists on `with`, `acquire`, `lease` and `preboot`, and has an
env form, `SIMPOOL_NEED`, for a consumer that cannot pass a flag (a bazel
rule, a Makefile wrapper).

#### `--need` is a dispatch criterion, not a reconfigure order

A slot with Photos and a slim slot are different things, and since v0.20.0
the pool knows it. Each slot records what it was last provisioned with in
its `meta.json`, `simpool status` shows it in a CAPABILITIES column, and
acquisition picks in this order:

1. **A free slot that already satisfies the request**, preferring the
   leanest one that does. Nothing is reconfigured and the slot is handed
   over warm.
2. **A new slot**, while the group is under its `--max`. A request nothing
   resident can serve should *add* a slot that can, not strip one that
   already serves somebody else.
3. **Reconfigure a slot that does not match** — only with the group full.
   This is the 25-40s path, and it is now the last resort rather than what
   every request paid. It takes the slot idle the **longest**, not the
   most recently used: reconfiguring reboots the simulator, so warmth buys
   nothing, and the slot used a minute ago is the one most likely to still
   be in somebody's hands without a live lease (a MAV session pinned by
   UDID, a lease that just lapsed).

`lease` follows the same order since v0.32.0. Before that it walked
most-recently-used first and ignored `--need` when choosing, so on the
iPhone Duo group a `lease --need photos` rebooted a recently used slim
slot into photos while a free photos slot sat idle.

Measured end to end on this pool: the first `--need photos` took 41.3s and
opened a photos slot; the second took 12.1s on that same slot with no
reconfigure. The first `--need spotlight` took 40.1s and opened a second
slot; the next took 7.7s. A plain request in between took neither of them —
it landed on a slim slot, leaving both capable slots for whoever needs
them.

"Satisfies" is superset, not equality: a slot with `photos` and `search`
serves a request for `photos`. That converges on a few capable slots
instead of one family per combination of requirements.

**The cap does not move.** A profile is a property of a slot inside the
device+OS group, never a group of its own, so a group still tops out at
`--max` simulators however many distinct profiles are in play. That matters
because a capability is not free. Measured idle on an iPhone 17 Pro @ 26.3,
90s after a cold boot, summing resident memory across the simulator's own
runtime processes:

| profile | processes | resident |
|---|---|---|
| slim (baseline) | 55–56 | 229–345 MB |
| `--need spotlight` | 57 | 286 MB |
| `--need photos` | 57 | 519 MB |
| `--need photos,spotlight` | 62 | 1260 MB |

So the worst case measured is roughly +900 MB per slot — real, and still
far under the ~4.9 GB a fully stock simulator costs, which is why 6 per
group survives this unchanged. (Those are summed RSS, which double-counts
shared pages; they are comparable to each other, not to the
phys_footprint numbers in the table further up. Measure both configurations
at the same age after boot — the same device read 1570 MB right after a
reboot and 3788 MB once settled.)

Nothing resets a slot's profile on a schedule, deliberately. A scheduled
reset would be a pendulum: the one repo that needs Photos every morning
would pay the reconfigure every morning because the night before something
stripped it. Instead the reclaim is lazy — step 3 above only reconfigures
when the group is full and the capability is actually costing somebody a
slot.

The profile is also reconciled on **every** acquisition, warm or cold,
which it was not until v0.19.0. See
[Turning it off, and tuning it](#turning-it-off-and-tuning-it).

#### Turning it off, and tuning it

- `SIMPOOL_SLIM=0` turns slimming off entirely, and takes the default cap
  back to 3 with it.
- `SIMPOOL_NEED` is the env form of `--need`, above.
- `SIMPOOL_SLIM_EXCEPT` keeps whole categories enabled for a repo that
  needs them (`push`, `store`, `photos`; `simslim profiles` lists them).
  `--need` is the same mechanism with names for the operations and an
  error when you get one wrong.
- `SIMPOOL_SLIM_KEEP` keeps individual launchd labels enabled.
- `SIMPOOL_SLIM_TIMEOUT` bounds the one-off reconfigure (default 10m).

A slim that fails is reported on stderr and nothing more: the slot is
handed out rather than the acquisition failing, because a simulator whose
profile is wrong still runs most tests and a failed acquisition runs none.
The message says what that costs — the daemons are in whatever state they
were already in, so a `--need` may not have taken effect — because the
previous wording claimed the slot was "stock" when it was usually still
slim, which is the opposite of the truth in the one case that matters.

**Until v0.19.0 the profile was only applied on a cold boot.** The slim
step lived inside the branch that runs when a device is not already
booted, so asking a warm slot for a capability returned it in under two
seconds with the daemons still disabled and no error anywhere —
`SIMPOOL_SLIM_EXCEPT=photos` measured at 1.6s with `com.apple.assetsd`
still off and `addmedia` still failing 3301. Two agents read that as a
limitation of pooled simulators and created their own with `simctl
create`, which nothing then reclaimed. If a slot on an older binary is
stuck in the wrong profile, shutting its simulator down and acquiring it
again is the manual equivalent of the fix.

#### Not measured yet

What a slim slot costs *during a test* — the app installed and running,
its host process, `xcodebuild` alongside it — is unknown. Every number
above is an idle simulator. That measurement is what would say whether
the cap can go above 6, so until someone takes it, 6 is a deliberately
conservative default rather than a tuned one.

### Capacity

Each device+OS group is capped at `--max` resident slots (default 6 for a
slim pool, 3 for a stock one — see [Slim slots](#slim-slots-why-the-cap-is-6-and-not-3) —
override with `SIMPOOL_MAX_SLOTS`) — booting a stock one costs ~1.75GB
(design doc §3), so an uncapped pool turns ordinary contention into the
kind of jetsam this tool exists to prevent. Once a group is at capacity, `with`/`acquire`
poll for a free slot for up to `--wait` (default 10m; 0 fails immediately)
before giving up. `lease` counts against the same `--max` (a leased slot is
just as resident as a locked one) but never polls — see below.

`--max` bounds **two** things, and it did not always: how many slots a group
may *have*, and how many may be *in use at once*. Both are the same number
and the same flag.

The second half is new, and it is new because the first half alone did not
do what anybody reached for `--max` to do. Until then the acquisition paths
checked `--max` in exactly one place — before creating slot number
`--max`+1 — and never counted how many of the group's existing slots were
already taken. So in a group that already held more slot directories than
`--max`, every one of them was handed out on demand and the cap bounded
nothing at all. Measured: three resident slots, one of them held, `--max 1`
— the second acquisition got another slot in **2 ms** with no wait. A group
of exactly one slot queued correctly in the same probe, which is the whole
trap: while `reap --max` keeps a group at its size the two halves coincide,
so the flag behaves like a concurrency cap right up until the moment it
matters.

Now a slot counts against `--max` while somebody is using it, whether that
is a `with`/`acquire` flock or a live `lease` (a leased slot is just as much
in use as a locked one). Once `--max` of them are in use, the next
`with`/`acquire` **queues** — the same `--wait` poll, the same notice every
15s naming who holds what — and `lease`, which never waits, refuses
immediately. A key renewing its *own* live lease is never counted against
itself: that is a renewal, not a second use, and `simpool lease` exists for
a hot loop that does it once per action.

Two things deliberately do **not** count, because a cap that never clears is
a hang wearing a safety limit's clothes: a quarantined or unverifiable slot
holds no share of `--max` (it refuses itself individually, with its own
reason, which is what `simpool doctor` can act on), and neither does an
expired lease.

What this costs, stated plainly: **an acquisition that used to be instant
can now wait.** On an oversized group that is the entire point — that
acquisition was capacity nobody had authorised — but it is a real change in
timing, so the wait is never silent (see the notice above) and the refusal
says which of the two caps it hit, since the two want opposite responses:
a residency refusal is a standing condition that wants `reap`, and a use
refusal is a queue that clears by itself.

`internal/pool/maxusage_test.go` holds the set, controls first: a group
under its cap must neither wait nor print, and a call's own slots must not
count against its own `--max`.

`--max` says nothing about how many slots stay *booted* once freed; that's a
separate knob, `reap --warm N` (see "Recycling" below), because conflating
the two makes sustained runs slower: a residue cap set as low as the
residency cap means every run past the first pays a fresh cold boot for a
slot that was needlessly shut down the moment it went idle.

The cap is enforced in both directions, and for a long time it was not.
The acquisition paths only ever refuse to *create* slot number `--max`+1;
they are perfectly happy to reuse a group that already has more. Nothing
else removed a slot either — `reap --purge` deletes by idle time, not by
cap, and is off by default — so a group that got past the cap once stayed
past it forever, each extra slot keeping its own multi-gigabyte simulator
alive. On the machine this was written for, one group sat at seven slots
against a cap of three for seventeen days: four simulators that should
never have existed, 2.4 GB each, on a disk with 6.9 GB left. `reap --max`
(on by default, see "Recycling") is what brings an oversized group back
down.

Booting itself is throttled machine-wide, separately from either cap: at
most `SIMPOOL_BOOT_CONCURRENCY` simulators (default `ncpu/2`) boot at once,
across every device+OS group and every simpool process sharing this pool
root. This isn't primarily about speed — several simultaneous cold boots on
a memory-constrained machine is exactly what triggers jetsam, and jetsam
SIGKILLs consumers, which is what creates the orphans `reap`/recovery exist
to clean up in the first place. The gate is held only for the duration of
one boot, never for a slot's lifetime, so it can never widen how long
anything else has to wait on a slot's own lock.

#### Adding a simulator when memory is tight

Acquisition has one branch that makes the machine heavier: the pass that
takes a **new** slot number, whose simulator is then cold-booted. That
branch — and only that branch — is gated on free memory. Below 35% free it
does not run, and the acquisition waits for one of the group's resident
slots instead of adding a seventh simulator to a machine that is already
struggling:

```
simpool: waiting 15s for a slot in iPhone-17-Pro@26.3 — not adding a
simulator: 20% memory free, below the 35% floor — waiting for one of the 3
resident slot(s) instead, which costs this job a queue where booting another
would cost the machine ~1.75GB
```

Override with `SIMPOOL_ACQUIRE_MIN_FREE` as an integer percentage; `0`
disables it. The threshold comes from the same nine measurements as the
`--warm` floor above — 2 of 2 snapshot runs that finished started above 58%
free, 7 of 7 that died started below — and is deliberately not stricter than
it: warming is speculative, so skipping it costs nothing, while this is real
demand and declining costs a queue.

The same branch, and `reap --warm`, also decline while the compressor holds a
quarter of the RAM or more (fixed, no override): macOS keeps reporting normal
memory pressure at 24 GB compressed on a 64 GB Mac, so free memory alone does
not see it coming. Like the floor, it only declines where a resident slot can be
waited for, and a group with nothing resident still boots.

**Why only that branch.** A memory floor can only ever *decline*. A slot cap
can *queue* — the work waits and then runs. A floor over acquisition as a
whole would therefore turn a slow suite into a failed one, which is worse
than the problem. The cold-boot branch is the one place where declining is
free, because every other pass of acquisition, plus the `--wait` poll loop,
is already a fallback.

**What it never declines**, because a limit that cannot be released is a
hang wearing a safety limit's clothes:

- **A group with nothing to wait for.** An empty group, or one whose
  remaining slots are quarantined or unverifiable rather than busy, has no
  fallback — refusing there would fail the job after `--wait` instead of
  queueing it. A cold group boots at 1% free.
- **A request for more slots than could ever free up.** One busy slot is a
  fallback for `--count 1`, not for `--count 2`.
- **A measurement that failed.** `reap --warm` declines when it cannot read
  memory, and is right to. Here the same reading would put every acquisition
  on the machine into a queue because `vm_stat` failed once, so an
  unverifiable measurement permits — and says nothing, rather than claiming
  it checked.

The refusal is deliberately *not* the capacity message: the group is not at
its `--max`, it chose not to grow, so advising `--max` would point at the one
remedy that cannot help.

### Idle shutdown: five minutes, and no warm pool

A booted simulator nobody is using is pure memory. On 2026-10-22, on an
18 GB Mac running nine agents, booted simulators held 3.1 GB RSS across 271
processes — more than all the agents together — and that put macOS memory
pressure at Warning and held a queue of 31 tasks. The service used to run
every 30 minutes with `--cold 60 --warm 2`, so a free simulator stayed up 60
to 90 minutes, and `--warm 2` booted up to two more per group whenever
memory looked free.

Measured on that Mac (iPhone 17 Pro, iOS 26.3, load average ~35):

| | |
|---|---|
| lease, simulator Shutdown (cold boot) | 12.4s, 14.8s, 14.6s, 11.6s |
| lease, simulator already Booted | 1.7s, 2.4s, 2.5s |
| one booted slim simulator | ~1.0 GB physical footprint (0.9-1.15 GB), 63-79 processes |
| a full `reap` pass | 31s wall, 11s CPU |
| a fast `reap` pass (`--full-every` not due) | 0.33s wall, 0.18s CPU |

RSS summed over a simulator's processes swings between 1 and 4.6 GB because
it counts shared pages once per process; `footprint` counts them once and
is the number above.

**Why five minutes.** Shutting a simulator down early costs the next lease
~12s; keeping it up costs ~1 GB for as long as it stays up. A lease already
keeps its slot for its 10-minute TTL after the last command, so MAV's hot
loop never sees this. What five minutes covers is the gap between two `with`
runs — consecutive Bazel test targets, an agent's edit-build-test cycle —
while bounding the worst case at ~1 GB for 5-6 minutes instead of 60-90.
Today it applies to the slots a lease left behind (see "Without waiting for
the schedule" below); change it with `--cold` (`5m`, `90s`; a bare number is still minutes) or,
when the flag is not passed, `SIMPOOL_IDLE_SHUTDOWN`.

**Why every minute.** `--cold` is only as precise as the schedule that runs
it. `--full-every 30m` keeps the expensive passes (`--max`, `--warm`,
`--scrub`, `--purge`, orphans, ghosts, orphaned runtimes) on their old
half-hour cadence, and a pass without them lists the device set once
instead of once per slot, which is what made it cheap enough to run every
minute.

**Release grace.** A slot nobody holds is shut down once it has been free
for the release grace, 60 seconds by default:

- a `with`/`acquire` handing its slot back, or `simpool release` dropping a
  lease, shuts nothing down and records the release as the slot's last use;
- `with`, `acquire`, `lease`, `preboot`, `status` and every `reap` shut down
  the slots nobody has held for longer than the grace, including the ones a
  session that died left booted.

With the service running every minute, a simulator handed back is shut down
60 to 120 seconds later. The grace exists for consecutive Bazel test
targets: with fewer parallel test actions than slots nobody ever waits, and
shutting down on hand-back made every target pay a shutdown and a cold boot
(about 14s each on a CI runner with three test actions at once). Already
built targets follow each other within seconds, so the next `with` takes the
booted slot, most recently used first. Change it with
`SIMPOOL_RELEASE_GRACE` (`90s`, `2m`; a bare number is minutes). `0` shuts a
slot down the moment it is handed back, as 0.37 did.

"Nobody holds it" means: flock free, no `lease.json` at all (an expired one
stays with `--cold`), not quarantined, the device carries the slot's own
name, and it was not booted on purpose by `preboot` or `--warm`. While
another process waits for a slot of the group (`waiting.<pid>` in the group
directory) nothing in it is shut down: the slot is about to be taken. It
only ever shuts down. `--cold` remains for expired leases.

**Keeping simulators booted.** `SIMPOOL_KEEP_BOOTED=1` turns the release grace off entirely: a slot handed back, or found without a holder, stays booted however long it is free. The grace already covers consecutive test targets, so this is only for a machine that wants every simulator kept up. It does not change the scheduled `reap --cold`, which only runs where somebody installed it.

**What it never does.** It never touches a slot whose flock is held or that
has a live lease, never deletes a simulator (it only calls `simctl
shutdown`), and never touches a runtime.

**A lease that arrives mid-shutdown.** The shutdown runs under the slot's
flock, so nobody can be handed a half-shut simulator. It also writes a
`shutting-down.json` marker for those 5-7 seconds, and that is what lets
`lease` tell it apart from a consumer: instead of counting the slot as in
use (and failing "at capacity" at `--max 1`) or provisioning a brand-new
simulator next to it, the lease waits for the shutdown to finish — at most
60s — and takes that slot, which `EnsureProvisioned` then boots. A marker
from a dead process or older than two minutes is ignored.

**Why no warm pool.** One simulator kept booted per group would save those
~12s, but only on the first lease after five idle minutes, and it would cost
~1 GB per group around the clock: five or six groups in use is five or six
gigabytes, exactly the memory whose shortage started this. `--warm N` still
exists for a machine with memory to spare; with it, `--cold` leaves alone
the N slots `--warm` keeps, rather than shutting them down for the floor to
boot again on the next pass.

### Recycling: shut down, scrub, purge

A slot that has been used costs three different things, and until
recently `reap` could only address the first and the last of them.

| | what it reclaims | what it costs you |
|---|---|---|
| `--cold D` | the memory of a booted-but-idle simulator (~1 GB each) | a cold boot (~12s measured on 2026-10-22) next time that slot is acquired |
| `--scrub N` | the disk a slot's *generated* data holds: caches, unified logs, temporary files | nothing a slot cannot regenerate |
| `--purge N` | all of that slot's disk, by deleting the simulator | a re-provision, and a **different** simulator |

The middle row is the one that did not exist. A slot that stayed useful
kept every log and cache it had ever produced, and the only way to get
that disk back was to destroy the slot. Measured on this pool's own
slots, each ~4GB simulator was holding 1.3–1.9GB of exactly that data,
over a gigabyte of it unified logs — so the choice was a full purge or
nothing, on a machine that regularly ran out of disk.

Why the distinction matters beyond convenience: a purged slot comes back
as a newly created simulator, and this project has already established
that two slots of the same device and runtime can render system colours
differently (see [What slimming does not
fix](#what-slimming-does-not-fix)). Purging to reclaim disk therefore
risks handing a repo a slot whose renderer is not the one its snapshot
baselines were recorded against. Scrubbing keeps the device, its UDID,
its installed apps and its renderer, and takes back only what iOS will
regenerate on demand.

It is safe to schedule for the same reason. `--scrub` reuses `--purge`'s
own code path, so it inherits every guard `--purge` has before it may
touch a slot: the flock is free, no live lease sits on it, it is not
quarantined, its device exists, that device's real name in the default
set is exactly what this slot must own, and it is already shut down.
What it deletes is fixed by `--scrub-categories`, which defaults to
`caches,logs,temporary` — the categories iOS regenerates locally.
Installed apps, documents, app data and user media are not cleanup
categories at all and are never passed to anything. `--dry-run` reports
what each slot would give back without deleting a byte.

The Homebrew service runs `--scrub 120 --purge 5760`: four days cold and the
slot is deleted, simulator and directory. Before that, nothing scheduled ever
deleted a slot a repo had stopped using: on 2026-12-10 the pool held 21
simulators (33 GB) and 14 of its slots had been cold for between 3 and 40
days; deleting them by hand took the folder to 21 GB.

**Why four days.** The cost of a purge is a re-provision and a different
simulator, so the threshold has to clear the longest quiet stretch of a normal
week. Friday evening to Monday morning is about 64 hours and a long weekend
(Friday evening to Tuesday morning) about 87, so two days would purge every
slot used only on weekdays, every weekend. Four days (96 hours) clears both
and still collects the 14 slots above, the youngest of which had been idle
three days, a day later than two days would have. The slots in use that day had
last been used one to three hours earlier. The usage history of the deleted
slots was gone by then, so this rests on the weekly rhythm and that one
measurement, not on a measured distribution; change it by passing a different
`--purge` (minutes), or run `reap --purge N --dry-run` to see what a value
would delete.

**What it never deletes.** It reuses the per-slot path `--scrub` runs on, so
it never touches a slot whose flock is held, that has a live lease, that is
quarantined, whose device is still booted, or whose device is not named
exactly what that slot must own — which excludes every simulator that is not
`SIMPOOL_`-named, yours included.

### Runner leftovers: BAZEL_TEST_ simulators

Bazel's own Apple test runner (rules_apple) creates a simulator named
`BAZEL_TEST_<device>_<runtime>_<hash>` for a test action and deletes it when
the action ends. An action that is cut short never deletes it, and nothing
else does: on 2026-12-11 nine of them (~20 GB, one to ten days old) sat shut
down on one machine. They are not pool slots, so none of the passes above
sees them.

`reap --purge-bazel-test-sims 6h` deletes the ones that have been shut down
for six hours or more. Six hours because a runner creates and deletes its
simulator within one action, and the longest test timeout Bazel offers
(`eternal`) is one hour: a shut-down simulator six times older than any run
can be is a leftover. The age is that of the device's `device.plist`, which
simctl rewrites on every boot and shutdown (the files under `data/` are no
use: a booted simulator keeps writing there).

It only deletes a device that is shut down, whose name starts with
`BAZEL_TEST_`, and whose age it could read; it checks the state again just
before deleting, and never deletes a runtime. A booted one is never touched:
a test may be using it. `--dry-run` lists what it would delete.

Pointing the Apple tests of a repo at simpool's runner
(`bazel/simpool_ios_test_runner.bzl`) instead of rules_apple's own removes
the cause: its simulator is a pool slot, with a lease, `--cold` and `--purge`.
This purge is the safety net until a repo does.

### A clean slot: language, region, appearance, text size

A slot used to come back to the pool carrying whatever device-wide
settings its last consumer left on it, and nothing anywhere said so. A
screenshot run put a slot into German; the slot went back into the pool in
German; the next snapshot suite to get that slot would have recorded German
baselines, and the only way to find out was to read a published screenshot.
`mav sim language` now exists precisely so a matrix can walk fourteen App
Store languages, so slots get their language changed on purpose, many times
a day.

**What counts as dirty.** Only the settings that change what a screenshot of
*any* app looks like — the ones that make the same suite give different
answers depending on which slot it was handed:

| | how a consumer sets it | survives a reboot |
|---|---|---|
| language (`AppleLanguages`) | `mav sim language`, `defaults write -g` | yes |
| region (`AppleLocale`) | same | yes |
| 12/24-hour clock (`AppleICUForce24HourTime`) | same | yes |
| appearance, light or dark | `simctl ui appearance` | yes |
| text size (Dynamic Type) | `simctl ui content_size` | yes |
| increase contrast | `simctl ui increase_contrast` | yes |
| status bar overrides (9:41, full battery) | `simctl status_bar override`, `mav --preset appstore` | **no** — but pool slots stay booted for days, so between two consumers of a warm slot it is as sticky as the rest |

**What does not**, deliberately: installed apps, their containers, the
keychain, added media. Those change what a screenshot of *that* app looks
like, never one of an unrelated app; a suite installs its own build anyway;
and wiping them would throw away the reuse that makes a warm slot worth
having and charge a reinstall on every acquisition — the same argument
`--scrub` makes for leaving stored data alone.

**Where it is restored: at hand-out, not on release.** Restoring on the way
out only works for a consumer that gets to the way out. A SIGKILL skips
`with`'s deferred cleanup outright, and `acquire`/`lease` have no release
step at all in the crash case — a lease just expires, with nobody running.
The node that dies halfway through is the case that actually happens, and
it is exactly the one "restore on release" cannot cover. `reap` is no
better: it is a scheduled disk pass over cold slots, so a slot dirtied at
10:00 and handed out at 10:05 never meets it, and it never touches a slot
that stayed booted. Hand-out is the only point guaranteed to run between
one consumer stopping and the next one seeing the slot.

**A sticky lease renewal is not a hand-out.** `mav` calls `simpool lease`
before every single command, so a matrix does `mav sim language set de-DE`
and then takes its capture through another lease call. Resetting there
would put the slot back into Spanish between the two and shoot fourteen
identical captures. The reset only fires when the slot actually changes
hands.

Measured on an iPhone 17 Pro @ 26.3 slot: a clean slot costs +1.5s on a
fresh claim (6.4s vs 4.8s, the reads run in parallel), a sticky renewal
costs nothing at all (4.9s, no reads), and a dirty one costs ~8s more
because a language change needs SpringBoard restarted before the status bar
stops drawing the old language.

**The baseline** is the host Mac's own language and region — exactly what a
hand-made `simctl create` gives you, so switching this on changes no
existing snapshot baseline anywhere — plus iOS's factory defaults for the
rest (`light`, `large`, contrast off, no status bar overrides). Uniform
across the whole pool on purpose: "the same suite gives the same result
whichever slot you got" is the entire point.

```
SIMPOOL_LANGUAGE=en-US   # override the baseline language
SIMPOOL_REGION=en_US     # override the baseline region
SIMPOOL_RESTORE=0        # turn the whole reconcile off
```

`simpool status` grew a `LOCALE` column, read live off each simulator's own
container (so it answers for a shut-down slot too, which is the one nobody
would otherwise look at) and marked `!` when it differs from the baseline:

```
GROUP               SLOT    AVAILABLE  CAPABILITIES  LOCALE         DEVICE STATE
iPhone-17-Pro@26.3  slot-2  free       slim          de-DE/de_DE !  Booted
iPhone-17-Pro@26.3  slot-4  free       slim          es-ES/es_ES    Booted
```

### Why a slot can be refused

`--max` is only one of the reasons a slot doesn't get handed out, and it
used to be the only one anything said out loud. There is one availability
verdict per slot, computed in one place (`pool.SlotAvailability`) and used
by both the commands that report (`status`) and the commands that decide
(`with`/`acquire`/`lease`):

| AVAILABLE | Meaning |
| --- | --- |
| `free` | Nothing stands between this slot and a new consumer. |
| `busy` | Its `flock` is held — a live `with`/`acquire`. |
| `leased` | A live `simpool lease` reservation belongs to another key. |
| `quarantined` | Nobody holds it, but a process that could still be using its simulator is alive (or the check to find out failed) — see "Poison and recovery" below. |
| `unverifiable` | A check itself could not complete. Never read as free. |

**A quarantined slot's simulator does not stay booted.** Whatever keeps a
slot quarantined holds neither its lock nor a live lease, so nobody the pool
answers to is using that simulator — yet it used to stay booted, ~1 GB each,
for the 30-minute residue grace, or for good when what was left behind is
not residue simpool may kill. `reap` (every minute under the service) now
shuts down a booted quarantined slot's own simulator in the same pass,
without waiting for `--cold`, and `simpool release` does it at once when the
slot it just released stays quarantined. Once the simulator is down, the
next pass reclaims the residue as "target not running" and the slot is
`free` again. A failed shutdown is logged to the reap log and retried by the
next pass. `--disown-poisoned` leaves the device as it found it, because it
may delete it next.

`quarantined` is the one that used to be invisible. A slot in that state
has a free `flock` and no live lease, so `status` called it **free**, while
every acquisition path refused it — and, at `--max 1`, refused it with
`pool at capacity: every slot is busy or leased elsewhere`, which was not
what had happened, followed by "run `simpool status` to see who holds
them", which then showed a pool with nothing wrong in it. Both halves of
that are fixed: `status` reports the same verdict the acquisition paths
reach, and a refusal names, per slot, the reason that slot was refused.

**Your own lease session's residue never quarantines you.** A `simpool
lease` hot loop leaves processes behind that carry the slot's UDID in their
own argv — `simctl spawn <udid> log stream`, `axe describe-ui --udid
<udid>`, the booted app itself. Those are not orphans simpool may kill (it
did not spawn them), so the slot they belong to is quarantined against
other callers for as long as they live. It used to be quarantined against
the key that created them too, the moment its lease lapsed: with `--max 1`
there was no second slot to fall back to, so that key could never lease
again at all, and `simpool release` didn't help, because the lease was
never what was blocking it. A key is now exempt from *its own* residue —
identified by the slot's lease (expired or not) and, once `release` has
removed that, by the lease key recorded in `meta.json`. The exemption is
narrow on purpose: only for a slot last held in `lease` mode, only for a
non-empty key that matches, and never for a still-alive `with`-spawned
process group or a liveness check that failed to complete.

**Releasing also reclaims what the session left behind.** The exemption
above keeps a key out of its own way; it does nothing for everyone else,
and the slot stays quarantined against them while the residue lives. The
reported case is a completely normal, successful run: `mav run`, then
`simpool release --key`, then `xcrun simctl shutdown` — and `idb`'s
companion daemon survives all three (its own `--help`: "Terminate if the
target goes offline" defaults to false), so the slot sits in `quarantined`
with the pid named in `status`'s WHY column. Reproduced twice on one iPad
slot hours apart before this was written.

Nothing was broken about the reclamation itself — an acquisition landing on
that slot, or a `simpool reap` pass, kills exactly that residue and always
did. What was missing was a trigger at the moment the residue is created:
every path that could act is an *observer* that arrives later, if at all,
and until one does, the slot is out of the pool. In practice that window
ended when a person read the pid out of `status` and killed it.

`simpool release --key K` now does it, for exactly K's own residue on a
slot K's own lease held. It is also the only caller that *can*: at that
instant the device is still booted and the slot was used seconds ago, so
neither "the device is confirmed not running" nor "the slot has been idle
for 30 minutes" can hold, and the general check can only reach "a live
process still references this device" — never a kill candidate for anyone
who cannot prove the session is over. K can: it is the session, saying so.
The kill surface is unchanged (an `idb_companion`, or an orphaned
`simctl spawn <udid> log stream`, both identified by exact argv shape, on a
device confirmed by name to be this slot's own), and the reclaim refuses
outright if a lease is alive on the slot again, if the slot was last held
by `with`/`acquire`, or if anything else at all is attached to the device.
A release whose reclaim refuses still succeeds — it reports what still
stands in the way, exactly as before.

**`with` and `acquire` do the same for themselves, as they exit.** A lease
key is not the only session that can say it is finished, and it was the
only one that could. `acquire` holds a kernel flock and carries no lease
and no key at all, so `simpool release` matched nothing of its on any slot:
it said `no active lease for key …` — true — and reclaimed nothing, which
left an acquire session's own companion quarantining its slot for the full
thirty minutes. Both halves of that were reported on the same day as two
separate defects. They are one gap, and the missing piece was that only a
lease could declare itself over.

So `with` and `acquire` now reclaim their own residue on the way out, in
the instant before they drop the flock. That instant is what makes it safe:
while the process still holds the lock, nobody else can have been handed
the slot, so nothing it kills can belong to another caller's work. The
attribution is the slot's own recorded `ownerPid` rather than a key, which
is strictly stronger evidence — the kernel identifies the attesting
process, and it is the holder. Everything else is identical to the release
path, the kill surface included: the same two argv-identified classes, the
same device-identity check, the same refusal the moment anything that is
not one of them is attached to the device.

**If you are testing any of this, keep the UDID out of your own argv.**
Occupancy is decided with `pgrep -f <udid>`, so *any* process carrying a
slot's UDID on its command line is a live consumer of that slot — a
`grep`, an `awk -v udid=…`, a `ps | grep` in a shell function. A script
written to measure whether a slot came back to `free` quarantined the very
slot it was measuring, on every poll, and the result read exactly like a
simpool defect. Pass the UDID through the environment instead
(`U="$udid" awk '$0 ~ ENVIRON["U"]'`): environment variables are not in
argv and `pgrep -f` cannot see them. The same applies to reading the
result: a slot polled in the first seconds after a kill can still report a
live consumer because macOS has not reaped the corpse yet, so wait for the
state to settle before calling it a verdict.

**What `release` will not do, and now says so.** A flock has no key, so
`simpool release` cannot address a slot held by `with`/`acquire`, and it
never could. What changed is the output: instead of the bare `no active
lease for key …` that was twice read as a failure (one node reported a slot
orphaned that was not; another concluded `release` was broken), it now
names the slots that are held and by which pid, and says plainly that this
is not a failure and not something to release — the kernel drops that lock
the instant its holder exits, including on SIGKILL, with no cleanup step.

`--max 1` is therefore usable for a repeated single-slot workload, which is
the point of setting it: it bounds disk (~1.75GB per resident slot), and a
disk bound that turns into a total block pushes people to raise the cap,
which is backwards. A *booted* slot has never counted as unavailable and
still doesn't — booted with no consumer is exactly the warm slot the pool
exists to hand back.

### Waiting for a slot says so, every 15 seconds

`with`/`acquire` poll for a slot when the group is at its cap, and the
default `--wait` is 10 minutes. That wait used to be completely silent:
nothing was printed until it either got a slot or gave up, so a caller
queueing for two minutes showed a still screen for two minutes. Measured on
this machine, queueing takes 21–79ms whenever a slot is actually usable, so
any wait long enough to notice means the group genuinely has nothing free —
and one acquisition reported `acquired … in 2m01s` with nothing printed in
between. Several agents queueing normally were investigated as hung on
exactly that evidence.

It now says what it is waiting for, first after one poll and then every 15s:

```
simpool: waiting 2s for a slot in iPhone-Duo@27.1 — slot-0 busy (its flock is held)
```

The per-slot reason is the point, not the elapsed time: "three quarantined,
three leased" means go and look, "six busy" means wait. It is the same
enumeration the refusal has always carried (see "Why a slot can be
refused"), condensed to one line and printed while it is still useful
instead of only on giving up. An acquisition that never waits prints
nothing.

### `reap --warm N` is a floor as well as a ceiling

`--warm N` used to shut down free simulators beyond N and never start the
ones that were missing, so "keep N warm" only ever meant "keep no more than
N warm". It now also boots free, shut-down slots until the group reaches N,
most-recently-used first.

The number behind it, measured on this machine: provisioning a slot whose
simulator is already booted takes **5.9–6.2s**, and one that is Shutdown
takes **18.5s**. Getting the lock is 21–79ms either way, so cold boot is the
whole difference — about 12 seconds paid on the critical path of every task
that lands on a cold slot. `preboot` exists precisely to pay that ahead of
time and **nothing invokes it**: zero occurrences across the Makefiles,
`MUSTS.yml` files and shell hooks on this machine. That is why the floor
lives in the scheduled `reap` rather than in a hook or a Makefile target.
Anything that depends on somebody remembering to call it has been tried and
is already failing.

**It never warms while memory is tight.** Warming is speculative by
definition — the slot may never be used — so it is the first thing that
should give way. Below 35% free memory nothing is booted, and it says so,
with the number:

```
WARM  iPhone-17-Pro@27.0  not warming 3 slot(s): 16% memory free, below the 35%
      floor — a simulator booted now would cost a running suite more than it saves
      the next one
```

Declining quietly would be the same defect as the silent wait above. The
threshold comes from a real failure rather than caution in the abstract: a
snapshot suite on this machine died seven times in one day for memory, and
free memory at launch separated the outcomes cleanly — 2 of 2 runs that
finished were above 58% free, 7 of 7 that died were below. The default sits
below that observation because a slim slot is far cheaper than that suite
(229–345MB resident measured idle, against ~1.75GB for a full one); override
it with `SIMPOOL_WARM_MIN_FREE` as an integer percentage. Memory is re-read
between boots, so a group several slots short cannot walk the machine down
past the floor one boot at a time.

`--warm 0` (the default) disables both halves.

### Warming up ahead of time

`simpool preboot --device D --os V [--count N] [--max M]` provisions N
slots — booting their simulators — and releases them immediately, with no
consumer attached. Point it at a checkout's first-use device+OS group
(a shell hook, a CI setup step) so the session that follows finds a warm
slot instead of paying the ~110s cold-boot cost on its own critical path.
It never waits for capacity (a full group is left exactly as it is) and
never holds a slot beyond the provisioning step itself, so it can never
starve a real acquisition racing it for the same slot number. There's no
`--reconcile`: `--count` is always the caller's explicit ask, nothing
inferred from history.

### MAV in the hot loop

`with` holds its lock for the lifetime of one process — perfect for
`bazel test` or `mav run`, which are single long-lived commands. It is the
wrong shape for how MAV is actually driven interactively: an agent calls
`mav tap`, `mav swipe`, `mav screenshot`, one short independent process at
a time, dozens of them, with nothing to hold a lock across. `acquire`
doesn't fit either — it prints the environment but then blocks holding
the lock until signaled, so something still has to stay alive to release
it.

`simpool lease` is the third shape, built for exactly this. It prints one
line — the slot's UDID — and exits immediately. Point MAV's
`target_command` (`.mav/config.yaml`, MAV 0.9.1+) at it:

```yaml
target_command: simpool lease --device "iPhone 17 Pro" --os 26.3
```

Every `mav tap`/`mav swipe`/`mav screenshot` MAV runs will now call this
before each action to resolve its target. Leases are **sticky by key** —
default `--key` is the current git repo's root (or the working directory
if there's no repo) — so every call from the same repo lands on the same
slot, renewing a TTL (default 10 minutes, `SIMPOOL_LEASE_TTL`) each time.
Two worktrees of the
same repo get two different keys, and therefore two different simulators,
automatically. Release explicitly with `simpool release` once a session is
done, or just let the TTL lapse.

**The default key is the worktree, not the repository.** Measured, and
pinned by a test: `git rev-parse --show-toplevel` in a linked worktree
returns that worktree's own path, so `~/Projects/App` and
`~/Projects/App/.claude/worktrees/feature` are two keys and two
simulators with nothing to configure. Do not "fix" this by reaching for
the repository (`--git-common-dir`, the single `.git` every worktree
shares) — that would collapse every worktree of a repo onto one slot.

**What no path can separate is two callers in the same directory**, and
that is what actually went wrong: two agents launched from one checkout
have genuinely the same location, so they get the same key and the sticky
renewal hands them one simulator. Set `SIMPOOL_LEASE_KEY` once per
session and every `simpool lease`/`release` underneath it inherits it:

```sh
export SIMPOOL_LEASE_KEY="agent-$AGENT_NAME"   # anything unique per session
```

That is the automatic form of the rule below, and the reason it is an
environment variable rather than something clever: an env var is the one
identity that is both stable for a whole session *and* inherited by every
process it spawns. Deriving the key from the calling process instead
would have the second property and not the first — mav runs
`target_command` under a new mav process per `mav run`, so the key would
change between invocations of one agent and the stickiness the lease
exists for would be gone. Precedence is `--key`, then
`SIMPOOL_LEASE_KEY`, then the worktree path, then the working directory.

**One key means one simulator, and `--max` has nothing to say about it.**
The sticky renewal hands a key back its own slot *before* any capacity
accounting runs, so two callers sharing a key share a simulator even at
`--max 1`. That is the design — it is what makes a hot loop a hot loop —
but it is also how two agents launched from the same checkout ended up
driving one simulator and reading each other's state back as if it were
their own. **Give each concurrent caller its own `--key`** (its worktree
path, its agent name, anything unique) and the second one gets a clean
capacity refusal instead of a shared device.

The tell is already on stderr, one line per call:

```
simpool: leased iPhone-17-Pro_26.3/slot-0 for key "/Users/me/Projects/App" in 12ms
```

Two callers printing the *same* key is the whole diagnosis. Since a
recent change simpool also says so itself when it can prove it — when the
session that last leased this slot under this key is still alive and is
not you:

```
simpool: warning: another live session (pid 41337) is already leasing this slot under key "…"
```

It is a warning and never a refusal (sharing a key on purpose is exactly
what stickiness is for), and it is deliberately quiet for a hot loop
renewing its own slot, for a driver that has since exited, and whenever
the evidence is not conclusive.

**Every lease and release stamps the machine's state.** The handout line
and the release line both carry the 1-minute load average and free swap:

```
simpool: leased iPhone-17-Pro@26.3/slot-0 for key "…" in 12ms (load 12.06, swap 1209M free)
released …/slot-0 (key "…") (load 31.40, swap 210M free)
```

It decides nothing and blocks nothing. It exists because the question
"what was the machine doing when that measurement ran?" got asked three
times in one night, after the fact, about runs that had already finished,
and nobody could answer it. Two readings around one session are what make
them worth anything: a run that started on a quiet machine and ended on a
loaded one is exactly the shape nobody could reconstruct afterwards. Cost
is one `sysctl` exec, measured at 2.2ms.

**Why there is no threshold, and no input canary.** A batch of six UI
captures came back stuck on a machine at load 66, which looked like a
simulator that had gone deaf — accepting gestures and discarding them. Two
things were checked before building anything on that:

- **A dead HID daemon does not mean a deaf simulator.** Six booted slots
  were sampled; two had `com.apple.coredevice.dtuhidd` gone with exit
  status -9 while SpringBoard and backboardd were alive. One of those two
  was then driven directly: it accepted a swipe and the accessibility tree
  changed. The control slot, with a healthy daemon, also moved — so the
  gesture path was working, and "both moved" means what it says. The
  signature predicts nothing. (There *is* a published failure of this
  shape — Xcode 27's Device Hub taking over the HID surface — but in those
  reports a shutdown+boot does not recover it, and here it did. Probably a
  different mechanism; worth knowing before chasing the published one.)
- **A canary at handout would check the wrong instant.** If input loss is
  a property of the machine under load rather than of the slot, a gesture
  probe passes at handout and the run goes deaf ten minutes later, during
  the batch. It would have reported healthy and been right.

The load evidence is a single batch with no control arm and two variables
moving at once. That is why this records and does not refuse: a threshold
invented from n=1 would stop the pool for something nobody has measured.

**The TTL has to cover the longest silence, not the shortest gap.** This
used to be three minutes, on the reasoning that a lease only bridges the
seconds between consecutive hot-loop calls and that a short TTL lets an
idle repo hand its slot back quickly. That measured the wrong interval. A
`mav run` step is 4-8 minutes on a loaded machine and makes no calls while
it runs, so at three minutes the lease expired *under its live owner*,
mid-run: the next `mav open` was handed a different slot and cold-booted a
simulator nobody needed — four of them in one session, on a machine that
had 6.9 GB of disk left. A reservation that lapses while its holder is
still working is not a reservation.

Ten minutes clears a real run with headroom. That is not the "keepalive
that proves existence rather than progress" trap: nothing renews a lease on
a timer and no background thread renews it at all — a lease is extended
only by an actual `simpool lease` call, which is the consumer doing another
unit of work. A consumer that hangs stops calling and its lease expires
within one TTL no matter what the process is still doing. A longer TTL
lengthens how long a *dead* owner's slot stays reserved; it does not create
a way for a *stuck* one to keep renewing. Raise or lower it with
`SIMPOOL_LEASE_TTL` or `--ttl`.

A workload with a real long-lived process of its own to attach a lock to
(`bazel test`, or `mav run` invoked directly rather than through
`target_command`) should still use `with`, not `lease` — see "Environment
`with`/`acquire` export" and the top of this section for that
distinction.

**A lease is not a flock, and it does not pretend to be one.** `with` and
`acquire` are backed by a real kernel `flock()`: the instant the holding
process dies, for any reason including SIGKILL, the lock is gone — no
cleanup step required. A lease has no equivalent. It is a plain
timestamped reservation file (`lease.json`) that expires by wall-clock
time; if the agent session holding it vanishes, the slot simply stays
reserved (and unusable by anyone else) until the TTL runs out, however
that compares to how quickly the session actually finished. That is a
real, accepted weakness in exchange for fitting a workload that has no
long-lived process to attach a lock to at all — accept it consciously, and
call `simpool release` when a session ends if you want the slot back
sooner than the TTL.

The two mechanisms are mutually exclusive over the *same* slot: `with`/
`acquire` refuse a slot with a live lease even though the lease never
holds the flock, and `lease` refuses a slot whose flock is currently held,
even though holding a lease doesn't require one. Both paths funnel through
the same allocation lock that already arbitrates slot creation, so a
`with` and a `lease` racing for the same slot can never both win it.

### Environment `with`/`acquire` export

```
MAV_TARGET_KIND=simulator
MAV_TARGET_UDID=<udid of slot 0>
MAV_TARGET_NAME=<device>
MAV_TARGET_RUNTIME=<runtime id>
MAV_EXACT_RUN_DIR=<dir private to this invocation>
SIMPOOL_UDID_0..N-1
SIMPOOL_NAME_0..N-1
```

`SIMPOOL_NAME_N` is slot N's simulator *name* in the default device set
(`SIMPOOL_<roottag>_<device>@<os>_slot-N`) — for a consumer that creates or
reuses simulators by name rather than UDID, such as `rules_apple`'s
`ios_xctestrun_runner` (`simulator_creator.py --name`, reuse-by-name on by
default), this is what lets it be pointed at the pooled simulator instead of
creating a brand-new `New-<device>-<os>` one every run.

There is no `SIMPOOL_DEVICE_SET_N` — every pooled UDID lives in the
default device set, so it is already usable by a plain `xcrun simctl`
call, by MAV, by `axe`, by `idb`, with no extra flag and no code change on
their end:

```
simpool with --device "iPhone 17 Pro" --os 26.3 --count 2 -- \
    mav run flow.yaml --target "$SIMPOOL_UDID_0" --target "$SIMPOOL_UDID_1" --jobs 2
```

## Bazel: `simpool_ios_test_runner`

`ios_xctestrun_runner`'s stock simulator creation (`rules_apple`'s own
`simulator_creator.py`) already reuses one fixed-name `BAZEL_TEST_<type>_<os>`
simulator by default rather than creating a fresh one per action — but
that's the actual problem, not the fix: with more than one test action
running at once (the normal case with `--local_test_jobs` > 1, or several
repos/agents on the same machine), they all resolve and reuse that *same*
name, so concurrent test actions collide on one shared simulator. (A
different rule, Google's `xctestrunner`/`ios_test_runner`, does create a
fresh `New-<device>-<os>` simulator per action and delete it in a Python
`finally` that a `SIGKILL` — a Bazel test timeout, an interrupted CI job —
skips entirely, leaking 1-3GB per skipped run; that is a real bug, just not
this rule's.) Either way, nothing in the stock behavior gives concurrent
test actions their own simulator safely — which is what a `simpool` pool
actually provides.

`simpool_ios_test_runner` is a full replacement for `ios_xctestrun_runner`
that resolves its simulator from a `simpool` pool instead: no per-run
simulator, no leak, and — because it owns its own `test_runner_template`
rather than hooking `pre_action`/`post_action` on top of the stock
rule — it holds the pool slot's flock for the *entire* test action
(simulator resolution through cleanup), not just a short setup/teardown
step that finishes before the test itself even starts. That's what makes
two test targets running concurrently land on two different slots instead
of serializing behind one lock: each test action's `simpool with` call
races the others for a free slot exactly the way two independent shell
invocations would.

Zero configuration: no `.bazelrc` `--run_under` prefix, no `--test_env`.
Each test action resolves the `simpool` binary and the pool's real `$HOME`
for itself (a Bazel test action's environment is sanitized — no inherited
`PATH`, no `$HOME` — so nothing here can be assumed to arrive from the
caller).

#### When `simpool` cannot be found, the test action fails

Until v0.22.0 it fell back instead: it built a fixed-name
`BAZEL_TEST_<device>_<os>` simulator, warned on stderr, and carried on. That
warning is not enough. Nobody reads the stderr of a test that passed, and
what it leaves behind is a simulator with no lease, that no `simpool reap`
pass collects, and that every concurrent test action missing `simpool` piles
onto at once. Two simulators born that way were found still booted days
after the sessions that made them had been closed, with the machine at a
load average of 212.

So a missing binary is now an error, and the error says where it looked:

```
error: simpool binary not found. Looked in $SIMPOOL_BIN,
       /opt/homebrew/bin/simpool, /usr/local/bin/simpool, and $PATH
       (retried for ~3s, in case a 'brew upgrade' was relinking it).
       This test action needs a pooled simulator and will not make one of
       its own: a simulator created here has no lease, no reaper, and
       nothing that ever shuts it down.
       Install simpool — 'brew install bitomule/tap/simpool' — or point
       $SIMPOOL_BIN at it.
       To run without a pool on purpose, ...: SIMPOOL_OPTIONAL=1
```

**Running unpooled is still possible, as a decision rather than a
consequence.** A machine without `simpool`, a CI runner, a fresh checkout:
set `SIMPOOL_OPTIONAL=1` (in Bazel, `--test_env=SIMPOOL_OPTIONAL=1`) and the
old behaviour comes back, warning included. It must be exactly `1` —
`SIMPOOL_OPTIONAL=0` reads as "no" to everyone who writes it, and silently
meaning "yes" would hand the pool away to someone who asked for the
opposite. The point of the switch is that whoever sets it knows what they
are accepting, which is precisely what nobody knew before.

**The lookup retries for ~3 seconds before giving up.** `brew upgrade`
unlinks `/opt/homebrew/bin/simpool` and relinks it a moment later, and a
test action that looks inside that window sees no binary at all — the most
likely explanation for the one stray `BAZEL_TEST_*` simulator found on this
machine (unproven: no surviving test log carries the warning, and that path
is the only thing in the runner that produces the name). A miss is not proof
of absence. The happy path sleeps zero times.

After a failed test run against a pool slot, the runner probes whether the
simulator itself is still responsive (a cheap, read-only
`simctl spawn <udid> launchctl list`) and shuts it down if it isn't — so an
infrastructure failure (CoreSimulator crashing, SpringBoard dying mid-run,
as opposed to an ordinary assertion failure) doesn't leave a simulator that
`simctl list` still calls "Booted" but never responds to anything again in
the pool, waiting to be handed to the next consumer as-is. Only checked on
failure, so it costs nothing when tests pass.

`device_type`/`os_version`/`wait` are validated at analysis time before
they're substituted into the generated test-runner script: since that
substitution is a literal, unescaped string replacement, a value containing
a double quote, backtick, `$`, backslash, or newline would otherwise be
able to break out of the script's own quoting. A bad value now fails the
build with a clear message instead of producing broken (or exploitable)
bash discovered only once a test actually runs.

`max_slots`/`wait` attributes on the rule forward to `simpool with
--max`/`--wait` for its device+OS group; both default to unset, which
defers to `simpool`'s own defaults (3 resident slots, 10 minute wait — see
"Capacity" above). Mind `--local_test_jobs` when raising `max_slots`: more
concurrently-scheduled test actions than resident slots means the excess
actions block inside `simpool with`'s wait instead of running, and a
blocked action that outlives its test's Bazel `size`/`timeout` (300s for
`size = "medium"`, well under `simpool`'s own 600s default wait) is
reported as a plain TIMEOUT with nothing pointing at pool contention as the
cause.

```bzl
# MODULE.bazel
bazel_dep(name = "simpool", version = "0.3.0")
git_override(
    module_name = "simpool",
    remote = "https://github.com/bitomule/simpool.git",
    commit = "<pinned commit>",
    strip_prefix = "bazel",
)
```

```bzl
# BUILD.bazel
load("@simpool//:simpool_ios_test_runner.bzl", "simpool_ios_test_runner")

simpool_ios_test_runner(
    name = "iphone_17_pro_test_runner",
    device_type = "iPhone 17 Pro",  # must match `simpool ... --device`
    os_version = "26.3",            # must match `simpool ... --os`
)

ios_unit_test(
    name = "MyTests",
    minimum_os_version = "17.0",
    runner = ":iphone_17_pro_test_runner",
    deps = [":MyTestsLib"],
)
```

`os_version` takes either the runtime's exact version or its major.minor:
with the iOS 26.3.1 runtime installed, `"26.3.1"` and `"26.3"` both land on
it (`xcrun simctl list runtimes` lists it as `iOS 26.3 (26.3.1)`, with the
identifier `com.apple.CoreSimulator.SimRuntime.iOS-26-3`). That is the
same rule `simpool --os` follows, so the runner finds the slot the pool
provisioned whichever form the target uses. rules_apple's stock
`ios_xctestrun_runner` does not agree with itself across releases. 4.x
builds the runtime identifier from the string (`"26.3"` →
`...iOS-26-3`), so `"26.3.1"` finds nothing. 5.x compares `os_version`
to the runtime's `version` exactly, and when that misses it takes the
runtime matching the SDK the tests were built with, so `"26.3"` with
Xcode 27.1 runs on the iOS 27.1 runtime without saying so. For a value
both runners read under rules_apple 5.x, use the full version.

`ios_ui_test` targets work with the same runner. Since Xcode 27.1,
`XCTRunner.app/Info.plist` ships as a binary plist; the runner converts it
to XML before filling in the runner's name and bundle identifier and back
to binary afterwards, as rules_apple's own runner does.

Before `xcodebuild` runs, the runner uninstalls from the simulator every
app it is about to install (the test host, and for UI tests also the
`-Runner` app), so each test run starts from an empty app container.
Bazel's zips date every file 1980-01-01, and the simulator reinstalls an
app it already has as a delta patch that keeps any file with the same size
and modification time. Without the uninstall, a resource whose text
changed but not its length (a translated string, say) stayed from the
previous build. Touching the files does not fix it reliably: the comparison
is to the whole second, so two installs less than a second apart still keep
the old file. The uninstall costs about 0.4 s for a 120 MB app;
`--test_env=SIMPOOL_UNINSTALL_TIMEOUT=<seconds>` (default 60) bounds it.

Then just `bazel test //:MyTests` — no wrapper, no flags. A pool for that
device/OS group does not have to exist yet: the first test action creates
the slot it needs. The `simpool` **binary** does have to exist (see
[Build](#build)), because as of v0.22.0 a test action that cannot find it
fails rather than building a simulator of its own — see [When `simpool`
cannot be found, the test action
fails](#when-simpool-cannot-be-found-the-test-action-fails).

### Simulator diagnostics are off on the xcodebuild path

When a test **fails**, Xcode collects verbose diagnostics from the
simulator — a sysdiagnose — and that collection carries its own
600-second timeout. On a machine with several pool slots booted it reaches
that timeout instead of finishing: measured in one app at **650s of a 739s
action whose tests take 56s**. It fires only on a red test, so the cost
lands squarely on whoever is iterating, and from outside it looks like a
hung `simctl` rather than like Xcode doing something deliberate.

The runner therefore passes `-collect-test-diagnostics never` in its own
argument list, on the `xcodebuild` path only. Two ways to ask for the
diagnostics back, because a crash or a hang *inside* the simulator is
exactly what a sysdiagnose is for:

```sh
bazel test //:MyTests --test_env=SIMPOOL_COLLECT_TEST_DIAGNOSTICS=on-failure
```

or pass `-collect-test-diagnostics` yourself in `xcodebuild_args`, which
wins outright — the runner leaves it alone rather than appending a second,
contradictory copy.

**Do not put this in your own `xcodebuild_args` to get the default.**
Setting `xcodebuild_args` at all *selects* the `xcodebuild` path: a
non-empty list is one of the conditions that turns it on, so a target
running today on the fast `simctl spawn` path would be moved onto the slow
one in order to save a cost it was never paying.

That warning needs its qualifier, or it gets read too broadly: it only
bites a target that would otherwise be on the fast path. **A target with a
`test_host` is driven through `xcodebuild` anyway**, so a repo-level flag
on one of those costs nothing — do not go and strip it from where it is
currently harmless. What moves a target onto `xcodebuild`, and therefore
into paying this: `--test_filter`, a test host, random test order, an
XCResult bundle, `--command_line_args`. The runner prints which one it
was. Note the first: whoever filters to iterate quickly is exactly who
pays.

The reason the flag belongs here rather than in each repo is not
hypothetical. Of six consuming repos, two had patched it by hand in
different files, and one of those **only half-way** — the same repo
carrying one runner with the flag and one shared runner without, so a
session iterating through the unflagged one paid the full 600 seconds with
no way to tell that the repo had "already fixed this".

## Pool layout

```
~/Library/Developer/SimPool/
  <device>_<os>/
    slot-0/
      lock            <- flock() exclusive. The only thing that arbitrates.
      meta.json        <- udid, created, last used. Informative, never authoritative.
      lease.json       <- present only while `simpool lease` reserves this
                           slot: {key, expiresAt}. Advisory + time-bounded,
                           not flock-backed — see "MAV in the hot loop".
      runs/            <- one dir per invocation (MAV_EXACT_RUN_DIR)
    slot-1/
    ...
```

Slot 0's simulator, for the `iPhone 17 Pro` / `26.3` group, is named
`SIMPOOL_<roottag>_iPhone-17-Pro@26.3_slot-0` in the default device set
(`xcrun simctl list devices`) — deterministic, so `EnsureProvisioned` can recover
it by name alone if `meta.json` is ever lost, and unique across the whole
pool (not just within a group), since every slot now shares one device set
instead of getting its own.

The lock file is the single source of truth. `meta.json` can be lost,
corrupted, or stale without the pool becoming incorrect. `lease.json` sits
one level further down the trust chain still: an *absent* lease never
blocks anything, but a *live* one is honored by `with`/`acquire`/`reap`
exactly like a real reservation, right up until it expires. Unlike
`meta.json`, though, a lease is the sole authority for whether a slot is
available in `lease`'s flock-free reservation path, so it does not get
`meta.json`'s tolerant treatment of a read failure: an *unreadable*
`lease.json` (a permission error, a truncated file, `EMFILE` under load —
as opposed to one that's simply absent) is never read as "no lease" by
anything that hands a slot out. It's treated as busy until it can actually
be read, so a transient I/O error can never let a second consumer steal an
active reservation.

Override the pool root with `SIMPOOL_HOME` (used by the test suite to
avoid touching the real pool).

## Architecture: why simpool is the parent, not exec'd away

This was resolved by experiment, not by reasoning about it (see design doc
§4). Two options were on the table:

- **(a)** `simpool` execs the consumer, which inherits the lock fd. Simple,
  but a two-binary Go experiment showed the *grandchild* (e.g. a `log
  stream` MAV spawns and never reaps) inherits the fd too and holds the
  flock forever. Not fixable — `CLOEXEC` is a property of the descriptor,
  not of one particular `exec`.
- **(b)** `simpool` stays the parent, holds the flock, launches the
  consumer as a child with `CLOEXEC` intact. Neither the child nor its
  descendants ever see the fd.

**(b) won.** Its own failure mode is a `SIGKILL` to `simpool` itself
specifically (not its process group): the kernel releases the flock
immediately, but the child — and anything it spawned — survives as an
orphan, because the process-group sweep that normally reclaims them
(`simpool` catches SIGTERM/SIGINT and kills the child's whole process
group on every exit path it's alive to run) never gets to execute; a dead
process can't run its own cleanup.

This is **not** silently unsafe, and not permanently stuck either, as long
as the orphan's identity can be verified. `simpool with` fingerprints its
child right after launching it — `ps -o lstart=` for the child's own pid
(which, thanks to `Setpgid`, is also its process-group id), rendered under
a fixed, locale/timezone-independent environment (`TZ=UTC0 LC_ALL=C
LANG=C`) rather than whatever the ambient environment happens to be — and
records it alongside its pgid in meta.json.

Recovery happens in two places:

1. **On-demand, at the next acquisition.** `with`/`acquire`/`lease` all
   check a free-looking slot's previous consumer before handing it out; if
   it's still alive (`pool.CheckPoison`), they verify the recorded
   fingerprint against reality (`pool.VerifyConsumerIdentity`) and — only
   on an exact match — kill the process group, shut down the simulator, and
   take the slot for themselves (`pool.AttemptRecovery`). If identity can't
   be verified (no fingerprint recorded, a mismatch, or the kill doesn't
   stick — e.g. the process is stuck in an uninterruptible sleep inside
   CoreSimulator), the slot is quarantined exactly as before this existed,
   and left for a human or a later `simpool reap` to sort out.
2. **`simpool reap`**, run by a human or CI, does the same verified
   recovery for every slot it walks, on top of its other jobs (stuck-`with`
   cleanup, lease expiry, `--cold`/`--purge`).

**Exit-time shutdown is deliberately narrow.** An earlier version swept a
group's siblings from `with`'s and `release`'s exit paths and, on the theory
that an expired lease proves nobody is there, shut down live sessions'
simulators: the TTL keepalive only runs on MAV's `run` path, not on the
one-shot `tap`/`swipe`/`ui-tree` commands (see "MAV in the hot loop" above).
It also relied on the `LiveConsumers` scan (~8.5s per booted simulator).
Today's shutdown uses neither: it acts only on a free flock with no
`lease.json` at all. See [Idle shutdown](#idle-shutdown-five-minutes-and-no-warm-pool).

**One further, deliberate scope limit** on recovery itself:
`VerifyConsumerIdentity` only ever re-identifies the process-group
*leader* — the exact pid `simpool with` launched and fingerprinted. The
dominant real orphan case is that leader still running (`simpool` died
while its direct child was actively working, e.g. mid-`mav run`), which
this handles. If the leader itself has already exited but a descendant it
spawned survives under the same pgid — `PGIDAlive` still reports the group
as poisoned, but there is no live leader left to re-identify — recovery
refuses rather than trusting bare pgid membership alone (the same class of
evidence `PGIDAlive` already provides, which this mechanism exists
specifically not to trust for a kill decision). That slot stays
quarantined for a human or `simpool reap` to inspect by hand; see
`pool.VerifyConsumerIdentity`'s doc comment for the reasoning.

A live process referencing a slot's UDID on its own command line
(`procs.LiveConsumers`, `pgrep -f <udid>`-based) is a second, purely
diagnostic signal, never a kill candidate under any mode — for a `lease`d
slot in particular, that is the *healthy* state (a legitimate
`axe`/`simctl`/MAV session against the leased device, not an orphan).
`ConsumerPGID` (a process group `simpool with` itself created via
`Setpgid`) is a kill candidate only when `meta.Mode == "with"`; the one
other, much narrower exception — verified-orphaned residue (an
`idb_companion` daemon, or an orphaned `simctl spawn <udid> log stream`) —
is covered on its own just below. A check that itself fails to
complete (e.g. `pgrep` failing to fork under load) is treated the same as
"still alive" — never as "confirmed free" — and is likewise never a kill
candidate.

### Poison and recovery: orphaned residue (`idb_companion`, `simctl … log stream`)

`idb` — MAV's coordinate-tap backend — spawns one `idb_companion --udid
<udid> --grpc-domain-sock /tmp/idb/<udid>` daemon per simulator on demand,
and per its own `--help` text ("Terminate if the target goes offline"
defaults to false) never reaps it on its own. A companion routinely
outlives its simulator's shutdown; observed directly in production, one
outlived its simulator's *deletion* by nine days, still holding that UDID
on its command line. Because `procs.LiveConsumers` matches it exactly like
any other process referencing the UDID, this poisoned every slot in a
3-slot pool simultaneously (`PoisonedByLiveConsumers` on all three,
`simpool doctor` all `FAIL`) with nothing able to recover automatically —
by design, `LiveConsumers` alone is never a kill candidate (see above), so
the pool stayed wedged until someone killed the companions by hand.

`idb_companion` is different from an arbitrary process holding the UDID in
one specific way that makes it narrowly, provably safe to reclaim: it is
disposable infrastructure, not the consumer itself. The caller (`mav`,
`axe`, a human running `idb`) is what's doing the work; `idb` respawns the
companion transparently the moment anything needs to talk to that device
again, so killing an orphaned one costs nothing but a respawn.
A companion cannot be told apart from a live one by looking at the process
itself, and simpool deliberately does not try. `idb` spawns it from the
short-lived `idb` client under `preexec_fn=os.setpgrp` and records it in
`/tmp/idb/state` for later reuse (read straight out of `idb`'s own
`companion_spawner.py`), so **every** companion — busy or abandoned — is
reparented to `launchd` within seconds of being spawned, keeps its socket
open, and looks identical from the outside. PPID, age and socket ownership
are all worthless as evidence here. What *can* be trusted is the state of
the slot it is attached to.

`pool.CheckPoison` recognizes this as its own reason,
`PoisonedByOrphanedResidue`, when condition 1 below holds together with
**either** form of evidence in condition 2:

1. Every live PID matching the UDID is independently verified
   (`pool.isReclaimableResidue`) to belong to one of exactly two disposable
   classes. One PID outside them falls the whole set back to ordinary
   `PoisonedByLiveConsumers` — never reclaimed.

   **(a) `procs.IsIdbCompanionFor`** — an `idb_companion` binary (not merely
   a process that mentions the UDID somewhere) pinned to this exact UDID
   via its own `--udid` flag (not merely a substring match against the
   command line as a whole — the `--grpc-domain-sock` path also embeds the
   UDID, which is exactly why a bare substring isn't enough corroboration
   on its own; `idb_companion`'s other invocation shape, `--headless
   1 --boot <udid>` with no `--udid` flag at all, is deliberately never
   matched either — it is not the disposable, respawnable infrastructure
   this whole mechanism is scoped to).

   **(b) `procs.IsOrphanedSimctlLogStreamFor`** — an *orphaned* (`ppid 1`)
   `simctl spawn <udid> log stream …`: MAV's read-only log tail, which the
   session that started it leaves behind when it dies. Matched by an exact
   argv shape — `argv[0]` basename `simctl`, then literally `spawn`, the
   UDID, `log`, `stream` — so `simctl spawn <udid> /bin/sh`, a flag between
   `spawn` and the UDID, or any other subcommand never matches. `simctl
   spawn` can run arbitrary code inside the simulator; only this one
   read-only invocation is in scope.

   Class (b) additionally requires `ppid == 1` — a condition class (a)
   deliberately does not use, because every companion is reparented to
   `launchd` within seconds whether it is healthy or not (see below). A
   `simctl spawn` is an ordinary child of whoever ran it, so a live MAV
   session's log tail — or a human's `xcrun simctl spawn <udid> log stream`
   in their own shell — has a live parent and is never touched. It is
   *additional* evidence, never a substitute for condition 2.

   Class (b) exists because a dead MAV session leaves **two** orphans on a
   slot, not one: the companion and its log tail, side by side at the same
   age. Recognising only the companion left exactly those slots permanently
   poisoned — 1 of 8 on the machine this was measured on — since the rule
   above needs the *whole* set to be residue.
2. There is independent evidence that nothing can be *using* those
   companions. Two forms count, each conclusive on its own
   (`pool.ResidueEvidence`):

   **(a) `ResidueTargetNotRunning`** — the device the companion is pinned
   to is independently confirmed not currently running. Confirmed by an
   **allowlist**, to be genuinely `Shutdown` — never a denylist
   (`!= "Booted"`): `"Booting"`, `"Shutting Down"`, `"Creating"`, an
   unrecognized future state, or `""` (what a JSON response omitting the
   field parses as) are all *not* proof of idleness. `"Booting"` in
   particular names a device whose `launchd_sim` is already up and whose
   boot is actively underway — reachable in production via a lease-renewal
   race. The other conclusive case is the device no longer existing in the
   device set **at all** (the deleted-nine-days-ago case) — but only when
   the listing itself is non-empty: a successful `simctl` call that reports
   **zero** devices (a degraded or mid-restart CoreSimulator can do this
   even though every device, the user's own included, still genuinely
   exists) is read the same as an outright listing failure, never as proof
   of deletion.

   **(b) `ResidueSlotLongIdle`** — the device IS running, but the slot it
   belongs to is provably unheld and has not been touched for at least
   `pool.ResidueIdleGrace` (30 minutes). This is the case a *warm* pool
   actually hits, and the one (a) structurally cannot cover: simpool's
   whole purpose is keeping slot devices `Booted` between consumers, so
   "confirmed not running" is never true for a healthy pool slot. Before
   this existed, an orphaned companion on a warm slot poisoned it
   permanently — reported by `doctor`, skipped by `reap`, and rejected by
   `--disown-poisoned` alike; measured in production as *seven of seven*
   slots wedged for over a day with no path out.

   "Provably unheld" is not an assumption. Every caller that can act on a
   poison verdict (`take`, `claimSlotForLease`, `reapSlot`) holds the
   slot's own flock across the call **and** has already established there
   is no live lease on it — the documented precondition of
   `AttemptRecovery`. No `with`, `acquire` or `lease` consumer can be
   holding a slot in that state. The 30-minute grace covers the one
   consumer that legitimately does not hold the flock and may have let its
   lease lapse: a MAV hot loop mid-session, quiet inside a long `mav run`
   build. `Meta.LastUsed` advances on every single hot-loop call, so a slot
   untouched for half an hour is a session that has stopped renewing
   anything simpool can see. A zero `LastUsed` is an *inability to check*,
   never "infinitely idle" — such a slot stays quarantined.

   A companion whose device is transitional or whose listing is unreadable,
   on a slot used within the grace, is left exactly where
   `PoisonedByLiveConsumers` leaves it — untouched.
3. The device's identity as **this exact slot's own** — not just *some*
   device the stale `meta.json` UDID happens to still name — is
   independently confirmed the same way every other destructive action in
   this codebase is (`pool.deviceBelongsToSlot`, see below): by exact name
   match derived from the slot's own directory, never trusted from
   `meta.json` alone. This is the guard that stops a companion pinned to
   one of a developer's own, entirely unrelated (not even pool-prefixed)
   simulators — Shutdown *or running*, but not this slot's — from ever
   being killed on the strength of a stale UDID. It is what carries the
   safety of evidence (b), where the device's own state proves nothing.

Recovery (`pool.AttemptRecovery`) re-runs the whole determination from
scratch immediately before acting — including a fresh read of the **live
consumer set**, not merely a re-check of the PIDs it was handed: the thing
most worth catching in the window between `CheckPoison` and the kill is not
a companion that changed identity but a *non-companion* that appeared, the
`idb` client process of a hot-loop call that just arrived. Any difference
at all from the recorded set refuses the whole attempt. It then kills exactly the
verified companion PIDs — individually, never as a process group
`idb_companion` didn't ask simpool to create, and every PID in the set gets
a kill attempt regardless of whether an earlier one reported an error — and
re-verifies each is actually dead before declaring success; a signal that
doesn't stick leaves the slot quarantined exactly like an unverifiable
`ConsumerPGID` recovery does. The device itself is never touched, under
either form of evidence: under (a) there is nothing left to shut down,
under (b) the device is a warm slot's own simulator that the next consumer
wants exactly as it is. No `meta.json` field ever records a
companion's pid in the first place (`idb` spawns it completely outside
simpool's own bookkeeping), so nothing needs clearing there either.

This is deliberately **mode-independent** — unlike the `ConsumerPGID`
branch, it applies to `lease`/`acquire` slots exactly as much as `with`
ones, because companion residue has nothing to do with which subcommand
held the slot, only with what `idb` itself left behind. It runs
automatically wherever `AttemptRecovery` already runs (every acquisition —
`with`, `acquire`, `lease` — and `simpool reap`) **only when condition 3
above (device identity) can be positively confirmed** — i.e. whenever the
device still exists, whether Shutdown or Booted. The deleted-device case
can *never* satisfy that guard automatically (there is no device left to
name-check by construction), so — unlike an earlier version of this feature
— it is not treated as "provably safe" and left ungated; it is deliberately
made unreachable by the automatic path and routed to the same explicit,
operator-opt-in `--disown-poisoned` escape hatch described below, which
DOES kill the already narrowly-verified companion (unlike its
`ConsumerPGID` role, which never signals anything — see that section for
why the two differ).

`--disown-poisoned` accepts **only** evidence (a). It skips the
device-identity guard on purpose, which leaves the device's own
confirmed-not-running state as the last thing keeping it off a simulator a
stale `meta.json` merely names — so a companion attached to a *running*
device is out of its reach entirely (`pool.Poison.ResidueDisownable`).
That case needs no escape hatch anyway: it is exactly what the automatic
path now handles, with the identity guard intact.

**Every shutdown or delete validates device identity from the slot's own
directory, never from `meta.json`.** `pool.deviceBelongsToSlot` computes
the *expected* device name from `(root, groupName, n)` — the slot's actual
directory location, the one thing that can't be corrupted independently of
where the file sits on disk — and only ever shuts down or deletes a UDID
once the real device's name in the default set matches that computed name
exactly. `meta.json`'s own `Device`/`OSVersion` fields are deliberately
never consulted for this: they live in the same file whose `UDID` is what's
being validated, so comparing meta against meta detects only an
*incoherent* corruption (fields that don't even agree with each other),
never a *coherent* one — a `meta.json` that consistently, believably
claims to be some other slot's, or another user's own, live simulator.
Deriving the expected name from the directory instead means a slot's
identity is never asked to be its own witness.

**`simpool reap --disown-poisoned`** is the deliberate, explicit-only way
out of a poisoned slot that can *never* self-resolve: `meta.ConsumerPGID`
tests "alive" forever because either its pid has been recycled by an
unrelated process that happens to share the same number, or the process
group belongs to a different user outright (`kill(-pgid, 0)` returns
`EPERM`). `VerifyConsumerIdentity`'s start-time fingerprint can't clear
either case — a bare pgid match was never trusted for exactly this reason
— so without an operator's override, `DefaultMaxSlotsPerGroup = 3` means
losing a slot like this is losing a third of the pool, permanently.

A `--force`-style flag that just sends `SIGKILL` despite the failed
identity check was considered and rejected — deliberately, not for lack of
trying:

- It cannot even work for one of the two motivating cases. `EPERM` means
  the kernel itself refuses to let simpool signal that process group; a
  kill-based override would fail on precisely the scenario that most needs
  one.
- For the recycled-pid case, it would reintroduce the exact failure mode
  `VerifyConsumerIdentity` exists to rule out — a bare numeric pgid match
  is never sufficient evidence of identity — just with a human's finger on
  the trigger instead of `AttemptRecovery`'s automatic one.

For the `ConsumerPGID` case, `--disown-poisoned` never signals anything. It
only **forgets**: it clears this slot's recorded fingerprint and, once
`deviceBelongsToSlot` confirms the device really is this slot's own, shuts
it down and deletes it outright so the next acquisition provisions a
genuinely fresh simulator rather than risking two consumers sharing one
whatever-it-is is still poking at. If that something is in fact still
running, it keeps running — it's simply no longer simpool's problem, and no
longer standing between the slot and reuse. Scoped exactly like
`AttemptRecovery`'s own kill gate (`meta.Mode == "with"` and
`poison.Reason == PoisonedByConsumerPGID` only): a live lease/`acquire`
consumer (`PoisonedByLiveConsumers`) is the healthy case and must never have
its device pulled out from under it, and a liveness check that merely
failed to run (`PoisonedByCheckFailure`) proves nothing is actually wrong,
so disowning on the strength of it would be reckless, not an escape hatch.

**`--disown-poisoned` also covers `PoisonedByOrphanedResidue`, and there
it DOES kill** — deliberately the opposite contract from the `ConsumerPGID`
branch above. That asymmetry is intentional, not an inconsistency: the
`ConsumerPGID` case's two motivating scenarios (a recycled pid, or an
`EPERM`-protected process belonging to another user) both mean simpool
genuinely cannot prove the thing behind the pgid is safe to touch, so
forgetting without signaling is the only honest option. Neither applies to
an orphaned companion — `poison.ResiduePIDs` is already positively,
narrowly verified (`procs.IsIdbCompanionFor`'s exact binary-plus-flag match,
re-verified again immediately before the kill) to be `idb_companion`
daemons, ordinary killable processes, not an identity puzzle. What's
missing for the deleted-device case is never the companion's own identity —
only proof that its target device belongs to *this* slot, which by
construction cannot exist once the device is gone. And unlike a `with`
process group simpool can simply stop tracking, forgetting an orphaned
companion without killing it would accomplish nothing: `idb_companion`
never self-terminates when its target goes offline, so it would keep
consuming resources and keep re-poisoning this slot on every subsequent
`CheckPoison` call, forever. `--disown-poisoned` here re-verifies the
device is still confirmed offline (exactly like `AttemptRecovery`'s own
automatic path — see above; the identity-unverified device can still come
back up, or `meta.UDID` can point at a different, currently-Booted device
entirely, in the window between `CheckPoison` and this call) and that each
pid is still a genuine companion, kills all of them (every pid gets an
attempt regardless of an earlier one's error), verifies each is actually
dead, and only then forgets the slot's stale `meta.json` UDID — no device
is ever shut down or deleted, since a deleted device has nothing left to
touch and a Shutdown-but-unverified one was never proven to be this slot's
to act on.

Respects `--dry-run` for both branches (reports what it would do — forget,
or forget-and-kill — without touching anything).

### Orphaned simulator userlands

A simulator is not a VM. Everything "inside" it — SpringBoard, backboardd,
configd_sim, the app under test, ~25 processes per booted device — is an
ordinary host process, parented to a per-device `launchd_sim`.

Shutting a device down cleanly tears that tree down with it. Losing the
parent first does not: if CoreSimulator crashes, something force-kills
`launchd_sim`, or a delete races a boot, every process in the tree is
reparented to launchd and keeps running with no device behind it. Nothing
on the machine ever collects them — not CoreSimulator, not Xcode, not a
reboot-free cleanup of any kind.

Measured on the workstation that prompted this: **452 such processes
across 19 deleted devices, the oldest 18 days old**. 1774 host processes in
total, 15.3 GB of swap in use, free memory at 19%, and the machine paging
itself to a standstill — while `simctl list devices` showed four booted
simulators and looked entirely healthy. Every one of the 19
devices was already gone.

Every `simpool reap` now reports these, and `simpool doctor` warns about
them, without being asked for either — this accumulated unnoticed for 18
days precisely because nothing ever mentioned it. Killing still requires
`--purge-orphan-runtimes`.

What makes killing them safe is narrow and worth stating exactly:

- A process is a candidate only if it is executing from inside a runtime's
  `RuntimeRoot`. That excludes host-side CoreSimulator infrastructure
  (`SimRenderServer`, `CoreSimulatorBridge`, `simdiskimaged`), and it
  excludes the dangerous false positive: an ordinary process that merely
  *mentions* a UDID — `simctl spawn <udid> log stream`, a mav run, a shell
  whose title carries the path — which is someone's live work.
- Its device identity comes from `XPC_SIMULATOR_LAUNCHD_NAME`, the tag
  CoreSimulator itself stamps on every process it starts inside a device.
  The command line cannot supply this: every device on one iOS version
  executes byte-identical paths, so path matching cannot tell one device's
  backboardd from another's.
- It is swept only if that UDID is **absent** from a device listing that
  both succeeded and returned other devices. An empty listing is not proof
  that everything was deleted, it is proof the listing could not be
  trusted — the same rule the poison checks apply. A live device is by
  definition present in a listing that just worked, so its userland can
  never be reached.

Reading that identity needs care that is easy to get wrong: on Darwin `-E`
and `-A` do not compose. A bulk `ps -Aewwo` silently drops the environment
and prints argv alone — measured here, it reported the device tag for 1
process out of 804, while querying the same pids explicitly reported it for
40 of 40. So the scan runs in two passes: one full listing to find
candidates by path, then one batched `ps -E -p <list>` over just those pids.
A scan built on the bulk form finds nothing and calls a machine full of
orphans clean, which is the failure mode that hides rather than shouts;
`TestSimRuntimeProcesses_Live` exists to catch exactly that, because no
amount of mocked `ps` output can.

Nothing runs `reap` on its own, and shutting down a slot as it is handed back
never deletes anything, so with nothing scheduled the only disk cleanup that
ever happens is whatever someone types by hand. That is the other half of how 452 orphans
reached 18 days old, and of how seven pool simulators were later found still
booted with no holder, four of them idle for 25 to 46 hours, with 24 GB of
swap in use.

Schedule it with `brew services start simpool` — see Build, at the top,
where anyone installing simpool will actually read it.

`launchd_sim` is handled from its command line alone (it names the device's
data directory, and its argv[0] is a bare name outside any RuntimeRoot), so
the tree's leader is never missed even if the second pass fails. Within a
device, pids are signalled in ascending order: `launchd_sim` necessarily
holds a lower pid than anything it started, and it is the only member still
able to spawn more.

### Ghost slots and unused runtimes

A simulator runtime disk image is 7.8-8.4GB and is also mounted as its own
APFS volume. Nothing removes one when the Xcode that wanted it is replaced.
On the machine this was written for the disk reached 98% with iOS 26.3.1,
27.0 and 27.1 installed (22.7GB) while the only Xcode left shipped the 27.1
simulator SDK. Four pool groups were still pinned to 27.0, and the `--warm`
floor kept one of their slots booted, so 27.0 looked in use.

simpool never deletes a runtime. Which OS versions a machine keeps is its
owner's decision. What simpool does:

- **`reap` prunes ghost slots, on by default (`--prune-ghosts`).** A ghost
  slot is one `status` shows as `missing` for good: its simulator no longer
  exists, or is unavailable, or no installed runtime provides its group's OS
  any more. Its slot directory is removed. Its simulator is deleted too, but
  only when it still exists, is unavailable, and carries that slot's own pool
  name. Slots that are held, leased or quarantined are skipped. Nothing is
  pruned if the device or runtime listing failed or came back empty, because
  an empty listing looks the same as a failed one and would make every slot
  look like a ghost.
- **`reap --warm` stops warming groups idle past `--stale-after`** (default
  14 days). A warm slot is a running simulator nobody asked for. It would also
  keep its runtime looking needed forever.
- **`doctor` reports unused runtimes, for information only.** Each line gives
  the runtime's size and the command that removes it, `xcrun simctl runtime
  delete <identifier>`. A runtime counts as needed if any of these is true:
  - a device on it is running (pool-owned or not)
  - a pool slot asking for it is held or leased
  - an installed Xcode ships its simulator SDK (`/Applications/Xcode*.app`,
    `xcode-select -p` and `DEVELOPER_DIR`, read from each SDK's
    `SDKSettings.json`)
  - a pool group asking for it was used within 14 days

  If no Xcode simulator SDK can be found, or the device listing comes back
  empty, doctor says so and lists nothing.

Only disk-image runtimes appear in `xcrun simctl runtime list` and can be
deleted this way. A runtime bundled inside an Xcode.app goes away with that
Xcode.

## Dependencies and licenses

simpool was stdlib-only until slim slots landed. It now has exactly one
Go dependency:

| | |
|---|---|
| **[simslim](https://github.com/MobAI-App/simslim)** v0.18.0 | MIT, © 2026 Interlap |
| Used for | reading and writing a simulator's launchd disable overrides ([slim slots](#slim-slots-why-the-cap-is-6-and-not-3)), and measuring and deleting a simulator's regenerable on-disk data ([`reap --scrub`](#recycling)) |
| Why not reimplement it | the daemon allowlist is ~170 launchd labels grouped into categories with their own downsides, kept current against new iOS runtimes by people who do that full time. Vendoring a stale copy of that list would be worse than depending on a maintained one |

Two consequences worth stating plainly, because neither is reversible by
someone who just installs the binary:

- **The minimum Go version is now 1.26**, which is simslim's own minimum,
  up from 1.25. The release workflow pins the same version.
- **A released simpool binary statically links simslim**, so it carries
  simslim's copyright notice and MIT license text with it. That is what
  [`NOTICE`](NOTICE) is for, and the MIT license requires it to travel
  with any copy — a GitHub release download, a Homebrew install, or your
  own build. Keep it alongside anything you redistribute.

There is still no runtime dependency: simpool remains a single binary
that shells out to `xcrun simctl` and nothing else. The `simslim` CLI
does not need to be installed for any of this to work, though it is
useful by hand (`simslim measure`, `simslim profiles`, `simslim status`)
and the docs above point at it for that.

simpool itself is MIT ([`LICENSE`](LICENSE)), which is also what makes
bundling simslim straightforward: same license, same obligations, one
`NOTICE` carrying both attributions.

## Testing

Two layers:

```
go test ./...
```

Fast, no simulators. `internal/simctl/simctltest` is a fake `xcrun simctl`
for the error paths: `simctltest.Install(t)` keeps simulators in a JSON file,
logs every call, and `FailOn("create", simctltest.Failure{Message: "..."})`
makes a command fail on purpose (`Skip` lets the first calls through, `Times`
bounds the failures). This is where the load-bearing correctness proofs
live — each spawns **real, separate OS processes** (the standard Go
re-exec trick, `internal/pool/lock_test.go` and `slot_test.go`) because a
single-process test cannot demonstrate flock exclusivity or "the kernel
releases the lock on SIGKILL with no cleanup step":

- `TestFlockTwoRealProcesses` — two processes race for one lock file; the
  loser gets `ErrBusy`; SIGKILLing the winner frees the lock immediately
  for a third process, with zero code of ours running to make that happen.
- `TestAcquireSlotsTwoRealProcesses` — two processes racing the actual
  slot-allocation logic land on two different slot numbers, both held
  simultaneously; killing one frees only that one.
- `TestAcquireSlots_RefusesCapacityAboveMax` / `_SkipsSlotWithLivePGIDEvenWithoutUDIDInArgv`
  — `--max` is a real cap, not a suggestion, and a slot poisoned by a live
  orphan with an unverifiable identity (no fingerprint recorded) is skipped
  rather than handed to a second consumer.
- `TestAcquireSlots_RecoversVerifiedOrphanInstead` /
  `_RecoversPoisonedSlotExactlyOnce` — the positive case: a poisoned slot
  whose recorded fingerprint matches its still-alive process-group leader
  is reclaimed instead of quarantined, and two processes racing a single
  such slot resolve to exactly one winner (never both, never neither).
- `internal/pool/poison_test.go` covers `AttemptRecovery`/
  `VerifyConsumerIdentity` directly against real processes: a verified
  orphan is killed and the slot reclaimed; a deliberately wrong recorded
  start time (standing in for a recycled pid) is never killed; a missing
  fingerprint is never killed; a live process referencing a UDID on its
  own command line is never a kill candidate in any mode; a failed
  liveness check is never a kill candidate either; and — the deliberate
  scope limit — a process-group leader that has already exited while a
  descendant of it survives under the same pgid is left quarantined
  rather than trusted on bare pgid membership alone. The same file also
  covers `PoisonedByOrphanedResidue` end to end, entirely against
  synthetic (compiled, never-booted) `idb_companion` processes and faked
  `simctl.ListDevices`/`simctl.Find` seams — no real simulator involved: a
  companion on a genuinely Booted device is left alone; one on any
  transitional or unrecognized state (`Booting`, `Shutting Down`,
  `Creating`, `Unknown`, `""`) is likewise left alone — the allowlist
  regression test, since a denylist (`!= "Booted"`) used to treat all of
  these as reclaimable; one on a Shutdown device **and independently
  confirmed by name to belong to this exact slot** is reclaimed
  automatically, regardless of `meta.Mode` (`lease`/`acquire`/`with`/unset);
  one on a Shutdown device whose identity as this slot's own could NOT be
  confirmed (not found under this UDID, or found but named for a
  completely different, non-pool-prefixed device — the identity-guard
  regression test) is left alone by the automatic path but reclaimed via
  the `--disown-poisoned` escape hatch; one pinned to a UDID absent from a
  **populated** device listing (the actual production incident — a
  companion outliving its simulator's deletion by nine days) is likewise
  automatic-path-refused (no device left to confirm ownership of) but
  `--disown-poisoned`-reclaimable; one pinned to a UDID absent from a
  **successful-but-EMPTY** listing is never treated as deleted at all — the
  finding #2 regression test, since an empty listing can mean a degraded
  CoreSimulator rather than proof of anything; a single PID outside the
  residue classes sharing the UDID — alone, or mixed in alongside a real
  companion — is never reclaimed even though the device is Shutdown; an unreadable device
  state is read as "still poisoned", never as "confirmed offline"; the
  device-offline and per-PID companion-identity conditions are re-verified
  immediately before the kill, not trusted from an earlier determination;
  and every PID in a multi-PID set gets a kill attempt even when an earlier
  one reports an error, proven with 3 real companion processes and a
  `residueKill` seam that reports a fake `EPERM` for the first while
  actually killing all three. `disownOrphanedResidue` (the
  `--disown-poisoned` path) gets the identical set of guard tests as its
  `reclaimOrphanedResidue` twin, not just the identity-confirmed
  end-to-end cases above: `TestDisownOrphanedCompanions_ReVerifiesDeviceStateBeforeKilling`
  proves it refuses when the device is confirmed `Booted` at the moment of
  the call (a hand-built `Poison` standing in for `CheckPoison`'s earlier
  determination — this was a real gap: a seventh review reproduced disown
  succeeding against a device it had just re-verified as `Booted`),
  `_StillWorksForTheDeletedDeviceCase` proves that fix doesn't regress the
  flagship deleted-device scenario, `_ReVerifiesCompanionIdentityBeforeKilling`
  and `_ReportsErrorWhenKillDoesNotStick` mirror the reclaim side's own
  per-PID and post-kill guards, and
  `_AttemptsEveryPIDEvenIfAnEarlierOneErrors` mirrors the no-early-return
  kill loop. `TestCompanionDeviceOffline_ErrCheckIsLoadBearingEvenWithAPopulatedList`
  covers `residueDeviceOffline`'s `err != nil` guard specifically: the
  real `simctl.ListDevices` always returns a nil device list on its own
  error path, so a test built on that realistic shape can't tell the
  err-check apart from the (also-triggered) empty-listing check — this one
  instead feeds a seam that returns a *populated*, Shutdown-naming device
  list alongside an error, the one shape that actually isolates it (the
  renamed `TestCheckPoison_CompanionDeviceListingFails_NeverReclaimed`, its
  former name notwithstanding, only ever proved the latter). Every one of
  these guards — the allowlist, the empty-listing distinction, the identity
  guard, every re-verify check on both the reclaim and disown paths, the
  no-early-return kill loops, and the `residueDeviceOffline` err-check —
  was ablation-verified: reverting the corresponding line of `poison.go`
  individually turns the matching test red.
- `internal/pool/poison_logstream_test.go` covers the second residue class,
  the orphaned `simctl spawn <udid> log stream`, against real double-forked
  ppid-1 processes — the shape that left one production slot unreclaimable
  by every path the companion work added. A companion **plus** its orphaned
  log tail on a warm, long-idle, identity-confirmed slot is reclaimed as one
  set in every `meta.Mode`; the log tail alone is too. The refusals are what
  the class is scoped by: the byte-identical argv with a **live parent** is
  never touched (a live MAV session's log tail, or a human watching logs),
  nor is one on a slot used within `ResidueIdleGrace`, nor one whose device
  cannot be confirmed by name to be this slot's own. All ablation-verified:
  dropping `IsOrphanedSimctlLogStreamFor` from `isReclaimableResidue` turns
  the reclaim tests red with `PoisonedByLiveConsumers`, exactly what the
  real binary reported against the real pids.
- `internal/procs/logstream_test.go` covers
  `IsOrphanedSimctlLogStreamFor`/`ParentPID` directly, likewise on real
  orphaned processes: the exact argv matches, a different UDID does not, a
  live-parented one does not, and neither does `simctl spawn <udid>
  /bin/sh`, a flag between `spawn` and the UDID, a different subcommand, or
  a UDID appearing anywhere in argv other than as the spawn target.
- `internal/procs/procs_test.go` proves `ProcessStartTime` produces the
  *same* string for the same instant regardless of the calling process's
  ambient `TZ`/`LC_ALL`/`LANG` (`TestProcessStartTime_StableAcrossAmbientLocaleAndTZ`)
  — the regression test for the critical finding an earlier, reverted
  version of this feature got wrong: fingerprinting via a rendering that
  is sensitive to the invoking process's environment, so the exact same
  instant could produce two different strings depending on what happened
  to be set elsewhere. It also proves `PGIDAlive` treats any signal-check
  failure other than "genuinely gone" (`ESRCH`) as still-alive — most
  notably `EPERM` — never as "confirmed free", and that `MatchingPIDs`/
  `LiveConsumers` propagate a `pgrep` execution failure as an error rather
  than silently reading it as "no live consumer". Also, real child
  processes spawned to prove `LiveConsumers` tells the simulator's own
  runtime (`launchd_sim` and everything under it) apart from a genuine
  external orphan, and that `IsSimpoolHolder` only trusts a lock "holder"
  `lsof` reports if its command line actually looks like
  `simpool <subcommand>`. `TestIsIdbCompanionFor` proves the same
  corroboration discipline for `idb_companion`: a real compiled binary
  named `idb_companion` with `--udid <udid>` matches, the identical binary
  with a *different* `--udid` value does not, and a process that merely
  mentions the udid somewhere in its argv without being `idb_companion`
  itself does not either.
  `TestIsIdbCompanionFor_RejectsSubstringMatch` is the ablation-confirmed
  regression test for a reviewer finding that a prior version of this test
  suite stayed entirely green even after the exact `--udid` flag scan was
  replaced with a bare `strings.Contains(cl, udid)` — every existing
  negative case above turned out to be carried by the binary-name check
  alone. It spawns a real companion whose `--udid` value is `udid+"-extra"`
  (a genuine superstring of `udid`, appearing twice in argv exactly like a
  real companion's own UDID does) and proves the shorter `udid` does NOT
  match — only an exact comparison against `--udid`'s own value may.
  `TestIsIdbCompanionFor_HeadlessBootFormNeverMatches` proves
  `idb_companion`'s other documented invocation shape (`--headless VALUE`,
  spawned as `--headless 1 --boot <udid>` with no `--udid` flag at all —
  ties the simulator's own boot lifecycle to the companion's, so it is not
  the disposable, respawnable infrastructure this whole mechanism is scoped
  to) stays deliberately, provably unmatched.
- `internal/cli`'s `reap_test.go` covers the dead-slot-directory path
  (`--purge`'s deletion of an abandoned, never-provisioned slot) purely
  against the filesystem — no simulators needed since that path never
  touches `simctl` — plus `TestReapSlot_RecoversVerifiedOrphanEvenWithoutUDIDInArgv`
  (reap now reclaims, not just detects), `_SkipsOrphanWithUnverifiableIdentity`,
  and `TestReapSlot_RecoveryNeverFallsThroughToSamePassPurge` — the
  regression test for a real bug this feature had before it shipped: a
  successful recovery must return immediately, not fall through to the
  same pass's idle/cold/`--purge` accounting. `AttemptRecovery`'s
  `simctl.Shutdown` call is measured **synchronous** — it blocks until the
  device's own reported state is genuinely "Shutdown" (5-7.5s wall time
  observed), not an async call that returns before the device is really
  down — but CoreSimulator's own teardown of the device's underlying
  process tree can still be settling for a beat after that state flip;
  falling through risked `--purge` deleting a simulator before its process
  tree finished tearing down, which orphans hundreds of runtime processes
  (see `cleanupPool` below). It also covers the companion path's routing
  and messaging specifically (not `pool`'s own guard correctness, already
  proven exhaustively in `poison_test.go`): against a real spawned
  companion pinned to a synthetic UDID (the real, read-only
  `xcrun simctl list devices -j` — never creates/boots/shuts down/deletes
  anything — genuinely does not contain it, landing every case in the
  "identity unverified" branch), ordinary `reap` reports `SKIP` and never
  touches the process; `--dry-run` previews what `--disown-poisoned` would
  do without touching anything; and `--disown-poisoned` itself reports
  `DISOWN`, actually kills the companion, and forgets the stale UDID —
  asserted against wording unique to the companion-specific message
  templates (not `poison.String()`'s own shared text, which mentions
  `idb_companion` regardless of which branch renders it), so an ablation
  that silently re-routes companions through the generic `ConsumerPGID`
  messaging (which would falsely claim the process was "left running
  untouched") turns the corresponding test red.
- `doctor_test.go`'s `TestRunDoctor_FlagsOrphanedCompanionAsNeverAutoReclaimed`
  is the regression test for `doctor` giving structurally false advice on an
  identity-unverified orphaned companion: the original fix gave `reap`
  reason-specific messages but left `doctor` on one generic "will be
  reclaimed automatically ... if its identity can still be verified" line
  for every poison reason — false for `PoisonedByOrphanedResidue` once
  `pool.ResidueDeviceVerified` can't confirm the device, since
  `deviceBelongsToSlot` can only ever succeed against a device that still
  exists, making automatic recovery permanently unreachable for that slot,
  not merely unlucky this run. `doctor` now branches on the poison reason
  exactly like `reap` already did, pointing at `--disown-poisoned` when
  that's genuinely the only remedy. The test is pinned to the
  branch-specific wording ("will NEVER be reclaimed automatically"), not to
  `poison.String()`'s shared text — a previous round of this exact feature
  produced a false negative from asserting on text every branch happens to
  share.
- `internal/pool/lease_test.go` covers `lease`'s own contract — sticky by
  key, two keys never share a slot, an expired lease is reusable, `--max`
  is a real cap and fails immediately (no polling) — and, symmetrically,
  that `with`/`acquire` refuse a leased slot and `lease` refuses a
  flock-held one. `TestAcquireLease_ConcurrentDifferentKeysNeverCollide`
  races several goroutines' `AcquireLease` calls with distinct keys
  against one group and asserts no two land on the same slot; real
  concurrency, not a simulation, since BSD `flock()` (what the shared
  allocation lock is built on) is scoped to the open file description, so
  goroutines racing in one process exercise the same kernel exclusion
  separate `simpool` processes would. `TestAcquireLease_RecoversVerifiedOrphanLeftByWith`
  proves recovery is cross-mode: whichever command next touches a slot a
  `with` session left poisoned can reclaim it, not just `with`/`acquire`'s
  own path. `internal/cli/reap_test.go` and `doctor_test.go` cover the
  CLI-facing half: reap skips an actively leased slot and cleans up an
  expired one, and doctor flags the one invariant that must never hold —
  a slot with both a busy flock and a live lease at once.
- `ReadLease`'s own tests (`internal/pool/lease_test.go`) prove the
  three-way read it returns: no `lease.json` at all is genuinely free
  (`nil` error), a valid one parses normally, and one that exists but
  can't be read or parsed (simulated with a directory sitting where the
  file should be, and with truncated JSON) is reported as an *error* —
  never silently as "no lease". `TestAcquireSlots_SkipsSlotWithUnreadableLease`
  / `TestAcquireLease_SkipsSlotWithUnreadableLease` prove that error
  propagates all the way to both handout paths (a slot with an unreadable
  lease is skipped, not treated as free), and `TestReapSlot_UnreadableLeaseIsTreatedAsBusy`
  / `TestRunDoctor_FlagsUnreadableLease` cover reap and doctor doing the
  same. `TestReleaseLease_UnreadableSlotDoesNotBlockOthers` proves a read
  failure on one unrelated slot never stops a different, readable lease
  from being released.
- `internal/pool/poison_test.go`'s `DisownPoisonedSlot` tests cover
  `--disown-poisoned`: a with-mode slot with an unverifiable fingerprint is
  forgotten (meta cleared) *without* ever signaling the process behind it
  (`TestDisownPoisonedSlot_ForgetsFingerprintWithoutKilling`), and it's
  refused outright — `ErrNotDisownable`, meta untouched — for a live
  lease/`acquire` consumer, a failed liveness check, or any non-`with`
  mode, mirroring `AttemptRecovery`'s own gates exactly.
  `internal/cli/reap_test.go`'s `TestReapSlot_DisownPoisoned*` tests cover
  the CLI end to end: an unverifiable orphan is reclaimed without being
  killed, `--dry-run` never mutates anything, and a live lease consumer is
  never touched even when `--disown-poisoned` is explicitly requested.

```
SIMPOOL_RUN_INTEGRATION=1 go test ./internal/cli/... -run Integration -v
```

Slow (~15-20s), creates and boots one real simulator at a time under an
isolated `SIMPOOL_HOME` (never touches `~/Library/Developer/SimPool`), and
tears every simulator and stray process down in `t.Cleanup` regardless of
pass/fail. **Run at most one at a time** — booting a simulator is real
RAM/CPU/disk cost on the host, and deleting one whose process tree hasn't
finished tearing down after `shutdown` can orphan dozens of runtime
processes (`AccessibilityUIServer`, `healthd`, ...) with nothing left to
reap them; `cleanupPool` polls for an actual "Shutdown" state before ever
calling `delete`, specifically because this was reproduced on the machine
these tests were last validated on.

- `TestIntegration_WithHappyPathAndOrphanSweep` — the full `with` pipeline
  against a real booted device (env contract, run dir, device state, and
  that the booted device's name satisfies `pool.IsPoolName` — the whole
  point of the default-device-set migration is that none of this needs a
  `--set`), plus proof that a grandchild the command backgrounds and
  forgets about does not survive `with` exiting.
- `TestIntegration_ReapRecoversVerifiedOrphanAfterSimpoolIsKilled` —
  reproduces the one accepted failure window from §4 (SIGKILL to `simpool`
  itself, not its group) and proves `reap` verifies the still-live
  consumer's identity against its recorded fingerprint and recovers it:
  kills the process, shuts down the simulator.

## What's out of scope here

This repo implements the CLI (`with`, `acquire`, `status`, `reap`,
`doctor`) and the Bazel integration (`simpool_ios_test_runner`, under
`bazel/`, consumed via `git_override`). Not included, per the design doc's
own scoping (§9's B1/M1-3/R1-2, separate workstreams):

- The MAV-side fixes (§7c) — global run pointer, atomic/adelanted lock,
  per-run comparison, signal handling, `SaveConfig` atomicity. None of
  these couple to simpool; they make MAV correct under concurrency on
  their own.
- App-repo changes (§7d) — removing hardcoded `simulator_udid`, dead
  scripts, `ios_test_runner` → `simpool_ios_test_runner` migration,
  `/tmp` path fixes, `+no-cache` bundling — done per-repo as each one
  adopts the Bazel integration above.
