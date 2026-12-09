package store

import (
	"errors"
	"time"
)

var (
	// ErrNotFound is returned when a requested resource does not exist in the store.
	ErrNotFound = errors.New("resource not found")
	// ErrAlreadyExists is returned when creating a resource that violates an ID or name uniqueness constraint.
	ErrAlreadyExists = errors.New("resource already exists")
	// ErrInUse is returned when attempting to delete or release a resource that has active dependents.
	ErrInUse = errors.New("resource is in use by dependent resources")
	// ErrInvalidArgument is returned when required resource fields are missing or invalid.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrBootDeviceProtected is returned when attempting to claim or modify a disk marked as a boot device.
	ErrBootDeviceProtected = errors.New("boot device is protected and cannot be claimed or modified")
	// ErrSkipWrite may be returned by a Mutate* callback to indicate that nothing changed
	// and the record should not be rewritten. Mutate* then returns the current record and nil.
	ErrSkipWrite = errors.New("skip write")
	// ErrAttachmentConflict is returned when a volume's attachment state conflicts with the requested operation.
	ErrAttachmentConflict = errors.New("volume attachment state conflict")
)

// Store defines the transactional persistence interface for velod desired and observed state.
type Store interface {
	// Lifecycle
	Close() error
	// Revision identifies the store's state: it changes with every committed write and with
	// nothing else, so an unchanged revision means nothing was written in between.
	Revision() (uint64, error)

	// Intents: multi-step changes begun and not finished (intents.go).
	PutIntent(in *Intent) error
	DeleteIntent(id string) error
	ListIntents() ([]*Intent, error)

	// System & Auth
	GetSystemConfig() (*SystemConfig, error)
	SaveSystemConfig(cfg *SystemConfig) error
	GetAdminUser(username string) (*AdminUser, error)
	SaveAdminUser(user *AdminUser) error
	ListUsers() ([]*AdminUser, error)
	DeleteUser(username string) error
	CreateApiToken(token *ApiToken) error
	GetApiToken(id string) (*ApiToken, error)
	UpdateApiTokenLastUsed(id string, lastUsed time.Time) error
	ListApiTokens() ([]*ApiToken, error)
	DeleteApiToken(id string) error

	// Disks
	UpsertDisk(disk *Disk) error
	SyncDiscoveredDisk(disk *Disk) error
	GetDisk(id string) (*Disk, error)
	UpdateSpaceUsage(volumes, snapshots map[string]uint64) error
	ListDisks() ([]*Disk, error)
	// MutateDisk atomically applies fn to the current Disk record inside one transaction.
	MutateDisk(id string, fn func(*Disk) error) (*Disk, error)
	ClaimDisk(id string, driverState DiskDriverState, handle string) (*Disk, error)
	ReleaseDisk(id string) (*Disk, error)
	DeleteDisk(id string) error

	// Pools
	CreatePool(pool *Pool) error
	GetPool(id string) (*Pool, error)
	GetPoolByName(name string) (*Pool, error)
	// MutatePool atomically applies fn to the current Pool record inside one transaction.
	MutatePool(id string, fn func(*Pool) error) (*Pool, error)
	// CheckPoolDeletable returns nil if DeletePool(id) would currently succeed.
	CheckPoolDeletable(id string) error
	ListPools() ([]*Pool, error)
	DeletePool(id string) error
	// ReplacePoolMember puts a disk into a RAID slot as REBUILDING; the slot's previous disk
	// becomes detached (bound to the pool until released).
	ReplacePoolMember(poolID string, slot int, newDiskID string) (*Pool, error)
	// ReleasePoolDisk unbinds a detached disk from its pool.
	ReleasePoolDisk(poolID, diskID string) (*Pool, error)
	// RelinkPoolMember moves a member to the record of the same disk under a new ID, and
	// records the move (Pool.LastMove) at the given time.
	RelinkPoolMember(poolID, oldDiskID, newDiskID string, at time.Time) (*Pool, error)
	// AddPoolArray / RemovePoolArray record (undo) another array of a pool (L-7).
	AddPoolArray(poolID, array string, diskIDs []string) (*Pool, error)
	RemovePoolArray(poolID, array string) (*Pool, error)
	GetSettings() (*Settings, error)
	SaveSettings(st *Settings) error
	// GetScrubRecord returns a pool's scrub record (ErrNotFound if it was never scrubbed).
	GetScrubRecord(poolID string) (*ScrubRecord, error)
	// MutateScrubRecord applies fn to a pool's scrub record (a new one if none exists) in one
	// transaction; ErrNotFound if the pool doesn't exist.
	MutateScrubRecord(poolID string, fn func(*ScrubRecord) error) (*ScrubRecord, error)

	// Volumes
	CreateVolume(vol *Volume) error
	GetVolume(id string) (*Volume, error)
	GetVolumeByName(poolID, name string) (*Volume, error)
	// MutateVolume atomically applies fn to the current Volume record inside one transaction.
	MutateVolume(id string, fn func(*Volume) error) (*Volume, error)
	// CheckVolumeDeletable returns nil if DeleteVolume(id) would currently succeed.
	CheckVolumeDeletable(id string) error
	SetVolumeAttachmentState(id string, state AttachmentState) (*Volume, error)
	ListVolumes(poolID string) ([]*Volume, error)
	DeleteVolume(id string) error
	// TrashVolume marks a volume deleted but keeps it (and its data) until purgeAt.
	TrashVolume(id string, now, purgeAt time.Time, by string) (*Volume, error)
	// RestoreVolume undoes TrashVolume, optionally under a new name.
	RestoreVolume(id, newName string) (*Volume, error)
	// DeferSnapshotDelete marks a snapshot deleted but keeps it, until purgeAt and while
	// clones depend on it (true); false means there is nothing to wait for and the caller
	// deletes it now.
	DeferSnapshotDelete(id string, now, purgeAt time.Time, by string) (bool, error)
	// StartSnapshotPurge marks a deleted snapshot as being purged (ErrNotDue before its
	// retention ends by due, ErrInUse while clones depend on it).
	StartSnapshotPurge(id string, due time.Time) (*Snapshot, error)
	// RestoreSnapshot undoes a deferred delete, optionally under a new name.
	RestoreSnapshot(id, newName string) (*Snapshot, error)

	// Snapshots
	CreateSnapshot(snap *Snapshot) error
	GetSnapshot(id string) (*Snapshot, error)
	GetSnapshotByName(volumeID, name string) (*Snapshot, error)
	ListSnapshots(poolID, volumeID string) ([]*Snapshot, error)
	// MutateSnapshot atomically applies fn to the current Snapshot record.
	MutateSnapshot(id string, fn func(*Snapshot) error) (*Snapshot, error)
	DeleteSnapshot(id string) error
	// CheckSnapshotDeletable returns nil if DeleteSnapshot(id) would currently succeed.
	CheckSnapshotDeletable(id string) error

	// Volume Group Snapshots (Consistency Groups)
	CreateVolumeGroupSnapshot(vgs *VolumeGroupSnapshot) error
	GetVolumeGroupSnapshot(id string) (*VolumeGroupSnapshot, error)
	GetVolumeGroupSnapshotByName(name string) (*VolumeGroupSnapshot, error)
	ListVolumeGroupSnapshots() ([]*VolumeGroupSnapshot, error)
	DeleteVolumeGroupSnapshot(id string) error

	// Portals
	CreatePortal(portal *Portal) error
	GetPortal(id string) (*Portal, error)
	GetPortalByName(name string) (*Portal, error)
	ListPortals(protocolFilter ExportProtocol) ([]*Portal, error)
	DeletePortal(id string) error

	// Hosts
	CreateHost(host *Host) error
	GetHost(id string) (*Host, error)
	GetHostByName(name string) (*Host, error)
	ListHosts() ([]*Host, error)
	// MutateHost atomically applies fn to the Host record (its name can't change).
	MutateHost(id string, fn func(*Host) error) (*Host, error)
	DeleteHost(id string) error

	// InitiatorGroups
	CreateInitiatorGroup(group *InitiatorGroup) error
	GetInitiatorGroup(id string) (*InitiatorGroup, error)
	GetInitiatorGroupByName(name string) (*InitiatorGroup, error)
	ListInitiatorGroups() ([]*InitiatorGroup, error)
	DeleteInitiatorGroup(id string) error
	// MutateInitiatorGroup atomically applies fn to the InitiatorGroup record.
	MutateInitiatorGroup(id string, fn func(*InitiatorGroup) error) (*InitiatorGroup, error)

	// Exports
	CreateExport(exp *Export) error
	GetExport(id string) (*Export, error)
	GetExportByName(name string) (*Export, error)
	// MutateExport atomically applies fn to the current Export record inside one transaction.
	MutateExport(id string, fn func(*Export) error) (*Export, error)
	ListExports(volumeID string, protocolFilter ExportProtocol) ([]*Export, error)
	DeleteExport(id string) error
}
