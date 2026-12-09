package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/store"
)

// handleAddPoolArray adds disks to a pool (docs/review-history.md L-7): they become another
// array of the pool's RAID level, which joins the pool's volume group, and the thin pool grows
// onto it. The pool keeps serving I/O meanwhile. From then on it needs every one of its arrays
// to run, as a RAID10 needs each of its mirrors: a pool of RAID1 arrays survives a disk lost in
// each, not two disks of one.
//
//	POST /api/v1/pools/{id}/arrays {disk_ids}
//
// The disks must be claimed and in no pool. Existing data stays where it is; new writes go
// wherever the thin pool has room.
func (s *Server) handleAddPoolArray(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DiskIDs []string `json:"disk_ids"`
	}
	if err := decodeJSON(r, &req); err != nil {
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
	if pool.ThinPoolUUID == "" {
		writeError(w, fmt.Errorf("%w: pool %s has no thin pool yet", store.ErrInvalidArgument, pool.ID))
		return
	}
	if err := s.checkLevel(pool.RaidLevel, len(req.DiskIDs)); err != nil {
		writeError(w, fmt.Errorf("the disks added to pool %s become another %s array: %w", pool.ID, pool.RaidLevel, err))
		return
	}
	var handles []string
	for _, id := range req.DiskIDs {
		d, err := s.store.GetDisk(id)
		switch {
		case err != nil:
			writeError(w, fmt.Errorf("disk %s: %w", id, err))
			return
		case !d.Claimed || d.Handle == "":
			writeError(w, fmt.Errorf("%w: disk %s is not claimed", store.ErrInvalidArgument, id))
			return
		case d.PoolID != "":
			writeError(w, fmt.Errorf("%w: disk %s belongs to pool %s", store.ErrInUse, id, d.PoolID))
			return
		}
		handles = append(handles, d.Handle)
	}

	var added uint64
	var array string
	build := func() error {
		// Only into a pool that runs, with nothing in progress on its arrays: the thin pool must
		// be there to take the array, and a pool that is waiting or rebuilding has a problem to
		// solve first.
		rbs, raids, err := s.poolRaids(ctx, pool)
		if err != nil {
			return err
		}
		for _, rb := range rbs {
			switch {
			case !strings.EqualFold(rb.State, "online"):
				return fmt.Errorf("%w: RAID %s of pool %s is %s", store.ErrInvalidArgument, rb.Name, pool.ID, rb.State)
			case rb.Rebuild != nil:
				return fmt.Errorf("%w: RAID %s is rebuilding %s (%d%%); add disks when that is done", store.ErrInUse, rb.Name, rb.Rebuild.Target, rb.Rebuild.Percent)
			case rb.Operational < rb.Slots:
				return fmt.Errorf("%w: RAID %s of pool %s runs with %d of its %d disks; replace the missing one before adding disks",
					store.ErrInvalidArgument, rb.Name, pool.ID, rb.Operational, rb.Slots)
			}
		}
		for i, h := range handles {
			if other := memberOf(raids, h); other != "" {
				return fmt.Errorf("%w: disk %s is in RAID %s", store.ErrInUse, req.DiskIDs[i], other)
			}
		}
		if lvs, err := s.dp.ThinPools(ctx, "", pool.ThinPoolUUID); err != nil || len(lvs) == 0 {
			return fmt.Errorf("%w: thin pool %s of pool %s isn't loaded", store.ErrInvalidArgument, pool.ThinPoolName, pool.ID)
		}

		// Recorded first, so the disks are bound to the pool; undone if the data plane fails.
		array = store.NextArrayName(pool)
		done, err := s.intend(store.Intent{Kind: store.IntentAddArray, PoolID: pool.ID, Arrays: []string{array}})
		if err != nil {
			return err
		}
		defer done()
		if _, err := s.store.AddPoolArray(pool.ID, array, req.DiskIDs); err != nil {
			return err
		}
		cleanup := context.WithoutCancel(ctx)
		undo := func(err error, created, inPool bool) error {
			if inPool {
				if derr := s.dp.RemoveArrayFromThinPool(cleanup, pool.ThinPoolUUID, array); derr != nil && !dataplane.IsNotFound(derr) {
					return fmt.Errorf("%w (rollback: take array %s out of the thin pool: %v; it stays in pool %s: retry POST /grow to use it)",
						err, array, derr, pool.ID)
				}
			}
			if created {
				if derr := s.dp.DeleteArray(cleanup, array); derr != nil && !dataplane.IsNotFound(derr) {
					err = fmt.Errorf("%w (rollback: delete array %s: %v)", err, array, derr)
				}
			}
			if _, derr := s.store.RemovePoolArray(pool.ID, array); derr != nil {
				err = fmt.Errorf("%w (rollback: %v)", err, derr)
			}
			return err
		}
		if err := s.dp.CreateArray(ctx, array, pool.RaidLevel, pool.StripSizeKB, handles); err != nil {
			return undo(fmt.Errorf("create array %s: %w", array, err), false, false)
		}
		if err := s.dp.AddArrayToThinPool(ctx, pool.ThinPoolUUID, array); err != nil {
			return undo(fmt.Errorf("add array %s to thin pool %s: %w", array, pool.ThinPoolName, err), true, false)
		}
		if added, err = s.dp.GrowThinPool(ctx, pool.ThinPoolUUID); err != nil {
			return undo(fmt.Errorf("grow thin pool %s onto array %s: %w", pool.ThinPoolName, array, err), true, true)
		}
		return nil
	}
	if s.reconciler != nil {
		err = s.reconciler.Exclusive(build) // no pass sees the array half added
	} else {
		err = build()
	}
	if err != nil {
		writeError(w, err)
		return
	}
	s.logger.Warn("disks added to pool as a new array", "pool", pool.ID, "array", array, "disks", req.DiskIDs, "thin_pool_added_bytes", added)
	s.reconcileNow(ctx)
	if p, err := s.store.GetPool(pool.ID); err == nil {
		pool = p
	}
	writeJSON(w, http.StatusCreated, map[string]any{"pool": pool, "array": array, "added_bytes": added})
}
