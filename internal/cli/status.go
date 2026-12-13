package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bitomule/simpool/internal/pool"
	"github.com/bitomule/simpool/internal/procs"
	"github.com/bitomule/simpool/internal/simctl"
)

// RunStatus implements `simpool status`: lists every slot, whether it is
// free or busy, who (best-effort) holds it, and whether its simulator is
// booted or cold.
func RunStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}

	root, err := pool.Root()
	if err != nil {
		fmt.Fprintln(stderr, "simpool status:", err)
		return 1
	}

	groups, err := pool.ListGroupDirs(root)
	if err != nil {
		fmt.Fprintln(stderr, "simpool status:", err)
		return 1
	}
	if len(groups) == 0 {
		fmt.Fprintln(stdout, "pool is empty:", root)
		return 0
	}

	sweepOwnerless(root, stderr)

	tw := tabwriter.NewWriter(stdout, 2, 4, 2, ' ', 0)
	baseline := pool.BaselinePresentation()
	fmt.Fprintln(tw, "GROUP\tSLOT\tAVAILABLE\tCAPABILITIES\tLOCALE\tWHY\tLEASE\tDEVICE STATE\tUDID")
	for _, groupDir := range groups {
		group := filepath.Base(groupDir)
		for _, n := range pool.ListSlotNumbers(groupDir) {
			dir := pool.SlotDir(groupDir, n)
			meta := pool.ReadMeta(dir)

			// The same verdict `simpool lease`/`with`/`acquire` reach, not
			// a second, flock-only opinion of this command's own: a slot
			// this column called "free" used to be refused by all three of
			// them for a reason status never showed, and the refusal then
			// told the caller to come here and look. Keyless ("") — status
			// speaks for no particular lease key — so a slot only its own
			// key can still claim is reported as exactly that, in WHY.
			av := pool.SlotAvailability(dir, "")
			availableCol := av.State.String()
			why := av.Detail()
			if av.State == pool.SlotBusy {
				if holders, _ := procs.LockHolders(pool.LockPath(dir)); len(holders) > 0 {
					var parts []string
					for _, h := range holders {
						parts = append(parts, fmt.Sprintf("pid %d", h))
					}
					why = strings.Join(parts, ", ")
				} else if meta.OwnerPID != 0 {
					why = fmt.Sprintf("pid %d (meta, unverified)", meta.OwnerPID)
				}
			}
			if why == "" {
				why = "-"
			}

			// This slot's language and region, read live off the
			// simulator's own container (see pool.LocaleOnDisk) rather
			// than remembered in meta.json. The defect this column exists
			// for is a consumer changing these under a slot the pool has
			// already handed out, so a remembered value would read
			// correctly right up to the moment it mattered.
			//
			// Marked with a "!" when it differs from the baseline the pool
			// restores slots to, because the raw value is only meaningful
			// to someone who already knows what the pool is supposed to
			// be. A slot got to the App Store in the wrong language once,
			// and it was invisible here until somebody read a published
			// screenshot.
			deviceState := "unprovisioned"
			localeCol := "-"
			if meta.UDID != "" {
				entry, found, err := simctl.Find(meta.UDID)
				if err == nil && found {
					deviceState = entry.State
					if lang, region := pool.LocaleOnDisk(entry.DataPath); lang != "" || region != "" {
						localeCol = lang + "/" + region
						if lang != baseline.Language || region != baseline.Region {
							localeCol += " !"
						}
					}
				} else {
					deviceState = "missing"
				}
			}

			leaseCol := "-"
			if lease, err := pool.ReadLease(dir); err != nil {
				leaseCol = fmt.Sprintf("unreadable: %v", err)
			} else if lease.Key != "" {
				if lease.Alive() {
					leaseCol = fmt.Sprintf("%s (expires in %s)", lease.Key, time.Until(lease.ExpiresAt).Round(time.Second))
				} else {
					leaseCol = fmt.Sprintf("%s (expired)", lease.Key)
				}
			}

			// What this slot was last provisioned with enabled beyond the
			// slim baseline, which is what --need dispatches on. "slim" for
			// the baseline rather than a blank, so a pool where nothing has
			// asked for anything reads as a deliberate state instead of a
			// column nobody filled in.
			capsCol := "slim"
			if len(meta.Capabilities) > 0 {
				capsCol = strings.Join(meta.Capabilities, ",")
			}
			fmt.Fprintf(tw, "%s\tslot-%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", group, n, availableCol, capsCol, localeCol, why, leaseCol, deviceState, meta.UDID)
		}
	}
	tw.Flush()
	return 0
}
