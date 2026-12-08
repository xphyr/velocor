package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	bucketSystem               = []byte("system")
	bucketUsers                = []byte("users")
	bucketTokens               = []byte("tokens")
	bucketDisks                = []byte("disks")
	bucketPools                = []byte("pools")
	bucketVolumes              = []byte("volumes")
	bucketSnapshots            = []byte("snapshots")
	bucketVolumeGroupSnapshots = []byte("volume_group_snapshots")
	bucketPortals              = []byte("portals")
	bucketHosts                = []byte("hosts")
	bucketInitiatorGroups      = []byte("initiator_groups")
	bucketExports              = []byte("exports")
	bucketScrubs               = []byte("scrubs") // per-pool ScrubRecord, keyed by pool ID

	keySystemConfig = []byte("config")
)

var allBuckets = [][]byte{
	bucketSystem,
	bucketUsers,
	bucketTokens,
	bucketDisks,
	bucketPools,
	bucketVolumes,
	bucketSnapshots,
	bucketVolumeGroupSnapshots,
	bucketPortals,
	bucketHosts,
	bucketInitiatorGroups,
	bucketExports,
	bucketScrubs,
}

var _ Store = (*BoltStore)(nil)

// BoltStore implements Store backed by an embedded bbolt key-value database.
type BoltStore struct {
	db *bolt.DB
}

// OpenBoltStore opens or initializes a bbolt database at the specified path.
func OpenBoltStore(path string) (*BoltStore, error) {
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open bbolt db %s: %w", path, err)
	}

	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range allBuckets {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return fmt.Errorf("create bucket %s: %w", string(b), err)
			}
		}
		return upgradeKeys(tx)
	})
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	return &BoltStore{db: db}, nil
}

// putChanged is putJSON, or ErrSkipWrite (no commit, so no fsync) when the record already says
// exactly that.
func putChanged(b *bolt.Bucket, key []byte, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if bytes.Equal(raw, b.Get(key)) {
		return ErrSkipWrite
	}
	return b.Put(key, raw)
}

// findByName returns the first record of b that match accepts, or nil. Records are stored with
// json.Marshal, so one can only have this name if its bytes hold the name's JSON encoding: the
// others are skipped without decoding them. Names are unique within their scope (pool, volume or
// the whole bucket), so the scan stops at the first match.
func findByName[T any](b *bolt.Bucket, name string, match func(*T) bool) (*T, error) {
	enc, err := json.Marshal(name)
	if err != nil {
		return nil, err
	}
	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		if !bytes.Contains(v, enc) {
			continue
		}
		var x T
		if err := json.Unmarshal(v, &x); err != nil {
			return nil, err
		}
		if match(&x) {
			return &x, nil
		}
	}
	return nil, nil
}

// mutateRecord atomically loads the JSON record id from bucket, applies fn and stores
// the result, all inside a single bbolt write transaction. fn may return ErrSkipWrite
// to leave the record untouched. The record's identity is preserved via keepID.
func mutateRecord[T any](db *bolt.DB, bucket []byte, id string, fn func(*T) error, keepID func(*T, string)) (*T, error) {
	if id == "" {
		return nil, fmt.Errorf("%w: id is required", ErrInvalidArgument)
	}
	var rec T
	err := db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		if err := getJSON(b, []byte(id), &rec); err != nil {
			return err
		}
		if err := fn(&rec); err != nil {
			return err
		}
		keepID(&rec, id)
		return putChanged(b, []byte(id), &rec)
	})
	if errors.Is(err, ErrSkipWrite) {
		err = db.View(func(tx *bolt.Tx) error {
			var cur T
			if err := getJSON(tx.Bucket(bucket), []byte(id), &cur); err != nil {
				return err
			}
			rec = cur
			return nil
		})
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

// MutateDisk atomically applies fn to the Disk record.
func (s *BoltStore) MutateDisk(id string, fn func(*Disk) error) (*Disk, error) {
	return mutateRecord(s.db, bucketDisks, id, func(d *Disk) error {
		wasBoot := d.IsBootDevice
		if err := fn(d); err != nil {
			return err
		}
		d.IsBootDevice = wasBoot // boot classification is owned by hardware sync only
		if d.IsBootDevice && d.Claimed {
			return ErrBootDeviceProtected
		}
		d.UpdatedAt = time.Now().UTC()
		return nil
	}, func(d *Disk, id string) { d.ID = id })
}

// MutatePool atomically applies fn to the Pool record.
func (s *BoltStore) MutatePool(id string, fn func(*Pool) error) (*Pool, error) {
	return mutateRecord(s.db, bucketPools, id, fn, func(p *Pool, id string) { p.ID = id })
}

// MutateSnapshot atomically applies fn to the Snapshot record.
func (s *BoltStore) MutateSnapshot(id string, fn func(*Snapshot) error) (*Snapshot, error) {
	return mutateRecord(s.db, bucketSnapshots, id, fn, func(sn *Snapshot, id string) { sn.ID = id })
}

// MutateVolume atomically applies fn to the Volume record.
func (s *BoltStore) MutateVolume(id string, fn func(*Volume) error) (*Volume, error) {
	return mutateRecord(s.db, bucketVolumes, id, fn, func(v *Volume, id string) { v.ID = id })
}

// MutateInitiatorGroup atomically applies fn to the InitiatorGroup record. Referenced hosts
// must exist.
func (s *BoltStore) MutateInitiatorGroup(id string, fn func(*InitiatorGroup) error) (*InitiatorGroup, error) {
	var out InitiatorGroup
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketInitiatorGroups)
		if err := getJSON(b, []byte(id), &out); err != nil {
			return err
		}
		if err := fn(&out); err != nil {
			return err
		}
		out.ID = id
		hosts := tx.Bucket(bucketHosts)
		for _, hid := range out.HostIDs {
			if hosts.Get([]byte(hid)) == nil {
				return fmt.Errorf("host %s: %w", hid, ErrNotFound)
			}
		}
		return putJSON(b, []byte(id), &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// MutateHost atomically applies fn to the Host record. The name is kept: it's unique, and
// clients (the CSI driver) find their hosts by it.
func (s *BoltStore) MutateHost(id string, fn func(*Host) error) (*Host, error) {
	return mutateRecord(s.db, bucketHosts, id, func(h *Host) error {
		name := h.Name
		if err := fn(h); err != nil {
			return err
		}
		h.Name = name
		return nil
	}, func(h *Host, id string) { h.ID = id })
}

// MutateExport atomically applies fn to the Export record.
func (s *BoltStore) MutateExport(id string, fn func(*Export) error) (*Export, error) {
	return mutateRecord(s.db, bucketExports, id, fn, func(e *Export, id string) { e.ID = id })
}

// Close closes the underlying bbolt database.
// Revision is the ID of the last committed write transaction (bbolt gives each one the next ID;
// a write that changes nothing, such as ErrSkipWrite, is rolled back and keeps it).
func (s *BoltStore) Revision() (uint64, error) {
	var rev uint64
	err := s.db.View(func(tx *bolt.Tx) error {
		rev = uint64(tx.ID())
		return nil
	})
	return rev, err
}

func (s *BoltStore) Close() error {
	return s.db.Close()
}

// GetSystemConfig retrieves the node-wide SystemConfig.
func (s *BoltStore) GetSystemConfig() (*SystemConfig, error) {
	var cfg SystemConfig
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketSystem)
		v := b.Get(keySystemConfig)
		if v == nil {
			return ErrNotFound
		}
		return json.Unmarshal(v, &cfg)
	})
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// SaveSystemConfig persists the node-wide SystemConfig.
func (s *BoltStore) SaveSystemConfig(cfg *SystemConfig) error {
	if cfg == nil || cfg.NodeID == "" {
		return fmt.Errorf("%w: node_id is required", ErrInvalidArgument)
	}
	if cfg.InitializedAt.IsZero() {
		cfg.InitializedAt = time.Now().UTC()
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return putJSON(tx.Bucket(bucketSystem), keySystemConfig, cfg)
	})
}

// GetAdminUser retrieves an AdminUser by username.
func (s *BoltStore) GetAdminUser(username string) (*AdminUser, error) {
	if username == "" {
		return nil, fmt.Errorf("%w: username is required", ErrInvalidArgument)
	}
	var user AdminUser
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketUsers), []byte(username), &user)
	})
	if err != nil {
		return nil, err
	}
	if user.Role == "" {
		user.Role = RoleAdmin
	}
	return &user, nil
}

// SaveAdminUser creates or updates an AdminUser.
func (s *BoltStore) SaveAdminUser(user *AdminUser) error {
	if user == nil || user.Username == "" || user.PasswordHash == "" {
		return fmt.Errorf("%w: username and password_hash are required", ErrInvalidArgument)
	}
	now := time.Now().UTC()
	if user.Role == "" {
		user.Role = RoleAdmin
	}
	if user.CreatedAt.IsZero() {
		user.CreatedAt = now
	}
	if user.UpdatedAt.IsZero() {
		user.UpdatedAt = now
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return putJSON(tx.Bucket(bucketUsers), []byte(user.Username), user)
	})
}

// ListUsers returns all persisted local users.
func (s *BoltStore) ListUsers() ([]*AdminUser, error) {
	var users []*AdminUser
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketUsers)
		return b.ForEach(func(_, v []byte) error {
			var u AdminUser
			if err := json.Unmarshal(v, &u); err != nil {
				return err
			}
			if u.Role == "" {
				u.Role = RoleAdmin
			}
			users = append(users, &u)
			return nil
		})
	})
	return users, err
}

// DeleteUser removes a local user by username.
func (s *BoltStore) DeleteUser(username string) error {
	if username == "" {
		return fmt.Errorf("%w: username is required", ErrInvalidArgument)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketUsers)
		if b.Get([]byte(username)) == nil {
			return fmt.Errorf("%w: user %q", ErrNotFound, username)
		}
		return b.Delete([]byte(username))
	})
}

// CreateApiToken persists a new scoped API token.
func (s *BoltStore) CreateApiToken(token *ApiToken) error {
	if token == nil || token.ID == "" || token.Name == "" || token.TokenHash == "" {
		return fmt.Errorf("%w: token id, name, and token_hash are required", ErrInvalidArgument)
	}
	if token.CreatedAt.IsZero() {
		token.CreatedAt = time.Now().UTC()
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketTokens)
		if b.Get([]byte(token.ID)) != nil {
			return fmt.Errorf("%w: token %s", ErrAlreadyExists, token.ID)
		}
		return putJSON(b, []byte(token.ID), token)
	})
}

// GetApiToken retrieves an ApiToken by ID.
func (s *BoltStore) GetApiToken(id string) (*ApiToken, error) {
	var token ApiToken
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketTokens), []byte(id), &token)
	})
	if err != nil {
		return nil, err
	}
	return &token, nil
}

// UpdateApiTokenLastUsed updates the LastUsedAt timestamp for an API token.
func (s *BoltStore) UpdateApiTokenLastUsed(id string, lastUsed time.Time) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketTokens)
		var token ApiToken
		if err := getJSON(b, []byte(id), &token); err != nil {
			return err
		}
		ts := lastUsed.UTC()
		token.LastUsedAt = &ts
		return putJSON(b, []byte(id), &token)
	})
}

// ListApiTokens returns all API tokens ordered by CreatedAt.
func (s *BoltStore) ListApiTokens() ([]*ApiToken, error) {
	var tokens []*ApiToken
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketTokens)
		return b.ForEach(func(_, v []byte) error {
			var t ApiToken
			if err := json.Unmarshal(v, &t); err != nil {
				return err
			}
			tokens = append(tokens, &t)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(tokens, func(i, j int) bool {
		return tokens[i].CreatedAt.Before(tokens[j].CreatedAt)
	})
	return tokens, nil
}

// DeleteApiToken removes an API token by ID.
func (s *BoltStore) DeleteApiToken(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketTokens)
		if b.Get([]byte(id)) == nil {
			return ErrNotFound
		}
		return b.Delete([]byte(id))
	})
}

// UpsertDisk inserts or updates a discovered Disk while preserving boot-device protection
// and existing claim/pool state if not explicitly overwritten.
func (s *BoltStore) UpsertDisk(disk *Disk) error {
	return s.upsertDisk(disk, false)
}

// SyncDiscoveredDisk updates disk metadata from an authoritative hardware scan,
// allowing IsBootDevice to be updated when boot-guard classification changes.
func (s *BoltStore) SyncDiscoveredDisk(disk *Disk) error {
	return s.upsertDisk(disk, true)
}

func (s *BoltStore) upsertDisk(disk *Disk, syncBoot bool) error {
	if disk == nil || disk.ID == "" {
		return fmt.Errorf("%w: disk id is required", ErrInvalidArgument)
	}
	cp := *disk
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now().UTC()
	}
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDisks)
		var existing Disk
		found := false
		if err := getJSON(b, []byte(cp.ID), &existing); err == nil {
			found = true
			// Once marked as a boot device, non-authoritative upserts preserve boot protection.
			if !syncBoot && existing.IsBootDevice {
				cp.IsBootDevice = true
			}
			if syncBoot && existing.Claimed {
				// A hardware scan only refreshes identity/capacity. Claim and handle
				// are owned by the claim/release API and the reconciler, and are preserved here
				// inside the same transaction so a concurrent claim can never be lost.
				cp.Claimed = true
				cp.DriverState = existing.DriverState
				cp.Handle = existing.Handle
				cp.HealthStatus = existing.HealthStatus
				cp.Smart = existing.Smart
				if cp.IsBootDevice {
					// Should be impossible (claiming refuses boot/in-use disks); never silently
					// drop a pool member, but flag it loudly.
					cp.IsBootDevice = false
					cp.HealthStatus = HealthStatusFaulted
				}
			}
			if cp.IsBootDevice && cp.Claimed {
				return ErrBootDeviceProtected
			}
			// Preserve PoolID if the disk belongs to a pool.
			if existing.PoolID != "" && cp.PoolID == "" {
				cp.PoolID = existing.PoolID
			}
			// Preserve hardware identity and capacity while an NVMe drive is on a userspace driver,
			// so without its kernel device (its namespaces can't be seen then either).
			if cp.Type == DiskTypeNVMe && cp.DevicePath == "" && cp.Unsupported == "" {
				cp.Unsupported = existing.Unsupported
			}
			if cp.SizeBytes == 0 && existing.SizeBytes > 0 {
				cp.SizeBytes = existing.SizeBytes
			}
			if cp.BlockSize == 0 && existing.BlockSize > 0 {
				cp.BlockSize = existing.BlockSize
			}
			if cp.Model == "" && existing.Model != "" {
				cp.Model = existing.Model
			}
			if cp.SerialNumber == "" && existing.SerialNumber != "" {
				cp.SerialNumber = existing.SerialNumber
			}
			if cp.FirmwareRevision == "" && existing.FirmwareRevision != "" {
				cp.FirmwareRevision = existing.FirmwareRevision
			}
			if (cp.Name == "" || strings.HasPrefix(cp.Name, "nvme_")) && existing.Name != "" && !strings.HasPrefix(existing.Name, "nvme_") {
				cp.Name = existing.Name
			}
			// Operator declarations are never touched by a hardware scan, and the last known
			// write-cache state survives a scan that can't read it.
			cp.PowerLossProtected = existing.PowerLossProtected
			cp.WriteCachePolicy = existing.WriteCachePolicy
			cp.WriteCacheError = existing.WriteCacheError
			if cp.WriteCache == WriteCacheUnknown {
				cp.WriteCache = existing.WriteCache
			}
		} else if cp.IsBootDevice && cp.Claimed {
			return ErrBootDeviceProtected
		}
		if syncBoot && found {
			// A scan runs on every reconciler pass: one that found nothing new writes nothing.
			same := cp
			same.UpdatedAt = existing.UpdatedAt
			raw, err := json.Marshal(&same)
			if err != nil {
				return err
			}
			if bytes.Equal(raw, b.Get([]byte(cp.ID))) {
				return ErrSkipWrite
			}
		}
		return putJSON(b, []byte(cp.ID), &cp)
	})
	if errors.Is(err, ErrSkipWrite) {
		return nil
	}
	return err
}

// GetDisk retrieves a Disk by ID.
func (s *BoltStore) GetDisk(id string) (*Disk, error) {
	var disk Disk
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketDisks), []byte(id), &disk)
	})
	if err != nil {
		return nil, err
	}
	return &disk, nil
}

// ListDisks returns all Disks ordered by ID.
func (s *BoltStore) ListDisks() ([]*Disk, error) {
	var disks []*Disk
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDisks)
		return b.ForEach(func(_, v []byte) error {
			var d Disk
			if err := json.Unmarshal(v, &d); err != nil {
				return err
			}
			disks = append(disks, &d)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(disks, func(i, j int) bool {
		return disks[i].ID < disks[j].ID
	})
	return disks, nil
}

// ClaimDisk marks a non-boot Disk as claimed.
func (s *BoltStore) ClaimDisk(id string, driverState DiskDriverState, handle string) (*Disk, error) {
	var updated Disk
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDisks)
		if err := getJSON(b, []byte(id), &updated); err != nil {
			return err
		}
		if updated.IsBootDevice {
			return ErrBootDeviceProtected
		}
		updated.Claimed = true
		if driverState != "" && driverState != DiskDriverStateUnspecified {
			updated.DriverState = driverState
		}
		if handle != "" {
			updated.Handle = handle
		}
		if updated.HealthStatus == "" || updated.HealthStatus == HealthStatusUnspecified {
			updated.HealthStatus = HealthStatusOnline
		}
		updated.UpdatedAt = time.Now().UTC()
		return putJSON(b, []byte(id), &updated)
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// ReleaseDisk releases a claimed Disk back to the Linux kernel if it is not part of a Pool.
func (s *BoltStore) ReleaseDisk(id string) (*Disk, error) {
	var updated Disk
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDisks)
		if err := getJSON(b, []byte(id), &updated); err != nil {
			return err
		}
		if updated.PoolID != "" {
			return fmt.Errorf("%w: disk %s is assigned to pool %s", ErrInUse, id, updated.PoolID)
		}
		updated.Claimed = false
		updated.DriverState = DiskDriverStateKernel
		updated.Handle = ""
		updated.UpdatedAt = time.Now().UTC()
		return putJSON(b, []byte(id), &updated)
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// DeleteDisk removes a Disk record if it is not part of a Pool.
func (s *BoltStore) DeleteDisk(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketDisks)
		var disk Disk
		if err := getJSON(b, []byte(id), &disk); err != nil {
			return err
		}
		if disk.PoolID != "" {
			return fmt.Errorf("%w: disk %s belongs to pool %s", ErrInUse, id, disk.PoolID)
		}
		return b.Delete([]byte(id))
	})
}

// CreatePool creates a new Pool and atomically binds all member Disks to it.
func (s *BoltStore) CreatePool(pool *Pool) error {
	if pool == nil || pool.ID == "" || pool.Name == "" || len(pool.DiskIDs) == 0 {
		return fmt.Errorf("%w: pool id, name, and disk_ids are required", ErrInvalidArgument)
	}
	cp := *pool
	cp.DiskIDs = slices.Clone(pool.DiskIDs)
	if len(cp.Members) == 0 {
		SetPoolMembers(&cp, PoolMembers(&cp))
	}
	if cp.ArrayName == "" {
		cp.ArrayName = fmt.Sprintf("raid_%s", cp.Name)
	}
	if cp.Device == "" {
		cp.Device = cp.ArrayName
	}
	if cp.ThinPoolName == "" {
		cp.ThinPoolName = fmt.Sprintf("lvs_%s", cp.Name)
	}
	if cp.HealthStatus == "" || cp.HealthStatus == HealthStatusUnspecified {
		cp.HealthStatus = HealthStatusOnline
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		poolsB := tx.Bucket(bucketPools)
		if poolsB.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: pool id %s", ErrAlreadyExists, cp.ID)
		}
		// Check name uniqueness across pools.
		err := poolsB.ForEach(func(_, v []byte) error {
			var existing Pool
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.Name == cp.Name {
				return fmt.Errorf("%w: pool name %s", ErrAlreadyExists, cp.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}

		// Verify and claim each disk for this pool.
		disksB := tx.Bucket(bucketDisks)
		seenDisks := make(map[string]struct{}, len(cp.DiskIDs))
		for _, diskID := range cp.DiskIDs {
			if _, dup := seenDisks[diskID]; dup {
				return fmt.Errorf("%w: duplicate disk_id %s in pool", ErrInvalidArgument, diskID)
			}
			seenDisks[diskID] = struct{}{}

			var d Disk
			if err := getJSON(disksB, []byte(diskID), &d); err != nil {
				return fmt.Errorf("disk %s: %w", diskID, err)
			}
			if d.IsBootDevice {
				return fmt.Errorf("disk %s: %w", diskID, ErrBootDeviceProtected)
			}
			if !d.Claimed {
				return fmt.Errorf("%w: disk %s must be claimed before adding to a pool", ErrInvalidArgument, diskID)
			}
			if d.PoolID != "" {
				return fmt.Errorf("%w: disk %s already belongs to pool %s", ErrInUse, diskID, d.PoolID)
			}
			d.PoolID = cp.ID
			d.UpdatedAt = time.Now().UTC()
			if err := putJSON(disksB, []byte(d.ID), &d); err != nil {
				return err
			}
		}

		if err := putJSON(poolsB, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*pool = cp
		return nil
	})
}

// GetPool retrieves a Pool by ID.
func (s *BoltStore) GetPool(id string) (*Pool, error) {
	var pool Pool
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketPools), []byte(id), &pool)
	})
	if err != nil {
		return nil, err
	}
	return &pool, nil
}

// GetPoolByName retrieves a Pool by its unique name.
func (s *BoltStore) GetPoolByName(name string) (*Pool, error) {
	var found *Pool
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketPools), name, func(x *Pool) bool {
			return x.Name == name
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrNotFound
	}
	return found, nil
}

// ListPools returns all Pools ordered by CreatedAt.
func (s *BoltStore) ListPools() ([]*Pool, error) {
	var pools []*Pool
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPools)
		return b.ForEach(func(_, v []byte) error {
			var p Pool
			if err := json.Unmarshal(v, &p); err != nil {
				return err
			}
			pools = append(pools, &p)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(pools, func(i, j int) bool {
		return pools[i].CreatedAt.Before(pools[j].CreatedAt)
	})
	return pools, nil
}

// CheckPoolDeletable returns nil if DeletePool(id) would currently succeed.
func (s *BoltStore) CheckPoolDeletable(id string) error {
	return s.db.View(func(tx *bolt.Tx) error {
		_, err := checkPoolDeletableTx(tx, id)
		return err
	})
}

func checkPoolDeletableTx(tx *bolt.Tx, id string) (*Pool, error) {
	var pool Pool
	if err := getJSON(tx.Bucket(bucketPools), []byte(id), &pool); err != nil {
		return nil, err
	}
	err := func() error {
		// Ensure no volumes exist in this pool.
		volsB := tx.Bucket(bucketVolumes)
		err := volsB.ForEach(func(_, v []byte) error {
			var vol Volume
			if err := json.Unmarshal(v, &vol); err != nil {
				return err
			}
			if vol.PoolID == id && vol.Deleted() {
				return fmt.Errorf("%w: pool %s holds deleted volume %s until %s; purge it first", ErrInUse, id, vol.ID, vol.PurgeAt.Format(time.RFC3339))
			}
			if vol.PoolID == id {
				return fmt.Errorf("%w: pool %s contains volume %s", ErrInUse, id, vol.ID)
			}
			return nil
		})
		if err != nil {
			return err
		}

		// Ensure no snapshots exist in this pool.
		snapsB := tx.Bucket(bucketSnapshots)
		err = snapsB.ForEach(func(_, v []byte) error {
			var snap Snapshot
			if err := json.Unmarshal(v, &snap); err != nil {
				return err
			}
			if snap.PoolID == id && snap.Deleted() {
				return fmt.Errorf("%w: pool %s holds deleted snapshot %s; purge it first", ErrInUse, id, snap.ID)
			}
			if snap.PoolID == id {
				return fmt.Errorf("%w: pool %s contains snapshot %s", ErrInUse, id, snap.ID)
			}
			return nil
		})
		return err
	}()
	if err != nil {
		return nil, err
	}
	return &pool, nil
}

// DeletePool deletes a Pool if it has no Volumes or Snapshots, and clears PoolID on its member Disks.
func (s *BoltStore) DeletePool(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		poolsB := tx.Bucket(bucketPools)
		if _, err := checkPoolDeletableTx(tx, id); err != nil {
			return err
		}

		// Release every disk bound to this pool: members in any state (a failed or missing
		// member's disk is in neither DiskIDs nor DetachedDiskIDs), detached disks, and anything
		// else still naming the pool, which would otherwise stay bound to a pool that's gone.
		disksB := tx.Bucket(bucketDisks)
		var bound []Disk
		if err := disksB.ForEach(func(k, v []byte) error {
			var d Disk
			if err := json.Unmarshal(v, &d); err != nil {
				return err
			}
			if d.PoolID == id {
				bound = append(bound, d)
			}
			return nil
		}); err != nil {
			return err
		}
		for _, d := range bound {
			d.PoolID = ""
			d.UpdatedAt = time.Now().UTC()
			if err := putJSON(disksB, []byte(d.ID), &d); err != nil {
				return err
			}
		}

		if err := tx.Bucket(bucketScrubs).Delete([]byte(id)); err != nil {
			return err
		}
		return poolsB.Delete([]byte(id))
	})
}

// CreateVolume creates a new Volume inside an existing Pool.
func (s *BoltStore) CreateVolume(vol *Volume) error {
	if vol == nil || vol.ID == "" || vol.Name == "" || vol.PoolID == "" || vol.SizeBytes == 0 {
		return fmt.Errorf("%w: volume id, name, pool_id, and size_bytes are required", ErrInvalidArgument)
	}
	cp := *vol
	if cp.AttachmentState == "" || cp.AttachmentState == AttachmentStateUnspecified {
		cp.AttachmentState = AttachmentStateUnattached
	}
	if cp.HealthStatus == "" || cp.HealthStatus == HealthStatusUnspecified {
		cp.HealthStatus = HealthStatusOnline
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		// Verify parent Pool exists.
		var pool Pool
		if err := getJSON(tx.Bucket(bucketPools), []byte(cp.PoolID), &pool); err != nil {
			return fmt.Errorf("pool %s: %w", cp.PoolID, err)
		}

		// Verify parent Snapshot exists if this volume is a clone.
		if cp.ParentSnapshotID != "" {
			var snap Snapshot
			if err := getJSON(tx.Bucket(bucketSnapshots), []byte(cp.ParentSnapshotID), &snap); err != nil {
				return fmt.Errorf("parent snapshot %s: %w", cp.ParentSnapshotID, err)
			}
			if snap.Deleted() {
				return fmt.Errorf("%w: parent snapshot %s is deleted", ErrNotFound, cp.ParentSnapshotID)
			}
		}

		if cp.Handle == "" {
			cp.Handle = fmt.Sprintf("%s/%s", pool.ThinPoolName, cp.Name)
		}
		if cp.Device == "" {
			cp.Device = cp.Handle
		}

		volsB := tx.Bucket(bucketVolumes)
		if volsB.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: volume id %s", ErrAlreadyExists, cp.ID)
		}
		err := volsB.ForEach(func(_, v []byte) error {
			var existing Volume
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.PoolID == cp.PoolID && existing.Name == cp.Name && !existing.Deleted() {
				return fmt.Errorf("%w: volume %s in pool %s", ErrAlreadyExists, cp.Name, cp.PoolID)
			}
			return nil
		})
		if err != nil {
			return err
		}

		if err := putJSON(volsB, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*vol = cp
		return nil
	})
}

// GetVolume retrieves a Volume by ID.
func (s *BoltStore) GetVolume(id string) (*Volume, error) {
	var vol Volume
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketVolumes), []byte(id), &vol)
	})
	if err != nil {
		return nil, err
	}
	return &vol, nil
}

// GetVolumeByName retrieves a Volume by PoolID (optional if empty) and Name.
func (s *BoltStore) GetVolumeByName(poolID, name string) (*Volume, error) {
	var found *Volume
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketVolumes), name, func(x *Volume) bool {
			return x.Name == name && !x.Deleted() && (poolID == "" || x.PoolID == poolID)
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrNotFound
	}
	return found, nil
}

// SetVolumeAttachmentState transitions a Volume's AttachmentState while preventing conflicting attachments.
func (s *BoltStore) SetVolumeAttachmentState(id string, state AttachmentState) (*Volume, error) {
	var vol Volume
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVolumes)
		if err := getJSON(b, []byte(id), &vol); err != nil {
			return err
		}
		if state != AttachmentStateUnattached && vol.Deleted() {
			return errVolumeDeleted(&vol)
		}
		if state != AttachmentStateUnattached &&
			vol.AttachmentState != AttachmentStateUnattached &&
			vol.AttachmentState != state {
			return fmt.Errorf("%w: volume %s is currently %s, cannot transition to %s",
				ErrAttachmentConflict, id, vol.AttachmentState, state)
		}
		vol.AttachmentState = state
		return putJSON(b, []byte(id), &vol)
	})
	if err != nil {
		return nil, err
	}
	return &vol, nil
}

// ListVolumes returns all Volumes, optionally filtered by PoolID.
func (s *BoltStore) ListVolumes(poolID string) ([]*Volume, error) {
	var vols []*Volume
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVolumes)
		return b.ForEach(func(_, v []byte) error {
			var vol Volume
			if err := json.Unmarshal(v, &vol); err != nil {
				return err
			}
			if poolID == "" || vol.PoolID == poolID {
				vols = append(vols, &vol)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(vols, func(i, j int) bool {
		return vols[i].CreatedAt.Before(vols[j].CreatedAt)
	})
	return vols, nil
}

// CheckVolumeDeletable returns nil if DeleteVolume(id) would currently succeed.
func (s *BoltStore) CheckVolumeDeletable(id string) error {
	return s.db.View(func(tx *bolt.Tx) error {
		return checkVolumeDeletableTx(tx, id)
	})
}

// checkVolumeDeletableTx validates that a Volume is unattached and unexported.
// Snapshots deliberately do NOT block deletion: CSI requires VolumeSnapshots to
// outlive their source PVC, and snapshots are independent of the deleted clone.
func checkVolumeDeletableTx(tx *bolt.Tx, id string) error {
	volsB := tx.Bucket(bucketVolumes)
	var vol Volume
	if err := getJSON(volsB, []byte(id), &vol); err != nil {
		return err
	}
	if vol.DeletionProtection {
		return fmt.Errorf("%w: volume %s has deletion protection; an administrator must turn it off first", ErrInUse, id)
	}
	if vol.AttachmentState != AttachmentStateUnattached && vol.AttachmentState != "" {
		return fmt.Errorf("%w: volume %s has active attachment state %s", ErrInUse, id, vol.AttachmentState)
	}

	// Ensure no exports reference this volume.
	expsB := tx.Bucket(bucketExports)
	err := expsB.ForEach(func(_, v []byte) error {
		var exp Export
		if err := json.Unmarshal(v, &exp); err != nil {
			return err
		}
		if exp.VolumeID == id {
			return fmt.Errorf("%w: volume %s is exported by %s", ErrInUse, id, exp.ID)
		}
		return nil
	})
	return err
}

// DeleteVolume deletes a Volume if it is unattached and has no active Exports.
// Its Snapshots are retained.
func (s *BoltStore) DeleteVolume(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := checkVolumeDeletableTx(tx, id); err != nil {
			return err
		}
		return tx.Bucket(bucketVolumes).Delete([]byte(id))
	})
}

// CreateSnapshot creates a point-in-time Snapshot of a Volume and automatically records
// its parent snapshot lineage and monotonic sequence number for Changed Block Tracking (CBT).
func (s *BoltStore) CreateSnapshot(snap *Snapshot) error {
	if snap == nil || snap.ID == "" || snap.Name == "" || snap.VolumeID == "" {
		return fmt.Errorf("%w: snapshot id, name, and volume_id are required", ErrInvalidArgument)
	}
	cp := *snap
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		var vol Volume
		if err := getJSON(tx.Bucket(bucketVolumes), []byte(cp.VolumeID), &vol); err != nil {
			return fmt.Errorf("volume %s: %w", cp.VolumeID, err)
		}
		if vol.Deleted() {
			return errVolumeDeleted(&vol)
		}
		var pool Pool
		if err := getJSON(tx.Bucket(bucketPools), []byte(vol.PoolID), &pool); err != nil {
			return fmt.Errorf("pool %s: %w", vol.PoolID, err)
		}

		cp.PoolID = vol.PoolID
		if cp.SizeBytes == 0 {
			cp.SizeBytes = vol.SizeBytes
		}
		if cp.Handle == "" {
			cp.Handle = fmt.Sprintf("%s/%s", pool.ThinPoolName, cp.Name)
		}

		snapsB := tx.Bucket(bucketSnapshots)
		if snapsB.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: snapshot id %s", ErrAlreadyExists, cp.ID)
		}

		// Discover existing snapshots for this volume to validate name uniqueness and build CBT lineage.
		var latestSnap *Snapshot
		err := snapsB.ForEach(func(_, v []byte) error {
			var existing Snapshot
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.VolumeID == cp.VolumeID {
				if existing.Name == cp.Name && !existing.Deleted() {
					return fmt.Errorf("%w: snapshot %s for volume %s", ErrAlreadyExists, cp.Name, cp.VolumeID)
				}
				if latestSnap == nil || existing.SequenceNumber > latestSnap.SequenceNumber {
					sCopy := existing
					latestSnap = &sCopy
				}
			}
			return nil
		})
		if err != nil {
			return err
		}

		if latestSnap != nil {
			if cp.ParentSnapshotID == "" {
				cp.ParentSnapshotID = latestSnap.ID
			}
			cp.SequenceNumber = latestSnap.SequenceNumber + 1
		} else {
			cp.SequenceNumber = 1
		}

		if err := putJSON(snapsB, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*snap = cp
		return nil
	})
}

// GetSnapshot retrieves a Snapshot by ID.
func (s *BoltStore) GetSnapshot(id string) (*Snapshot, error) {
	var snap Snapshot
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketSnapshots), []byte(id), &snap)
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// GetSnapshotByName retrieves a Snapshot by VolumeID (optional if empty) and Name.
func (s *BoltStore) GetSnapshotByName(volumeID, name string) (*Snapshot, error) {
	var found *Snapshot
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketSnapshots), name, func(x *Snapshot) bool {
			return x.Name == name && !x.Deleted() && (volumeID == "" || x.VolumeID == volumeID)
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrNotFound
	}
	return found, nil
}

// ListSnapshots returns Snapshots filtered by PoolID and/or VolumeID, ordered by SequenceNumber.
func (s *BoltStore) ListSnapshots(poolID, volumeID string) ([]*Snapshot, error) {
	var snaps []*Snapshot
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketSnapshots)
		return b.ForEach(func(_, v []byte) error {
			var snap Snapshot
			if err := json.Unmarshal(v, &snap); err != nil {
				return err
			}
			if (poolID == "" || snap.PoolID == poolID) && (volumeID == "" || snap.VolumeID == volumeID) {
				snaps = append(snaps, &snap)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(snaps, func(i, j int) bool {
		if snaps[i].VolumeID == snaps[j].VolumeID {
			return snaps[i].SequenceNumber < snaps[j].SequenceNumber
		}
		return snaps[i].CreatedAt.Before(snaps[j].CreatedAt)
	})
	return snaps, nil
}

// CheckSnapshotDeletable returns nil if DeleteSnapshot(id) would currently succeed.
func (s *BoltStore) CheckSnapshotDeletable(id string) error {
	return s.db.View(func(tx *bolt.Tx) error {
		_, err := checkSnapshotDeletableTx(tx, id)
		return err
	})
}

func checkSnapshotDeletableTx(tx *bolt.Tx, id string) (*Snapshot, error) {
	var snap Snapshot
	if err := getJSON(tx.Bucket(bucketSnapshots), []byte(id), &snap); err != nil {
		return nil, err
	}
	// Ensure no cloned volume depends on this snapshot.
	err := tx.Bucket(bucketVolumes).ForEach(func(_, v []byte) error {
		var vol Volume
		if err := json.Unmarshal(v, &vol); err != nil {
			return err
		}
		if vol.ParentSnapshotID == id {
			return fmt.Errorf("%w: snapshot %s is parent of cloned volume %s", ErrInUse, id, vol.ID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// DeleteSnapshot deletes a Snapshot if no cloned Volume depends on it, and stitches
// any child Snapshot's ParentSnapshotID to preserve CBT lineage continuity.
func (s *BoltStore) DeleteSnapshot(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		snapsB := tx.Bucket(bucketSnapshots)
		snap, err := checkSnapshotDeletableTx(tx, id)
		if err != nil {
			return err
		}

		// Stitch child snapshots whose ParentSnapshotID points to this snapshot.
		var childrenToUpdate []*Snapshot
		err = snapsB.ForEach(func(_, v []byte) error {
			var s Snapshot
			if err := json.Unmarshal(v, &s); err != nil {
				return err
			}
			if s.ParentSnapshotID == id {
				s.ParentSnapshotID = snap.ParentSnapshotID
				childrenToUpdate = append(childrenToUpdate, &s)
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, child := range childrenToUpdate {
			if err := putJSON(snapsB, []byte(child.ID), child); err != nil {
				return err
			}
		}

		return snapsB.Delete([]byte(id))
	})
}

// CreateVolumeGroupSnapshot persists a consistent group of snapshots.
func (s *BoltStore) CreateVolumeGroupSnapshot(vgs *VolumeGroupSnapshot) error {
	if vgs == nil || vgs.ID == "" || vgs.Name == "" || len(vgs.VolumeIDs) == 0 {
		return fmt.Errorf("%w: group snapshot id, name, and volume_ids are required", ErrInvalidArgument)
	}
	cp := *vgs
	cp.VolumeIDs = append([]string(nil), vgs.VolumeIDs...)
	cp.SnapshotIDs = append([]string(nil), vgs.SnapshotIDs...)
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVolumeGroupSnapshots)
		if b.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: volume group snapshot id %s", ErrAlreadyExists, cp.ID)
		}
		err := b.ForEach(func(_, v []byte) error {
			var existing VolumeGroupSnapshot
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.Name == cp.Name {
				return fmt.Errorf("%w: volume group snapshot %s", ErrAlreadyExists, cp.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, snapID := range cp.SnapshotIDs {
			var snap Snapshot
			if err := getJSON(tx.Bucket(bucketSnapshots), []byte(snapID), &snap); err != nil {
				return fmt.Errorf("snapshot %s: %w", snapID, err)
			}
		}
		if err := putJSON(b, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*vgs = cp
		return nil
	})
}

// GetVolumeGroupSnapshot retrieves a VolumeGroupSnapshot by ID.
func (s *BoltStore) GetVolumeGroupSnapshot(id string) (*VolumeGroupSnapshot, error) {
	var vgs VolumeGroupSnapshot
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketVolumeGroupSnapshots), []byte(id), &vgs)
	})
	if err != nil {
		return nil, err
	}
	return &vgs, nil
}

// GetVolumeGroupSnapshotByName retrieves a VolumeGroupSnapshot by Name.
func (s *BoltStore) GetVolumeGroupSnapshotByName(name string) (*VolumeGroupSnapshot, error) {
	var found *VolumeGroupSnapshot
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketVolumeGroupSnapshots), name, func(x *VolumeGroupSnapshot) bool {
			return x.Name == name
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, fmt.Errorf("%w: volume group snapshot %s", ErrNotFound, name)
	}
	return found, nil
}

// ListVolumeGroupSnapshots returns all VolumeGroupSnapshots ordered by CreatedAt.
func (s *BoltStore) ListVolumeGroupSnapshots() ([]*VolumeGroupSnapshot, error) {
	var out []*VolumeGroupSnapshot
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketVolumeGroupSnapshots).ForEach(func(_, v []byte) error {
			var vgs VolumeGroupSnapshot
			if err := json.Unmarshal(v, &vgs); err != nil {
				return err
			}
			out = append(out, &vgs)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

// DeleteVolumeGroupSnapshot removes a VolumeGroupSnapshot record by ID.
func (s *BoltStore) DeleteVolumeGroupSnapshot(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVolumeGroupSnapshots)
		if b.Get([]byte(id)) == nil {
			return fmt.Errorf("%w: volume group snapshot %s", ErrNotFound, id)
		}
		return b.Delete([]byte(id))
	})
}

// CreatePortal creates a new network Portal listener definition.
func (s *BoltStore) CreatePortal(portal *Portal) error {
	if portal == nil || portal.ID == "" || portal.Name == "" || portal.IPAddress == "" || portal.Port == 0 {
		return fmt.Errorf("%w: portal id, name, ip_address, and port are required", ErrInvalidArgument)
	}
	cp := *portal
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPortals)
		if b.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: portal id %s", ErrAlreadyExists, cp.ID)
		}
		err := b.ForEach(func(_, v []byte) error {
			var existing Portal
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.Name == cp.Name {
				return fmt.Errorf("%w: portal name %s", ErrAlreadyExists, cp.Name)
			}
			if existing.Protocol == cp.Protocol && existing.IPAddress == cp.IPAddress && existing.Port == cp.Port {
				return fmt.Errorf("%w: portal %s:%d (%s)", ErrAlreadyExists, cp.IPAddress, cp.Port, cp.Protocol)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := putJSON(b, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*portal = cp
		return nil
	})
}

// GetPortal retrieves a Portal by ID.
func (s *BoltStore) GetPortal(id string) (*Portal, error) {
	var portal Portal
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketPortals), []byte(id), &portal)
	})
	if err != nil {
		return nil, err
	}
	return &portal, nil
}

// GetPortalByName retrieves a Portal by Name.
func (s *BoltStore) GetPortalByName(name string) (*Portal, error) {
	var found *Portal
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketPortals), name, func(x *Portal) bool {
			return x.Name == name
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrNotFound
	}
	return found, nil
}

// ListPortals returns all Portals, optionally filtered by protocol.
func (s *BoltStore) ListPortals(protocolFilter ExportProtocol) ([]*Portal, error) {
	var portals []*Portal
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPortals)
		return b.ForEach(func(_, v []byte) error {
			var p Portal
			if err := json.Unmarshal(v, &p); err != nil {
				return err
			}
			if protocolFilter == "" || protocolFilter == ExportProtocolUnspecified || p.Protocol == protocolFilter {
				portals = append(portals, &p)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(portals, func(i, j int) bool {
		return portals[i].CreatedAt.Before(portals[j].CreatedAt)
	})
	return portals, nil
}

// DeletePortal deletes a Portal if no Export references it.
func (s *BoltStore) DeletePortal(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		portalsB := tx.Bucket(bucketPortals)
		if portalsB.Get([]byte(id)) == nil {
			return ErrNotFound
		}

		expsB := tx.Bucket(bucketExports)
		err := expsB.ForEach(func(_, v []byte) error {
			var exp Export
			if err := json.Unmarshal(v, &exp); err != nil {
				return err
			}
			if slices.Contains(exp.PortalIDs, id) {
				return fmt.Errorf("%w: portal %s is used by export %s", ErrInUse, id, exp.ID)
			}
			return nil
		})
		if err != nil {
			return err
		}

		return portalsB.Delete([]byte(id))
	})
}

// CreateHost registers a SAN initiator Host record.
func (s *BoltStore) CreateHost(host *Host) error {
	if host == nil || host.ID == "" || host.Name == "" {
		return fmt.Errorf("%w: host id and name are required", ErrInvalidArgument)
	}
	cp := *host
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketHosts)
		if b.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: host id %s", ErrAlreadyExists, cp.ID)
		}
		err := b.ForEach(func(_, v []byte) error {
			var existing Host
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.Name == cp.Name {
				return fmt.Errorf("%w: host name %s", ErrAlreadyExists, cp.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := putJSON(b, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*host = cp
		return nil
	})
}

// GetHost retrieves a Host by ID.
func (s *BoltStore) GetHost(id string) (*Host, error) {
	var host Host
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketHosts), []byte(id), &host)
	})
	if err != nil {
		return nil, err
	}
	return &host, nil
}

// GetHostByName retrieves a Host by Name.
func (s *BoltStore) GetHostByName(name string) (*Host, error) {
	var found *Host
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketHosts), name, func(x *Host) bool {
			return x.Name == name
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrNotFound
	}
	return found, nil
}

// ListHosts returns all registered Hosts ordered by CreatedAt.
func (s *BoltStore) ListHosts() ([]*Host, error) {
	var hosts []*Host
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketHosts)
		return b.ForEach(func(_, v []byte) error {
			var h Host
			if err := json.Unmarshal(v, &h); err != nil {
				return err
			}
			hosts = append(hosts, &h)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(hosts, func(i, j int) bool {
		return hosts[i].CreatedAt.Before(hosts[j].CreatedAt)
	})
	return hosts, nil
}

// DeleteHost deletes a Host if no InitiatorGroup references it.
func (s *BoltStore) DeleteHost(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		hostsB := tx.Bucket(bucketHosts)
		if hostsB.Get([]byte(id)) == nil {
			return ErrNotFound
		}
		groupsB := tx.Bucket(bucketInitiatorGroups)
		err := groupsB.ForEach(func(_, v []byte) error {
			var g InitiatorGroup
			if err := json.Unmarshal(v, &g); err != nil {
				return err
			}
			if slices.Contains(g.HostIDs, id) {
				return fmt.Errorf("%w: host %s is used by initiator group %s", ErrInUse, id, g.ID)
			}
			return nil
		})
		if err != nil {
			return err
		}
		return hostsB.Delete([]byte(id))
	})
}

// CreateInitiatorGroup creates a host InitiatorGroup ACL record.
func (s *BoltStore) CreateInitiatorGroup(group *InitiatorGroup) error {
	if group == nil || group.ID == "" || group.Name == "" {
		return fmt.Errorf("%w: initiator group id and name are required", ErrInvalidArgument)
	}
	cp := *group
	cp.HostIDs = slices.Clone(group.HostIDs)
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		hostsB := tx.Bucket(bucketHosts)
		for _, hid := range cp.HostIDs {
			if hostsB.Get([]byte(hid)) == nil {
				return fmt.Errorf("%w: host %s not found", ErrNotFound, hid)
			}
		}
		b := tx.Bucket(bucketInitiatorGroups)
		if b.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: initiator group id %s", ErrAlreadyExists, cp.ID)
		}
		err := b.ForEach(func(_, v []byte) error {
			var existing InitiatorGroup
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.Name == cp.Name {
				return fmt.Errorf("%w: initiator group name %s", ErrAlreadyExists, cp.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if err := putJSON(b, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*group = cp
		return nil
	})
}

// GetInitiatorGroup retrieves an InitiatorGroup by ID.
func (s *BoltStore) GetInitiatorGroup(id string) (*InitiatorGroup, error) {
	var group InitiatorGroup
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketInitiatorGroups), []byte(id), &group)
	})
	if err != nil {
		return nil, err
	}
	return &group, nil
}

// GetInitiatorGroupByName retrieves an InitiatorGroup by Name.
func (s *BoltStore) GetInitiatorGroupByName(name string) (*InitiatorGroup, error) {
	var found *InitiatorGroup
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketInitiatorGroups), name, func(x *InitiatorGroup) bool {
			return x.Name == name
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrNotFound
	}
	return found, nil
}

// ListInitiatorGroups returns all InitiatorGroups ordered by CreatedAt.
func (s *BoltStore) ListInitiatorGroups() ([]*InitiatorGroup, error) {
	var groups []*InitiatorGroup
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketInitiatorGroups)
		return b.ForEach(func(_, v []byte) error {
			var g InitiatorGroup
			if err := json.Unmarshal(v, &g); err != nil {
				return err
			}
			groups = append(groups, &g)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(groups, func(i, j int) bool {
		return groups[i].CreatedAt.Before(groups[j].CreatedAt)
	})
	return groups, nil
}

// DeleteInitiatorGroup deletes an InitiatorGroup if no Export references it.
func (s *BoltStore) DeleteInitiatorGroup(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		groupsB := tx.Bucket(bucketInitiatorGroups)
		if groupsB.Get([]byte(id)) == nil {
			return ErrNotFound
		}

		expsB := tx.Bucket(bucketExports)
		err := expsB.ForEach(func(_, v []byte) error {
			var exp Export
			if err := json.Unmarshal(v, &exp); err != nil {
				return err
			}
			if slices.Contains(exp.InitiatorGroupIDs, id) {
				return fmt.Errorf("%w: initiator group %s is used by export %s", ErrInUse, id, exp.ID)
			}
			return nil
		})
		if err != nil {
			return err
		}

		return groupsB.Delete([]byte(id))
	})
}

// CreateExport creates a SAN Export and atomically transitions the backing Volume's
// AttachmentState to BLOCK_EXPORT (rejecting if the Volume is attached as a FILESYSTEM).
func (s *BoltStore) CreateExport(exp *Export) error {
	if exp == nil || exp.ID == "" || exp.Name == "" || exp.VolumeID == "" || exp.Protocol == "" {
		return fmt.Errorf("%w: export id, name, volume_id, and protocol are required", ErrInvalidArgument)
	}
	cp := *exp
	cp.PortalIDs = slices.Clone(exp.PortalIDs)
	cp.InitiatorGroupIDs = slices.Clone(exp.InitiatorGroupIDs)
	if cp.HealthStatus == "" || cp.HealthStatus == HealthStatusUnspecified {
		cp.HealthStatus = HealthStatusOnline
	}
	if (cp.Protocol == ExportProtocolNVMeoFTCP || cp.Protocol == ExportProtocolNVMeoFRDMA) &&
		(cp.AnaState == "" || cp.AnaState == AnaStateUnspecified) {
		cp.AnaState = AnaStateOptimized
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}

	return s.db.Update(func(tx *bolt.Tx) error {
		volsB := tx.Bucket(bucketVolumes)
		var vol Volume
		if err := getJSON(volsB, []byte(cp.VolumeID), &vol); err != nil {
			return fmt.Errorf("volume %s: %w", cp.VolumeID, err)
		}
		if vol.Deleted() {
			return errVolumeDeleted(&vol)
		}
		if vol.AttachmentState == AttachmentStateFilesystem {
			return fmt.Errorf("%w: volume %s is attached to a local filesystem", ErrAttachmentConflict, cp.VolumeID)
		}

		// Validate all referenced Portals exist.
		portalsB := tx.Bucket(bucketPortals)
		for _, pid := range cp.PortalIDs {
			if portalsB.Get([]byte(pid)) == nil {
				return fmt.Errorf("portal %s: %w", pid, ErrNotFound)
			}
		}

		// Validate all referenced InitiatorGroups exist.
		groupsB := tx.Bucket(bucketInitiatorGroups)
		for _, gid := range cp.InitiatorGroupIDs {
			if groupsB.Get([]byte(gid)) == nil {
				return fmt.Errorf("initiator group %s: %w", gid, ErrNotFound)
			}
		}

		expsB := tx.Bucket(bucketExports)
		if expsB.Get([]byte(cp.ID)) != nil {
			return fmt.Errorf("%w: export id %s", ErrAlreadyExists, cp.ID)
		}
		err := expsB.ForEach(func(_, v []byte) error {
			var existing Export
			if err := json.Unmarshal(v, &existing); err != nil {
				return err
			}
			if existing.Name == cp.Name {
				return fmt.Errorf("%w: export name %s", ErrAlreadyExists, cp.Name)
			}
			return nil
		})
		if err != nil {
			return err
		}

		// Transition volume attachment state to BLOCK_EXPORT.
		if vol.AttachmentState != AttachmentStateBlockExport {
			vol.AttachmentState = AttachmentStateBlockExport
			if err := putJSON(volsB, []byte(vol.ID), &vol); err != nil {
				return err
			}
		}

		if err := putJSON(expsB, []byte(cp.ID), &cp); err != nil {
			return err
		}
		*exp = cp
		return nil
	})
}

// GetExport retrieves an Export by ID.
func (s *BoltStore) GetExport(id string) (*Export, error) {
	var exp Export
	err := s.db.View(func(tx *bolt.Tx) error {
		return getJSON(tx.Bucket(bucketExports), []byte(id), &exp)
	})
	if err != nil {
		return nil, err
	}
	return &exp, nil
}

// GetExportByName retrieves an Export by Name.
func (s *BoltStore) GetExportByName(name string) (*Export, error) {
	var found *Export
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		found, err = findByName(tx.Bucket(bucketExports), name, func(x *Export) bool {
			return x.Name == name
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, ErrNotFound
	}
	return found, nil
}

// ListExports returns all Exports, optionally filtered by VolumeID and/or ExportProtocol.
func (s *BoltStore) ListExports(volumeID string, protocolFilter ExportProtocol) ([]*Export, error) {
	var exps []*Export
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketExports)
		return b.ForEach(func(_, v []byte) error {
			var exp Export
			if err := json.Unmarshal(v, &exp); err != nil {
				return err
			}
			if (volumeID == "" || exp.VolumeID == volumeID) &&
				(protocolFilter == "" || protocolFilter == ExportProtocolUnspecified || exp.Protocol == protocolFilter) {
				exps = append(exps, &exp)
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(exps, func(i, j int) bool {
		return exps[i].CreatedAt.Before(exps[j].CreatedAt)
	})
	return exps, nil
}

// DeleteExport deletes an Export and transitions its backing Volume back to UNATTACHED
// if no other Exports remain for that Volume.
func (s *BoltStore) DeleteExport(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		expsB := tx.Bucket(bucketExports)
		var exp Export
		if err := getJSON(expsB, []byte(id), &exp); err != nil {
			return err
		}

		if err := expsB.Delete([]byte(id)); err != nil {
			return err
		}

		// Check whether any other export still references exp.VolumeID (the first one settles it;
		// records without the volume's ID in their bytes can't, so they aren't decoded).
		stillExported := false
		volID, err := json.Marshal(exp.VolumeID)
		if err != nil {
			return err
		}
		c := expsB.Cursor()
		for k, v := c.First(); k != nil && !stillExported; k, v = c.Next() {
			if !bytes.Contains(v, volID) {
				continue
			}
			var other Export
			if err := json.Unmarshal(v, &other); err != nil {
				return err
			}
			stillExported = other.VolumeID == exp.VolumeID
		}

		if !stillExported {
			volsB := tx.Bucket(bucketVolumes)
			var vol Volume
			if err := getJSON(volsB, []byte(exp.VolumeID), &vol); err == nil {
				if vol.AttachmentState == AttachmentStateBlockExport {
					vol.AttachmentState = AttachmentStateUnattached
					if err := putJSON(volsB, []byte(vol.ID), &vol); err != nil {
						return err
					}
				}
			}
		}

		return nil
	})
}

func putJSON(b *bolt.Bucket, key []byte, val any) error {
	data, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("marshal json: %w", err)
	}
	return b.Put(key, data)
}

func getJSON(b *bolt.Bucket, key []byte, dest any) error {
	data := b.Get(key)
	if data == nil {
		return ErrNotFound
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return fmt.Errorf("unmarshal json: %w", err)
	}
	return nil
}

// UpdateSpaceUsage records how much volumes and snapshots (by ID) hold, in one transaction.
func (s *BoltStore) UpdateSpaceUsage(volumes, snapshots map[string]uint64) error {
	if len(volumes)+len(snapshots) == 0 {
		return nil
	}
	err := s.db.Update(func(tx *bolt.Tx) error {
		changed := false
		for _, kind := range []struct {
			bucket []byte
			held   map[string]uint64
		}{{bucketVolumes, volumes}, {bucketSnapshots, snapshots}} {
			b := tx.Bucket(kind.bucket)
			for id, n := range kind.held {
				var rec struct {
					v Volume
					s Snapshot
				}
				var dst any = &rec.v
				held := &rec.v.AllocatedBytes
				if bytes.Equal(kind.bucket, bucketSnapshots) {
					dst, held = &rec.s, &rec.s.AllocatedBytes
				}
				if err := getJSON(b, []byte(id), dst); errors.Is(err, ErrNotFound) {
					continue // deleted meanwhile
				} else if err != nil {
					return err
				}
				if *held == n {
					continue
				}
				*held = n
				if err := putJSON(b, []byte(id), dst); err != nil {
					return err
				}
				changed = true
			}
		}
		if !changed {
			return ErrSkipWrite
		}
		return nil
	})
	if errors.Is(err, ErrSkipWrite) {
		return nil
	}
	return err
}
