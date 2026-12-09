package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/store"
)

// Disk replacement, rebuild and degraded start (TODO P0-1 / P1-8;
// docs/design/p0-1-disk-replacement.md).

// maxRebuildMBps bounds the rebuild speed limit to something a typo can't exceed.
const maxRebuildMBps = 100_000

func redundant(level store.RaidLevel) bool {
	for _, l := range []store.RaidLevel{store.RaidLevel1, store.RaidLevel10, store.RaidLevel5, store.RaidLevel6} {
		if strings.EqualFold(string(level), string(l)) {
			return true
		}
	}
	return false
}

// parityOf is how many members a stripe of a parity level can do without: 1 for RAID5, 2 for
// RAID6, 0 for the others.
func parityOf(level store.RaidLevel) uint32 {
	switch strings.ToUpper(string(level)) {
	case string(store.RaidLevel5):
		return 1
	case string(store.RaidLevel6):
		return 2
	}
	return 0
}

// poolRaids returns the data plane's view of each of the pool's arrays (PoolArrays order) and
// of all arrays; an error names the first of the pool's arrays that isn't assembled.
func (s *Server) poolRaids(ctx context.Context, pool *store.Pool) ([]*dataplane.Array, []dataplane.Array, error) {
	raids, err := s.dp.Arrays(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list arrays: %w", err)
	}
	var out []*dataplane.Array
	for _, name := range store.PoolArrays(pool) {
		i := slices.IndexFunc(raids, func(rb dataplane.Array) bool { return rb.Name == name })
		if i < 0 {
			return nil, raids, fmt.Errorf("%w: RAID %s of pool %s is not assembled", store.ErrInvalidArgument, name, pool.ID)
		}
		out = append(out, &raids[i])
	}
	return out, raids, nil
}

func memberOf(raids []dataplane.Array, handle string) string {
	for _, rb := range raids {
		for _, b := range rb.Members {
			if handle != "" && b.Name == handle {
				return rb.Name
			}
		}
	}
	return ""
}

func (s *Server) reconcileNow(ctx context.Context) {
	if s.reconciler != nil {
		_, _ = s.reconciler.ReconcileOnce(ctx)
	}
}

// handleReplacePoolDisk puts a new disk into a pool's RAID and starts rebuilding it:
//
//	POST /api/v1/pools/{id}/replace {new_disk_id, old_disk_id?, allow_degraded?}
//
// Without old_disk_id the first failed or missing slot is filled. Naming a disk that still
// works (proactive replacement) removes it first, which leaves the pool without redundancy
// until the rebuild completes: allow_degraded must say so. An unclaimed new disk has any old
// metadata wiped (so it can't be assembled into an old array) and is claimed.
func (s *Server) handleReplacePoolDisk(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NewDiskID     string `json:"new_disk_id"`
		OldDiskID     string `json:"old_disk_id"`
		AllowDegraded bool   `json:"allow_degraded"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.NewDiskID == "" {
		writeError(w, fmt.Errorf("%w: body must be JSON with new_disk_id", store.ErrInvalidArgument))
		return
	}
	if err := s.requireDataPlane(); err != nil {
		writeError(w, err)
		return
	}
	ctx := r.Context()
	pool, err := s.store.GetPool(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	if !redundant(pool.RaidLevel) {
		writeError(w, fmt.Errorf("%w: pool %s is %s, which has no redundancy to rebuild a disk from", store.ErrInvalidArgument, pool.ID, pool.RaidLevel))
		return
	}
	rbs, raids, err := s.poolRaids(ctx, pool)
	if err != nil {
		writeError(w, err)
		return
	}
	members := store.PoolMembers(pool)
	// Which of the pool's arrays (L-7): the old disk's, else the first with an empty slot.
	k := -1
	if req.OldDiskID != "" {
		i := slices.IndexFunc(members, func(m store.PoolMember) bool { return m.DiskID == req.OldDiskID })
		if i < 0 {
			writeError(w, fmt.Errorf("%w: disk %s is not in a slot of pool %s", store.ErrNotFound, req.OldDiskID, pool.ID))
			return
		}
		k = members[i].Array
	} else if req.NewDiskID != "" {
		if i := slices.IndexFunc(members, func(m store.PoolMember) bool { return m.DiskID == req.NewDiskID }); i >= 0 {
			k = members[i].Array // the slot's own disk, put back
		}
	}
	if k < 0 {
		k = slices.IndexFunc(rbs, func(rb *dataplane.Array) bool {
			return slices.ContainsFunc(rb.Members, func(b dataplane.ArrayMember) bool { return b.Name == "" })
		})
		k = max(k, 0)
	}
	if k >= len(rbs) {
		writeError(w, fmt.Errorf("%w: pool %s records a slot in array %d, which it doesn't have", store.ErrInvalidArgument, pool.ID, k))
		return
	}
	rb := rbs[k]
	switch {
	case !strings.EqualFold(rb.State, "online"):
		writeError(w, fmt.Errorf("%w: RAID %s is %s; a disk can only be replaced in a running pool (start it degraded first if it is waiting for a missing disk)",
			store.ErrInvalidArgument, rb.Name, rb.State))
		return
	case rb.Rebuild != nil:
		writeError(w, fmt.Errorf("%w: RAID %s is already rebuilding %s (%d%%)", store.ErrInUse, rb.Name, rb.Rebuild.Target, rb.Rebuild.Percent))
		return
	}

	local, base := store.ArrayMembers(members, k)
	if len(local) != len(rb.Members) {
		writeError(w, fmt.Errorf("%w: pool %s records %d slots in RAID %s but it has %d; wait for the reconciler", store.ErrInvalidArgument, pool.ID, len(local), rb.Name, len(rb.Members)))
		return
	}
	var slot int // the pool's
	removeHandle := ""
	if req.OldDiskID != "" {
		slot = slices.IndexFunc(members, func(m store.PoolMember) bool { return m.DiskID == req.OldDiskID })
		if b := rb.Members[slot-base]; b.Name != "" && b.Configured {
			if !req.AllowDegraded {
				writeError(w, fmt.Errorf("%w: disk %s is working; replacing it removes the pool's redundancy until the rebuild completes (pass allow_degraded=true)", store.ErrInvalidArgument, req.OldDiskID))
				return
			}
			if rb.Operational < 2 {
				writeError(w, fmt.Errorf("%w: disk %s is the pool's only working member", store.ErrInvalidArgument, req.OldDiskID))
				return
			}
			// A parity array runs without as many members as it has parity, and no more.
			if p := parityOf(pool.RaidLevel); p > 0 && rb.Slots-rb.Operational >= p {
				writeError(w, fmt.Errorf("%w: RAID %s already runs without %d of its disks; a %s can't lose another: replace the missing one first",
					store.ErrInvalidArgument, rb.Name, rb.Slots-rb.Operational, pool.RaidLevel))
				return
			}
			removeHandle = b.Name
		}
	} else {
		slot = slices.IndexFunc(rb.Members, func(b dataplane.ArrayMember) bool { return b.Name == "" })
		if slot < 0 {
			writeError(w, fmt.Errorf("%w: pool %s has no failed or missing disk; name old_disk_id to replace a working one", store.ErrInvalidArgument, pool.ID))
			return
		}
		slot += base
	}

	newDisk, err := s.store.GetDisk(req.NewDiskID)
	if err != nil {
		writeError(w, err)
		return
	}
	if newDisk.PoolID == pool.ID {
		// The slot's own disk came back (it was missing, or failed and was left out): put it
		// back and rebuild onto it. The array never takes a returning member back by itself.
		own := slices.IndexFunc(members, func(m store.PoolMember) bool { return m.DiskID == newDisk.ID })
		switch {
		case own < 0:
			writeError(w, fmt.Errorf("%w: disk %s belongs to pool %s but holds none of its slots; release it first", store.ErrInUse, newDisk.ID, pool.ID))
		case req.OldDiskID != "" && req.OldDiskID != newDisk.ID:
			writeError(w, fmt.Errorf("%w: disk %s holds slot %d of pool %s, not %s's", store.ErrInvalidArgument, newDisk.ID, own, pool.ID, req.OldDiskID))
		case members[own].Array != k || own-base >= len(rb.Members):
			writeError(w, fmt.Errorf("%w: disk %s holds slot %d of pool %s, in another array", store.ErrInvalidArgument, newDisk.ID, own, pool.ID))
		case rb.Members[own-base].Name != "":
			writeError(w, fmt.Errorf("%w: disk %s is already in RAID %s", store.ErrInvalidArgument, newDisk.ID, rb.Name))
		default:
			s.putBack(w, r, pool, rb, raids, newDisk)
		}
		return
	}
	switch {
	case newDisk.IsBootDevice:
		writeError(w, store.ErrBootDeviceProtected)
		return
	case newDisk.PoolID != "":
		writeError(w, fmt.Errorf("%w: disk %s belongs to pool %s", store.ErrInUse, newDisk.ID, newDisk.PoolID))
		return
	}
	for _, m := range members {
		if d, err := s.store.GetDisk(m.DiskID); err == nil && m.State == store.MemberStateActive && newDisk.SizeBytes > 0 && newDisk.SizeBytes < d.SizeBytes {
			writeError(w, fmt.Errorf("%w: disk %s (%d bytes) is smaller than member %s (%d bytes)", store.ErrInvalidArgument, newDisk.ID, newDisk.SizeBytes, d.ID, d.SizeBytes))
			return
		}
	}
	if !newDisk.Claimed {
		if s.hw != nil {
			if err := s.hw.WipeMetadata(newDisk); err != nil {
				writeError(w, fmt.Errorf("wipe disk %s before use: %w", newDisk.ID, err))
				return
			}
		}
		if newDisk, err = s.attachAndClaim(ctx, newDisk, false); err != nil {
			writeError(w, err)
			return
		}
		if raids, err = s.dp.Arrays(ctx); err != nil {
			writeError(w, err)
			return
		}
	}
	if other := memberOf(raids, newDisk.Handle); other != "" {
		writeError(w, fmt.Errorf("%w: disk %s carries metadata of RAID %s and the data plane assembled it into that array; release it with a wipe first", store.ErrInUse, newDisk.ID, other))
		return
	}

	if removeHandle != "" {
		if err := s.dp.RemoveMember(ctx, removeHandle); err != nil {
			writeError(w, fmt.Errorf("remove %s from RAID %s: %w", req.OldDiskID, rb.Name, err))
			return
		}
	}
	prev := members[slot]
	updated, err := s.store.ReplacePoolMember(pool.ID, slot, newDisk.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.dp.AddMember(ctx, rb.Name, newDisk.Handle); err != nil {
		s.undoReplace(pool.ID, prev, newDisk.ID)
		writeError(w, fmt.Errorf("add disk %s to RAID %s: %w", newDisk.ID, rb.Name, err))
		return
	}
	s.reconcileNow(ctx)
	if p, err := s.store.GetPool(pool.ID); err == nil {
		updated = p
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"pool": updated})
}

// putBack adds a member's own disk back to its array, which rebuilds onto it: attached to the
// data plane first if it isn't (the reconciler leaves a disk that left a running array alone).
func (s *Server) putBack(w http.ResponseWriter, r *http.Request, pool *store.Pool, rb *dataplane.Array, raids []dataplane.Array, d *store.Disk) {
	ctx := r.Context()
	if other := memberOf(raids, d.Handle); other != "" {
		writeError(w, fmt.Errorf("%w: disk %s is in RAID %s", store.ErrInUse, d.ID, other))
		return
	}
	devs, err := s.dp.Devices(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	present := d.Handle != "" && slices.ContainsFunc(devs, func(x dataplane.Device) bool {
		return x.Name == d.Handle || slices.Contains(x.Aliases, d.Handle)
	})
	if !present {
		h, drv, err := s.dp.AttachDisk(ctx, d)
		if err != nil {
			writeError(w, fmt.Errorf("attach disk %s: %w", d.ID, err))
			return
		}
		if d, err = s.store.MutateDisk(d.ID, func(cur *store.Disk) error {
			cur.Handle, cur.DriverState = h, drv
			return nil
		}); err != nil {
			writeError(w, err)
			return
		}
	}
	if now, err := s.dp.Arrays(ctx); err != nil || memberOf(now, d.Handle) != rb.Name {
		if err := s.dp.AddMember(ctx, rb.Name, d.Handle); err != nil {
			writeError(w, fmt.Errorf("add disk %s back to RAID %s: %w", d.ID, rb.Name, err))
			return
		}
	}
	s.logger.Warn("pool member put back; rebuilding onto it", "pool", pool.ID, "disk", d.ID)
	s.reconcileNow(ctx)
	if p, err := s.store.GetPool(pool.ID); err == nil {
		pool = p
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"pool": pool})
}

// undoReplace restores a slot after the array refused the new disk; the disk stays claimed.
func (s *Server) undoReplace(poolID string, prev store.PoolMember, newDiskID string) {
	_, _ = s.store.MutatePool(poolID, func(p *store.Pool) error {
		m := store.PoolMembers(p)
		if prev.Slot < len(m) {
			m[prev.Slot] = prev
		}
		p.DetachedDiskIDs = slices.DeleteFunc(p.DetachedDiskIDs, func(id string) bool { return id == prev.DiskID })
		store.SetPoolMembers(p, m)
		return nil
	})
	_, _ = s.store.MutateDisk(newDiskID, func(d *store.Disk) error { d.PoolID = ""; return nil })
}

// handleStartPoolDegraded starts a pool whose RAID waits for a missing disk, without it:
//
//	POST /api/v1/pools/{id}/start-degraded {confirm: "<pool name>", force?}
//
// Never automatic: a disk that is only slow to appear would be dropped from the array. A RAID6
// that also stopped uncleanly (a power loss) is refused unless force (L-3): the stripes being
// written then may have parity that doesn't match their data, and what md computes from it for
// the missing disk would be wrong there. A RAID5 keeps a log of that parity and needs no force.
func (s *Server) handleStartPoolDegraded(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Confirm string `json:"confirm"`
		Force   bool   `json:"force"`
	}
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	if err := s.requireDataPlane(); err != nil {
		writeError(w, err)
		return
	}
	ctx := r.Context()
	pool, err := s.store.GetPool(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	if req.Confirm != pool.Name {
		writeError(w, fmt.Errorf("%w: confirm must be the pool name (%q): the missing disk is dropped from the array; if it returns, Velocor leaves it out until you release or reuse it", store.ErrInvalidArgument, pool.Name))
		return
	}
	// Every array of the pool (L-7) that waits for a missing disk; the others must run.
	raids, err := s.dp.Arrays(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	var waiting []string
	for _, name := range store.PoolArrays(pool) {
		i := slices.IndexFunc(raids, func(rb dataplane.Array) bool { return rb.Name == name })
		switch {
		case i < 0:
			writeError(w, fmt.Errorf("%w: RAID %s of pool %s is not assembled: none of its disks is there", store.ErrInvalidArgument, name, pool.ID))
			return
		case strings.EqualFold(raids[i].State, "configuring"):
			waiting = append(waiting, name)
		}
	}
	if len(waiting) == 0 {
		writeError(w, fmt.Errorf("%w: no RAID of pool %s is waiting for a missing disk", store.ErrInvalidArgument, pool.ID))
		return
	}
	for _, name := range waiting {
		if err := s.dp.StartDegraded(ctx, name, req.Force); err != nil {
			writeError(w, fmt.Errorf("start RAID %s degraded: %w", name, dirtyDegraded(err)))
			return
		}
		s.logger.Warn("pool started degraded by operator", "pool", pool.ID, "raid", name, "force", req.Force)
	}
	s.reconcileNow(ctx)
	if p, err := s.store.GetPool(pool.ID); err == nil {
		pool = p
	}
	writeJSON(w, http.StatusOK, map[string]any{"pool": pool})
}

// handleGrowPool grows a RAID1, RAID5 or RAID6 pool into the room its disks gained once each was
// replaced by a larger one (TODO.md L-7): the array to its members' size, then the volume group and the thin
// pool. A retry after a failure in between finishes the thin pool:
//
//	POST /api/v1/pools/{id}/grow
func (s *Server) handleGrowPool(w http.ResponseWriter, r *http.Request) {
	if err := s.requireDataPlane(); err != nil {
		writeError(w, err)
		return
	}
	ctx := r.Context()
	pool, err := s.store.GetPool(r.PathValue("id"))
	if err != nil {
		writeError(w, err)
		return
	}
	switch pool.RaidLevel {
	case store.RaidLevel1, store.RaidLevel5, store.RaidLevel6:
	default:
		writeError(w, fmt.Errorf("%w: only RAID1, RAID5 and RAID6 pools can grow onto larger disks (pool %s is %s); add disks instead", store.ErrInvalidArgument, pool.ID, pool.RaidLevel))
		return
	}
	if pool.ThinPoolUUID == "" {
		writeError(w, fmt.Errorf("%w: pool %s has no thin pool yet", store.ErrInvalidArgument, pool.ID))
		return
	}
	rbs, _, err := s.poolRaids(ctx, pool)
	if err != nil {
		writeError(w, err)
		return
	}
	for _, rb := range rbs {
		switch {
		case !strings.EqualFold(rb.State, "online"):
			writeError(w, fmt.Errorf("%w: RAID %s is %s", store.ErrInvalidArgument, rb.Name, rb.State))
			return
		case rb.Rebuild != nil:
			writeError(w, fmt.Errorf("%w: RAID %s is rebuilding %s (%d%%); grow it when that is done", store.ErrInUse, rb.Name, rb.Rebuild.Target, rb.Rebuild.Percent))
			return
		case rb.Resync != nil:
			writeError(w, fmt.Errorf("%w: RAID %s is resyncing its copies (%d%%); grow it when that is done", store.ErrInUse, rb.Name, rb.Resync.Percent))
			return
		case rb.Scrub != nil && rb.Scrub.State == dataplane.ScrubRunning:
			writeError(w, fmt.Errorf("%w: RAID %s is being scrubbed; stop the scrub or wait for it", store.ErrInUse, rb.Name))
			return
		}
	}
	// Each of the pool's arrays (L-7) whose disks all have room to spare.
	var grewArray uint64
	for _, rb := range rbs {
		if rb.GrowableBytes == 0 {
			continue
		}
		if err := s.dp.GrowArray(ctx, rb.Name); err != nil {
			writeError(w, fmt.Errorf("grow RAID %s: %w", rb.Name, err))
			return
		}
		grewArray += rb.GrowableBytes
		s.logger.Warn("pool RAID grown by operator", "pool", pool.ID, "raid", rb.Name, "bytes", rb.GrowableBytes)
	}
	added, err := s.dp.GrowThinPool(ctx, pool.ThinPoolUUID)
	if err != nil {
		writeError(w, fmt.Errorf("grow the thin pool of pool %s (the RAID has grown; retry to finish): %w", pool.ID, err))
		return
	}
	if grewArray == 0 && added == 0 {
		writeError(w, fmt.Errorf("%w: pool %s has no room to grow into: replace each of its disks with a larger one first", store.ErrInvalidArgument, pool.ID))
		return
	}
	s.logger.Warn("pool grown by operator", "pool", pool.ID, "thin_pool_added_bytes", added)
	s.reconcileNow(ctx)
	if p, err := s.store.GetPool(pool.ID); err == nil {
		pool = p
	}
	writeJSON(w, http.StatusOK, map[string]any{"pool": pool, "added_bytes": added})
}

// handleClearReplacement clears a member's failed-write flag (needs_replacement) for an admin
// who keeps the disk; a later failed write sets it again:
//
//	POST /api/v1/pools/{id}/disks/{disk_id}/clear-replacement
func (s *Server) handleClearReplacement(w http.ResponseWriter, r *http.Request) {
	if err := s.requireDataPlane(); err != nil {
		writeError(w, err)
		return
	}
	if s.reconciler == nil {
		writeError(w, errDataPlaneUnavailable)
		return
	}
	poolID, diskID := r.PathValue("id"), r.PathValue("disk_id")
	pool, err := s.reconciler.ClearNeedsReplacement(r.Context(), poolID, diskID)
	if err != nil {
		writeError(w, err)
		return
	}
	s.logger.Warn("failed-write flag cleared by operator; the disk stays in the pool", "pool", poolID, "disk", diskID)
	writeJSON(w, http.StatusOK, map[string]any{"pool": pool})
}

// handleReleasePoolDisk returns a disk that left a pool's RAID (failed, removed or
// replaced) to the unclaimed list, wiping its metadata so it can't be mistaken for a member:
//
//	DELETE /api/v1/pools/{id}/disks/{disk_id}
func (s *Server) handleReleasePoolDisk(w http.ResponseWriter, r *http.Request) {
	if err := s.requireDataPlane(); err != nil {
		writeError(w, err)
		return
	}
	ctx := r.Context()
	poolID, diskID := r.PathValue("id"), r.PathValue("disk_id")
	d, err := s.store.GetDisk(diskID)
	if err != nil {
		writeError(w, err)
		return
	}
	if d.Claimed {
		raids, err := s.dp.Arrays(ctx)
		if err != nil {
			writeError(w, err)
			return
		}
		if rb := memberOf(raids, d.Handle); rb != "" {
			writeError(w, fmt.Errorf("%w: disk %s is still a member of RAID %s", store.ErrInUse, diskID, rb))
			return
		}
	}
	if _, err := s.store.ReleasePoolDisk(poolID, diskID); err != nil {
		writeError(w, err)
		return
	}
	if d.Claimed {
		if err := s.dp.DetachDisk(ctx, d); err != nil {
			writeError(w, err)
			return
		}
		if _, err := s.store.ReleaseDisk(diskID); err != nil {
			writeError(w, err)
			return
		}
		if d.Type == store.DiskTypeNVMe && s.hw != nil && d.PCIAddress != "" {
			if err := s.hw.BindNVMeToKernel(d.PCIAddress); err != nil {
				writeError(w, fmt.Errorf("disk %s released but rebinding %s to the kernel failed: %w", diskID, d.PCIAddress, err))
				return
			}
		}
	}
	wiped := false
	if s.hw != nil && d.DevicePath != "" {
		if err := s.hw.WipeMetadata(d); err != nil {
			s.logger.Warn("released disk not wiped", "disk", diskID, "error", err)
		} else {
			wiped = true
		}
	}
	out, err := s.store.GetDisk(diskID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"disk": out, "wiped": wiped})
}

// handleGetRebuildSettings / handlePutRebuildSettings: GET|PUT /api/v1/system/rebuild
// {max_mb_per_sec} (0 = unlimited). md applies the limit to every array, also to a rebuild that
// is running; the reconciler re-applies it after a reboot.
func (s *Server) handleGetRebuildSettings(w http.ResponseWriter, _ *http.Request) {
	st, err := s.store.GetSettings()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"max_mb_per_sec": st.RebuildMaxMBps})
}

func (s *Server) handlePutRebuildSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MaxMBps *uint32 `json:"max_mb_per_sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MaxMBps == nil || *req.MaxMBps > maxRebuildMBps {
		writeError(w, fmt.Errorf("%w: body must be {\"max_mb_per_sec\": 0..%d} (0 = unlimited)", store.ErrInvalidArgument, maxRebuildMBps))
		return
	}
	st, err := s.store.GetSettings()
	if err != nil {
		writeError(w, err)
		return
	}
	st.RebuildMaxMBps = *req.MaxMBps
	if err := s.store.SaveSettings(st); err != nil {
		writeError(w, err)
		return
	}
	if s.dp != nil {
		if err := s.dp.SetRebuildLimit(r.Context(), st.RebuildMaxMBps); err != nil {
			writeError(w, fmt.Errorf("saved, but applying it to the data plane failed (the reconciler retries): %w", err))
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"max_mb_per_sec": st.RebuildMaxMBps})
}

// dirtyDegraded explains the data plane's refusal to start a parity array that is missing disks
// and stopped uncleanly, as a conflict the operator resolves with force.
func dirtyDegraded(err error) error {
	if !errors.Is(err, dataplane.ErrDirtyDegraded) {
		return err
	}
	return fmt.Errorf("%w: it was not shut down cleanly and is missing disks, so the parity of the stripes being written "+
		"then may not match their data, and what md computes from it for the missing disk may be wrong there. Reconnect the "+
		"missing disk if you can; otherwise pass force=true (and check the volumes' file systems after): %v", store.ErrInvalidArgument, err)
}
