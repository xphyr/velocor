package reconciler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/store"
)

// purgeDeletedVolumes deletes the data of deleted volumes whose retention period has ended
// (docs/review-history.md P1-4). Only in pools that are online, so a pool that is still assembling never
// loses a volume to a lookup that failed; a failed delete is retried next pass.
func (r *Reconciler) purgeDeletedVolumes(ctx context.Context, p *pass, poolOnline map[string]bool) {
	volumes, err := r.store.ListVolumes("")
	if err != nil {
		p.errs = append(p.errs, fmt.Sprintf("list volumes: %v", err))
		return
	}
	now := r.clock()
	for _, v := range volumes {
		if !v.Deleted() || !poolOnline[v.PoolID] || (v.PurgeAt != nil && v.PurgeAt.After(now)) {
			continue
		}
		vol, err := store.StartPurge(r.store, v.ID, now)
		if errors.Is(err, store.ErrNotDue) || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidArgument) {
			continue // restored or purged since the listing
		}
		if err == nil {
			err = r.dp.DeleteVolume(ctx, vol.UUID)
			if dataplane.IsNotFound(err) {
				err = nil
			}
		}
		if err == nil {
			err = r.store.DeleteVolume(vol.ID)
		}
		if err != nil {
			p.errs = append(p.errs, fmt.Sprintf("purge deleted volume %s: %v", v.ID, err))
			continue
		}
		r.logger.Info("purged deleted volume: its retention period ended",
			"volume", v.ID, "name", v.Name, "deleted_at", v.DeletedAt, "deleted_by", v.DeletedBy)
	}
}

// purgeDeletedSnapshots deletes deleted snapshots whose retention period has ended and on
// which no volume (live or deleted) cloned from them depends any more.
func (r *Reconciler) purgeDeletedSnapshots(ctx context.Context, p *pass, poolOnline map[string]bool) {
	snaps, err := r.store.ListSnapshots("", "")
	if err != nil {
		p.errs = append(p.errs, fmt.Sprintf("list snapshots: %v", err))
		return
	}
	now := r.clock()
	for _, sn := range snaps {
		if !sn.Deleted() || !poolOnline[sn.PoolID] || (sn.PurgeAt != nil && sn.PurgeAt.After(now)) {
			continue
		}
		snap, err := r.store.StartSnapshotPurge(sn.ID, now)
		if errors.Is(err, store.ErrNotDue) || errors.Is(err, store.ErrInUse) || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidArgument) {
			continue // clones still depend on it, or restored or purged since the listing
		}
		if err == nil {
			err = r.dp.DeleteVolume(ctx, snap.UUID)
			if dataplane.IsNotFound(err) {
				err = nil
			}
		}
		if err == nil {
			err = r.store.DeleteSnapshot(snap.ID)
		}
		if err != nil {
			p.errs = append(p.errs, fmt.Sprintf("purge deleted snapshot %s: %v", sn.ID, err))
			continue
		}
		r.logger.Info("deleted snapshot purged: its retention period ended and no volume depends on it",
			"snapshot", sn.ID, "name", sn.Name, "deleted_at", sn.DeletedAt, "deleted_by", sn.DeletedBy)
	}
}

func (r *Reconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}
