package store

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// A pool can span several md arrays of the same RAID level (docs/review-history.md L-7): adding
// disks to a pool builds another array from them and adds it to the pool's volume group, as
// another vdev is added to a ZFS pool. The first array is Pool.ArrayName, the others
// Pool.MoreArrays. Slots are numbered across the pool, the first array's first, and each
// PoolMember says which array its slot is in.

// PoolArrays lists a pool's arrays, the first one first.
func PoolArrays(p *Pool) []string {
	return append([]string{p.ArrayName}, p.MoreArrays...)
}

// ArrayMembers returns the pool members in its array k, in their order in the array (the
// array's slots), and the pool slot of the array's first: the arrays' slots follow each other,
// the first array's first.
func ArrayMembers(members []PoolMember, k int) (out []PoolMember, base int) {
	for _, m := range members {
		switch {
		case m.Array == k:
			out = append(out, m)
		case m.Array < k:
			base++
		}
	}
	slices.SortFunc(out, func(a, b PoolMember) int { return a.Slot - b.Slot })
	return out, base
}

// NextArrayName is the name of the pool's next added array: its first array's name with
// "_<n>" appended.
func NextArrayName(p *Pool) string {
	return p.ArrayName + "_" + strconv.Itoa(len(p.MoreArrays)+1)
}

// ArrayPoolID returns the ID of the pool an array name belongs to ("raid_pool-x_2" is pool-x's),
// or "" for a name that isn't a pool's array.
func ArrayPoolID(name string) string {
	id, ok := strings.CutPrefix(name, "raid_")
	if !ok {
		return ""
	}
	id, _, _ = strings.Cut(id, "_")
	return id
}

// ArrayIndex says which of a pool's arrays a name is (0 for the first), or -1.
func ArrayIndex(p *Pool, name string) int {
	return slices.Index(PoolArrays(p), name)
}

// AddPoolArray records a new array of the pool on diskIDs, in that order (slots after the
// pool's existing ones), binding the disks to the pool. The disks must be claimed, not the boot
// disk and in no pool, and the array name must be the pool's next one (NextArrayName).
func (s *BoltStore) AddPoolArray(poolID, array string, diskIDs []string) (*Pool, error) {
	var out Pool
	err := s.db.Update(func(tx *bolt.Tx) error {
		poolsB, disksB := tx.Bucket(bucketPools), tx.Bucket(bucketDisks)
		if err := getJSON(poolsB, []byte(poolID), &out); err != nil {
			return err
		}
		if array != NextArrayName(&out) {
			return fmt.Errorf("%w: pool %s's next array is %s, not %s (another was added meanwhile)", ErrInUse, poolID, NextArrayName(&out), array)
		}
		if len(diskIDs) == 0 {
			return fmt.Errorf("%w: no disks given", ErrInvalidArgument)
		}
		members := PoolMembers(&out)
		k := len(out.MoreArrays) + 1
		now := time.Now().UTC()
		for i, id := range diskIDs {
			if slices.Contains(diskIDs[:i], id) {
				return fmt.Errorf("%w: disk %s is given twice", ErrInvalidArgument, id)
			}
			var d Disk
			if err := getJSON(disksB, []byte(id), &d); err != nil {
				return fmt.Errorf("disk %s: %w", id, err)
			}
			switch {
			case d.IsBootDevice:
				return fmt.Errorf("disk %s: %w", id, ErrBootDeviceProtected)
			case !d.Claimed:
				return fmt.Errorf("%w: disk %s must be claimed first", ErrInvalidArgument, id)
			case d.PoolID != "":
				return fmt.Errorf("%w: disk %s belongs to pool %s", ErrInUse, id, d.PoolID)
			}
			d.PoolID, d.UpdatedAt = poolID, now
			if err := putJSON(disksB, []byte(id), &d); err != nil {
				return err
			}
			members = append(members, PoolMember{Slot: len(members), Array: k, DiskID: id, State: MemberStateActive})
		}
		out.MoreArrays = append(out.MoreArrays, array)
		SetPoolMembers(&out, members)
		return putJSON(poolsB, []byte(poolID), &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RemovePoolArray undoes AddPoolArray for the pool's last added array, when building it failed:
// its slots go, and its disks are unbound from the pool.
func (s *BoltStore) RemovePoolArray(poolID, array string) (*Pool, error) {
	var out Pool
	err := s.db.Update(func(tx *bolt.Tx) error {
		poolsB, disksB := tx.Bucket(bucketPools), tx.Bucket(bucketDisks)
		if err := getJSON(poolsB, []byte(poolID), &out); err != nil {
			return err
		}
		k := len(out.MoreArrays)
		if k == 0 || out.MoreArrays[k-1] != array {
			return fmt.Errorf("%w: %s isn't pool %s's last added array", ErrInvalidArgument, array, poolID)
		}
		var keep []PoolMember
		for _, m := range PoolMembers(&out) {
			if m.Array != k {
				keep = append(keep, m)
				continue
			}
			if m.DiskID == "" {
				continue
			}
			var d Disk
			if err := getJSON(disksB, []byte(m.DiskID), &d); err != nil {
				continue
			}
			if d.PoolID == poolID {
				d.PoolID, d.UpdatedAt = "", time.Now().UTC()
				if err := putJSON(disksB, []byte(d.ID), &d); err != nil {
					return err
				}
			}
		}
		out.MoreArrays = out.MoreArrays[:k-1]
		SetPoolMembers(&out, keep)
		return putJSON(poolsB, []byte(poolID), &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
