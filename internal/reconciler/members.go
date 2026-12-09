package reconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/store"
)

// raidView is what the reconciler concluded about a pool's RAID in one pass.
type raidView struct {
	members []store.PoolMember
	health  store.HealthStatus
	reasons []string
	online  bool // the RAID serves I/O (possibly degraded or rebuilding)
}

// inRaid reports whether a disk (by handle) is in any array.
func inRaid(raids []dataplane.Array, handle string) bool {
	if handle == "" {
		return false // an empty slot has no member
	}
	for _, rb := range raids {
		for _, b := range rb.Members {
			if b.Name == handle {
				return true
			}
		}
	}
	return false
}

func diskLabel(id string) string {
	if id == "" {
		return "unknown disk"
	}
	return "disk " + id
}

// absentMembers marks the slots of a pool whose array the data plane doesn't list (none of its
// disks is there, typically) whose disk is absent as MISSING: their last states, read from the
// array, no longer hold. A slot whose disk is present keeps its state, as a waiting array shows
// it; failed and empty slots stay as they are. present counts the slots whose disk is there.
func (r *Reconciler) absentMembers(members []store.PoolMember, devs map[string]dataplane.Device) (out []store.PoolMember, present int) {
	out = slices.Clone(members)
	for i, m := range out {
		if m.DiskID == "" {
			continue
		}
		if d, err := r.store.GetDisk(m.DiskID); err == nil && d.Handle != "" {
			if _, ok := devs[d.Handle]; ok {
				present++
				continue
			}
		}
		if m.State == store.MemberStateFailed || m.State == store.MemberStateMissing {
			continue
		}
		out[i] = store.PoolMember{Slot: m.Slot, Array: m.Array, DiskID: m.DiskID, State: store.MemberStateMissing, NeedsReplacement: m.NeedsReplacement}
	}
	return out, present
}

// viewRaid derives a pool's member states and health from the data plane's view of its array.
// The data plane is the source of truth for slot membership; the store supplies which disk a
// now-empty slot held. md resumes an interrupted rebuild itself (after a restart too), so a
// rebuild target that is gone from the array failed: FAILED, and never re-added on its own.
//
// prev are the pool's members in this array (its array k, whose first slot is the pool's slot
// base), in the array's slot order.
func (r *Reconciler) viewRaid(ctx context.Context, prev []store.PoolMember, base, k int, rb *dataplane.Array,
	raids []dataplane.Array, disks []*store.Disk, devs map[string]dataplane.Device) raidView {
	diskByHandle := map[string]*store.Disk{}
	diskByID := map[string]*store.Disk{}
	for _, d := range disks {
		diskByID[d.ID] = d
		if d.Handle != "" {
			diskByHandle[d.Handle] = d
		}
	}
	v := raidView{health: store.HealthStatusOnline}
	state := strings.ToLower(rb.State)
	v.online = state == "online"

	for i, b := range rb.Members {
		m := store.PoolMember{Slot: base + i, Array: k}
		if i < len(prev) {
			m.DiskID = prev[i].DiskID
		}
		switch {
		case b.Name != "" && (b.Configured || rb.Rebuild != nil && rb.Rebuild.Target == b.Name):
			// md's rebuild target is in its slot but not in sync, so not Configured, until the
			// rebuild finishes.
			if d := diskByHandle[b.Name]; d != nil {
				m.DiskID = d.ID
			}
			m.State = store.MemberStateActive
			m.BadBlockBytes, m.NeedsReplacement = b.BadBlockBytes, b.WriteFailed
			if rb.Rebuild != nil && rb.Rebuild.Target == b.Name {
				m.State, m.RebuildPercent = store.MemberStateRebuilding, rb.Rebuild.Percent
			}
		case !v.online && b.UUID != "":
			m.State = store.MemberStateMissing // awaited by a configuring array
		case i < len(prev) && prev[i].State == store.MemberStateMissing:
			m.State = store.MemberStateMissing
		default:
			m.State = store.MemberStateFailed
		}
		// md forgets a failed write at a restart (and an array that drops the disk forgets it
		// too): the flag stays with the disk until it leaves the slot or an operator clears it
		// (ClearNeedsReplacement).
		if i < len(prev) && prev[i].NeedsReplacement && prev[i].DiskID != "" && prev[i].DiskID == m.DiskID {
			m.NeedsReplacement = true
		}
		v.members = append(v.members, m)
	}

	var empty, rebuilding []string
	for _, m := range v.members {
		switch m.State {
		case store.MemberStateFailed, store.MemberStateMissing:
			empty = append(empty, fmt.Sprintf("slot %d (%s, %s)", m.Slot, diskLabel(m.DiskID), strings.ToLower(string(m.State))))
		case store.MemberStateRebuilding:
			rebuilding = append(rebuilding, fmt.Sprintf("%s %d%%", diskLabel(m.DiskID), m.RebuildPercent))
		}
	}

	switch {
	case !v.online && state == "configuring":
		v.health = store.HealthStatusUnavailable
		v.reasons = append(v.reasons, fmt.Sprintf("RAID %s is waiting for %s; reconnect the disk, or start the pool degraded",
			rb.Name, strings.Join(empty, ", ")))
	case !v.online:
		v.health = store.HealthStatusFaulted
		v.reasons = append(v.reasons, fmt.Sprintf("RAID %s is %s (%d of %d members operational)",
			rb.Name, rb.State, rb.Operational, rb.Slots))
	case len(rebuilding) > 0:
		v.health = store.HealthStatusRebuilding
		v.reasons = append(v.reasons, "rebuilding "+strings.Join(rebuilding, ", "))
		if len(empty) > 0 {
			v.reasons = append(v.reasons, "also empty: "+strings.Join(empty, ", "))
		}
	case len(empty) > 0:
		v.health = store.HealthStatusDegraded
		v.reasons = append(v.reasons, fmt.Sprintf("RAID %s is running without %s; replace the disk to restore redundancy",
			rb.Name, strings.Join(empty, ", ")))
	}
	return v
}

// sameSlots reports whether both pools have the same disks in the same slots, and the same disks
// detached from them.
func sameSlots(a, b *store.Pool) bool {
	ids := func(p *store.Pool) []string {
		var out []string
		for _, m := range store.PoolMembers(p) {
			out = append(out, m.DiskID)
		}
		return out
	}
	return slices.Equal(ids(a), ids(b)) && slices.Equal(a.DetachedDiskIDs, b.DetachedDiskIDs)
}

func membersEqual(a, b []store.PoolMember) bool { return slices.Equal(a, b) }

// applySettings re-applies node-wide data-plane settings that differ from what the kernel runs with
// (it forgets them at a reboot).
func (r *Reconciler) applySettings(ctx context.Context, p *pass) {
	st, err := r.store.GetSettings()
	if err != nil {
		p.errs = append(p.errs, fmt.Sprintf("read settings: %v", err))
		return
	}
	cur, err := r.dp.RebuildLimit(ctx)
	if err != nil {
		p.errs = append(p.errs, fmt.Sprintf("read rebuild speed limit: %v", err))
		return
	}
	if cur == st.RebuildMaxMBps {
		return
	}
	if err := r.dp.SetRebuildLimit(ctx, st.RebuildMaxMBps); err != nil {
		p.errs = append(p.errs, fmt.Sprintf("apply rebuild speed limit: %v", err))
		return
	}
	p.repaired++
}

// ClearNeedsReplacement clears a pool member's failed-write flag, for an operator who keeps the
// disk: the data plane's own flag first (md would set the stored one again), then the stored
// one. It holds the pass lock, so a pass that saw the data plane's flag can't write it back.
func (r *Reconciler) ClearNeedsReplacement(ctx context.Context, poolID, diskID string) (*store.Pool, error) {
	r.passMu.Lock()
	defer r.passMu.Unlock()
	pool, err := r.store.GetPool(poolID)
	if err != nil {
		return nil, err
	}
	members := store.PoolMembers(pool)
	slot := slices.IndexFunc(members, func(m store.PoolMember) bool { return m.DiskID == diskID })
	switch {
	case slot < 0:
		return nil, fmt.Errorf("%w: disk %s is not in a slot of pool %s", store.ErrNotFound, diskID, poolID)
	case !members[slot].NeedsReplacement:
		return nil, fmt.Errorf("%w: disk %s isn't flagged for replacement", store.ErrInvalidArgument, diskID)
	}
	if d, err := r.store.GetDisk(diskID); err == nil && d.Handle != "" &&
		(members[slot].State == store.MemberStateActive || members[slot].State == store.MemberStateRebuilding) {
		if err := r.dp.ClearWriteFailed(ctx, d.Handle); err != nil && !errors.Is(err, dataplane.ErrNotFound) {
			return nil, fmt.Errorf("clear the data plane's flag on disk %s: %w", diskID, err)
		}
	}
	return r.store.MutatePool(poolID, func(cur *store.Pool) error {
		ms := store.PoolMembers(cur)
		if slot >= len(ms) || ms[slot].DiskID != diskID {
			return fmt.Errorf("%w: disk %s left slot %d of pool %s meanwhile", store.ErrInUse, diskID, slot, poolID)
		}
		ms[slot].NeedsReplacement = false
		store.SetPoolMembers(cur, ms)
		return nil
	})
}
