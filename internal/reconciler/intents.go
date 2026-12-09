package reconciler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/store"
)

// newRunID names one run of velod in the intents it records.
func newRunID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// RunID identifies this run of velod: the API records it in its intents, so the reconciler can
// tell what an earlier run left unfinished from what is in progress now.
func (r *Reconciler) RunID() string { return r.runID }

// resolveIntents finishes or undoes the changes an earlier run of velod began and never
// finished, having been killed in between (store.Intent; docs/review-history.md T-1). A change
// that can't be resolved yet (its pool isn't up, a step fails) keeps its intent and is tried
// again on the next pass.
func (r *Reconciler) resolveIntents(ctx context.Context, p *pass) {
	intents, err := r.store.ListIntents()
	if err != nil {
		p.errs = append(p.errs, fmt.Sprintf("list unfinished changes: %v", err))
		return
	}
	for _, in := range intents {
		if in.Run == r.runID {
			continue // in progress
		}
		var what string
		switch in.Kind {
		case store.IntentCreatePool:
			what, err = r.undoCreatePool(ctx, in)
		case store.IntentDeletePool:
			what, err = "deleted", r.finishDeletePool(ctx, in)
		case store.IntentAddArray:
			what, err = r.finishAddArray(ctx, in)
		case store.IntentCreateVolumes:
			what, err = r.undoCreateVolumes(ctx, in)
		default:
			err = fmt.Errorf("unknown kind of change %q", in.Kind)
		}
		if err != nil {
			p.errs = append(p.errs, fmt.Sprintf("an interrupted change (%s, pool %s): %v", in.Kind, in.PoolID, err))
			continue
		}
		if err := r.store.DeleteIntent(in.ID); err != nil {
			p.errs = append(p.errs, fmt.Sprintf("an interrupted change (%s, pool %s): %v", in.Kind, in.PoolID, err))
			continue
		}
		if what != "" {
			r.logger.Warn("velod was stopped in the middle of a change; resolved it", "change", in.Kind, "pool", in.PoolID,
				"outcome", what, "arrays", in.Arrays, "volumes", in.Names, "begun", in.CreatedAt)
		}
	}
}

func ignoreNotFound(err error) error {
	if dataplane.IsNotFound(err) {
		return nil
	}
	return err
}

// undoCreatePool takes back a pool whose creation never finished: the client never got it.
// Nothing can be in it yet (volumes need the thin pool's UUID, recorded last).
func (r *Reconciler) undoCreatePool(ctx context.Context, in *store.Intent) (string, error) {
	pool, err := r.store.GetPool(in.PoolID)
	switch {
	case err == nil && pool.ThinPoolUUID != "":
		return "", nil // it was finished
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return "", err
	}
	if err := ignoreNotFound(r.dp.DeleteThinPool(ctx, "", in.ThinPool)); err != nil {
		return "", fmt.Errorf("delete thin pool %s: %w", in.ThinPool, err)
	}
	for _, a := range slices.Backward(in.Arrays) {
		if err := ignoreNotFound(r.dp.DeleteArray(ctx, a)); err != nil {
			return "", fmt.Errorf("delete array %s: %w", a, err)
		}
	}
	if pool != nil {
		if err := r.store.DeletePool(pool.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
	}
	return "pool creation undone", nil
}

// finishDeletePool completes a pool's deletion (the API had checked it could be deleted).
func (r *Reconciler) finishDeletePool(ctx context.Context, in *store.Intent) error {
	name := ""
	if in.ThinPoolID == "" {
		name = in.ThinPool
	}
	if err := ignoreNotFound(r.dp.DeleteThinPool(ctx, in.ThinPoolID, name)); err != nil {
		return fmt.Errorf("delete thin pool %s: %w", in.ThinPool, err)
	}
	for _, a := range slices.Backward(in.Arrays) {
		if err := ignoreNotFound(r.dp.DeleteArray(ctx, a)); err != nil {
			return fmt.Errorf("delete array %s: %w", a, err)
		}
	}
	if err := r.store.DeletePool(in.PoolID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// finishAddArray completes adding an array to a pool when the array was made and recorded (its
// disks are the pool's now), and takes the record back when it wasn't made.
func (r *Reconciler) finishAddArray(ctx context.Context, in *store.Intent) (string, error) {
	if len(in.Arrays) != 1 {
		return "", fmt.Errorf("names %d arrays, not one", len(in.Arrays))
	}
	array := in.Arrays[0]
	pool, err := r.store.GetPool(in.PoolID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil // the pool is gone, and its arrays with it
	} else if err != nil {
		return "", err
	}
	raids, err := r.dp.Arrays(ctx)
	if err != nil {
		return "", err
	}
	exists := slices.ContainsFunc(raids, func(a dataplane.Array) bool { return a.Name == array })
	if !slices.Contains(store.PoolArrays(pool), array) {
		return "", nil // never recorded, so never made, or undone
	}
	if !exists {
		if _, err := r.store.RemovePoolArray(pool.ID, array); err != nil {
			return "", err
		}
		return "array never made; its disks are free again", nil
	}
	lvs, err := r.dp.ThinPools(ctx, "", pool.ThinPoolUUID)
	if err != nil || len(lvs) == 0 {
		return "", fmt.Errorf("thin pool %s isn't loaded: %v", pool.ThinPoolName, err)
	}
	if !slices.Contains(lvs[0].Arrays, array) {
		if err := r.dp.AddArrayToThinPool(ctx, pool.ThinPoolUUID, array); err != nil {
			return "", fmt.Errorf("add array %s to thin pool %s: %w", array, pool.ThinPoolName, err)
		}
	}
	if _, err := r.dp.GrowThinPool(ctx, pool.ThinPoolUUID); err != nil {
		return "", fmt.Errorf("grow thin pool %s onto array %s: %w", pool.ThinPoolName, array, err)
	}
	return "array added", nil
}

// undoCreateVolumes deletes the volumes and snapshots of an interrupted create that never got
// their records: the client never heard of them, and a retry makes new ones. The snapshots of a
// group snapshot whose own record wasn't written go too, records and all.
func (r *Reconciler) undoCreateVolumes(ctx context.Context, in *store.Intent) (string, error) {
	group := in.Group != ""
	if group {
		if _, err := r.store.GetVolumeGroupSnapshot(in.Group); err == nil {
			return "", nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
	}
	var removed []string
	for _, alias := range in.Names {
		id := alias[strings.LastIndex(alias, "/")+1:]
		recorded, err := r.recorded(id)
		if err != nil {
			return "", err
		}
		if recorded && !group {
			continue
		}
		err = r.dp.DeleteVolume(ctx, alias)
		if err != nil && !dataplane.IsNotFound(err) {
			return "", fmt.Errorf("delete %s: %w", alias, err)
		}
		if err == nil || recorded {
			removed = append(removed, alias)
		}
		if recorded {
			if err := r.store.DeleteSnapshot(id); err != nil && !errors.Is(err, store.ErrNotFound) {
				return "", err
			}
		}
	}
	if len(removed) == 0 {
		return "", nil
	}
	return fmt.Sprintf("deleted %v: never finished", removed), nil
}

// recorded reports whether a volume or snapshot record has the ID.
func (r *Reconciler) recorded(id string) (bool, error) {
	if _, err := r.store.GetVolume(id); err == nil {
		return true, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	if _, err := r.store.GetSnapshot(id); err == nil {
		return true, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	return false, nil
}
