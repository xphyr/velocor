package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

// DefaultVolumeRetention is how long a deleted volume is kept when no retention is configured.
const DefaultVolumeRetention = 24 * time.Hour

// MaxVolumeRetentionHours bounds the configurable retention (30 days).
const MaxVolumeRetentionHours = 30 * 24

// VolumeRetention is how long deleted volumes are kept before they are purged; 0 means they
// are deleted at once.
func (st *Settings) VolumeRetention() time.Duration {
	if st == nil || st.VolumeRetentionHours == nil {
		return DefaultVolumeRetention
	}
	return time.Duration(*st.VolumeRetentionHours) * time.Hour
}

// TrashVolume marks a volume deleted: hidden and not exportable, its data kept until purgeAt.
// It refuses what DeleteVolume refuses (attached, exported, protected). A volume that is
// already deleted is returned unchanged, so retries are harmless.
func (s *BoltStore) TrashVolume(id string, now, purgeAt time.Time, by string) (*Volume, error) {
	var vol Volume
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVolumes)
		if err := getJSON(b, []byte(id), &vol); err != nil {
			return err
		}
		if vol.Deleted() {
			return nil
		}
		if err := checkVolumeDeletableTx(tx, id); err != nil {
			return err
		}
		now, purgeAt := now.UTC(), purgeAt.UTC()
		vol.DeletedAt, vol.PurgeAt, vol.DeletedBy = &now, &purgeAt, by
		return putJSON(b, []byte(id), &vol)
	})
	if err != nil {
		return nil, err
	}
	return &vol, nil
}

// RestoreVolume brings a deleted volume back, under newName if given (its own name may have
// been reused since). It comes back unexported, as it was deleted.
func (s *BoltStore) RestoreVolume(id, newName string) (*Volume, error) {
	var vol Volume
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVolumes)
		if err := getJSON(b, []byte(id), &vol); err != nil {
			return err
		}
		if !vol.Deleted() {
			return fmt.Errorf("%w: volume %s is not deleted", ErrInvalidArgument, id)
		}
		if vol.Purging {
			return fmt.Errorf("%w: volume %s is being purged", ErrInUse, id)
		}
		if newName != "" {
			vol.Name = newName
		}
		err := b.ForEach(func(_, v []byte) error {
			var other Volume
			if err := json.Unmarshal(v, &other); err != nil {
				return err
			}
			if other.ID != id && !other.Deleted() && other.PoolID == vol.PoolID && other.Name == vol.Name {
				return fmt.Errorf("%w: volume %s exists in pool %s; restore under another name", ErrAlreadyExists, vol.Name, vol.PoolID)
			}
			return nil
		})
		if err != nil {
			return err
		}
		vol.DeletedAt, vol.PurgeAt, vol.DeletedBy = nil, nil, ""
		return putJSON(b, []byte(id), &vol)
	})
	if err != nil {
		return nil, err
	}
	return &vol, nil
}

// ErrNotDue is returned by StartPurge for a deleted volume whose retention hasn't ended.
var ErrNotDue = errors.New("retention period not over")

// StartPurge marks a deleted volume as being purged, so it can no longer be restored, and
// returns it. With due set, only a volume whose retention ended by then qualifies (else
// ErrNotDue). Callers then delete the volume and the record (DeleteVolume).
func StartPurge(st Store, id string, due time.Time) (*Volume, error) {
	return st.MutateVolume(id, func(v *Volume) error {
		if !v.Deleted() {
			return fmt.Errorf("%w: volume %s is not deleted; delete it first", ErrInvalidArgument, id)
		}
		if !due.IsZero() && (v.PurgeAt == nil || v.PurgeAt.After(due)) {
			return ErrNotDue
		}
		v.Purging = true
		return nil
	})
}

// errVolumeDeleted refuses an operation on a deleted volume.
func errVolumeDeleted(vol *Volume) error {
	return fmt.Errorf("%w: volume %s is deleted (restore it first)", ErrNotFound, vol.ID)
}

// SnapshotRetention is how long deleted snapshots are kept before they are purged; 0 (the
// default) means they are deleted at once unless volumes cloned from them depend on them.
func (st *Settings) SnapshotRetention() time.Duration {
	if st == nil || st.SnapshotRetentionHours == nil {
		return 0
	}
	return time.Duration(*st.SnapshotRetentionHours) * time.Hour
}

// DeferSnapshotDelete handles deleting a snapshot that is to be kept: until purgeAt (its
// retention period, when purgeAt is after now) and while cloned volumes depend on it (live
// ones, or deleted ones waiting to be purged). It is marked deleted and hidden, and the
// reconciler deletes it once both are over (StartSnapshotPurge). It returns false, changing
// nothing, when there is nothing to wait for: the caller deletes it now. A snapshot that is
// already deleted returns true.
func (s *BoltStore) DeferSnapshotDelete(id string, now, purgeAt time.Time, by string) (bool, error) {
	deferred := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketSnapshots)
		var snap Snapshot
		if err := getJSON(b, []byte(id), &snap); err != nil {
			return err
		}
		if snap.Deleted() {
			deferred = true
			return nil
		}
		keep := purgeAt.After(now)
		if !keep {
			dependents, err := snapshotDependentsTx(tx, id)
			if err != nil || dependents == 0 {
				return err
			}
		}
		now := now.UTC()
		snap.DeletedAt, snap.DeletedBy = &now, by
		if keep {
			p := purgeAt.UTC()
			snap.PurgeAt = &p
		}
		deferred = true
		return putJSON(b, []byte(id), &snap)
	})
	return deferred, err
}

// StartSnapshotPurge marks a deleted snapshot as being purged, so it can no longer be
// restored, and returns it. It refuses (ErrInUse) while volumes cloned from it depend on it.
// With due set, only a snapshot whose retention ended by then qualifies (else ErrNotDue).
// Callers then delete its data and its record (DeleteSnapshot).
func (s *BoltStore) StartSnapshotPurge(id string, due time.Time) (*Snapshot, error) {
	var snap Snapshot
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketSnapshots)
		if err := getJSON(b, []byte(id), &snap); err != nil {
			return err
		}
		if !snap.Deleted() {
			return fmt.Errorf("%w: snapshot %s is not deleted; delete it first", ErrInvalidArgument, id)
		}
		if !due.IsZero() && snap.PurgeAt != nil && snap.PurgeAt.After(due) {
			return ErrNotDue
		}
		n, err := snapshotDependentsTx(tx, id)
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("%w: %d volume(s) cloned from snapshot %s depend on it; it is purged when they are gone", ErrInUse, n, id)
		}
		snap.Purging = true
		return putJSON(b, []byte(id), &snap)
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// RestoreSnapshot brings a deleted snapshot back, under newName if given (its own name may
// have been reused since by another snapshot of the same volume).
func (s *BoltStore) RestoreSnapshot(id, newName string) (*Snapshot, error) {
	var snap Snapshot
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketSnapshots)
		if err := getJSON(b, []byte(id), &snap); err != nil {
			return err
		}
		if !snap.Deleted() {
			return fmt.Errorf("%w: snapshot %s is not deleted", ErrInvalidArgument, id)
		}
		if snap.Purging {
			return fmt.Errorf("%w: snapshot %s is being purged", ErrInUse, id)
		}
		if newName != "" {
			snap.Name = newName
		}
		err := b.ForEach(func(_, v []byte) error {
			var other Snapshot
			if err := json.Unmarshal(v, &other); err != nil {
				return err
			}
			if other.ID != id && !other.Deleted() && other.VolumeID == snap.VolumeID && other.Name == snap.Name {
				return fmt.Errorf("%w: snapshot %s of volume %s exists; restore under another name", ErrAlreadyExists, snap.Name, snap.VolumeID)
			}
			return nil
		})
		if err != nil {
			return err
		}
		snap.DeletedAt, snap.PurgeAt, snap.DeletedBy = nil, nil, ""
		return putJSON(b, []byte(id), &snap)
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// snapshotDependentsTx counts the volumes (deleted or not) cloned from a snapshot.
func snapshotDependentsTx(tx *bolt.Tx, id string) (int, error) {
	n := 0
	err := tx.Bucket(bucketVolumes).ForEach(func(_, v []byte) error {
		var vol Volume
		if err := json.Unmarshal(v, &vol); err != nil {
			return err
		}
		if vol.ParentSnapshotID == id {
			n++
		}
		return nil
	})
	return n, err
}
