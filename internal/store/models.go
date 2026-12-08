package store

import (
	"encoding/json"
	"time"
)

// HealthStatus represents the operational health of a resource.
type HealthStatus string

const (
	HealthStatusUnspecified HealthStatus = "UNSPECIFIED"
	HealthStatusOnline      HealthStatus = "ONLINE"
	HealthStatusDegraded    HealthStatus = "DEGRADED"
	HealthStatusOffline     HealthStatus = "OFFLINE"
	HealthStatusFaulted     HealthStatus = "FAULTED"
	HealthStatusReconciling HealthStatus = "RECONCILING"
	// HealthStatusRebuilding: a pool is rebuilding a member; it serves I/O without full
	// redundancy until the rebuild completes.
	HealthStatusRebuilding HealthStatus = "REBUILDING"
	// HealthStatusUnavailable: a pool's RAID is waiting for a member that is missing (e.g. a
	// disk that failed while the appliance was down). It serves no I/O until the disk returns
	// or an operator starts it degraded.
	HealthStatusUnavailable HealthStatus = "UNAVAILABLE"
)

// GrowMinBytes is the least growth Pool.GrowableBytes reports.
const GrowMinBytes = 1 << 30

// MemberState is the state of one RAID slot of a pool.
type MemberState string

const (
	MemberStateActive     MemberState = "ACTIVE"     // in sync, serving I/O
	MemberStateRebuilding MemberState = "REBUILDING" // being rebuilt from the other members
	MemberStateFailed     MemberState = "FAILED"     // failed or removed while the pool ran; slot empty
	MemberStateMissing    MemberState = "MISSING"    // absent when the pool was assembled; slot empty
)

// PoolMember is one RAID slot of a pool. DiskID is the disk in the slot, or for an empty
// (FAILED/MISSING) slot the disk that was there, if known.
type PoolMember struct {
	// Slot numbers the pool's slots, across all its arrays (the first array's first).
	Slot int `json:"slot"`
	// Array is which of the pool's arrays the slot is in (PoolArrays): 0, the first, unless
	// arrays were added (L-7). Its slot within that array is its place among the array's.
	Array          int         `json:"array,omitempty"`
	DiskID         string      `json:"disk_id,omitempty"`
	State          MemberState `json:"state"`
	RebuildPercent uint32      `json:"rebuild_percent,omitempty"`
	// BadBlockBytes is the size of the bad blocks the data plane recorded on the member
	// (kernel data plane: md's bad-block log): ranges it couldn't read or rewrite, which the
	// pool serves from another copy, if it has one.
	BadBlockBytes uint64 `json:"bad_block_bytes,omitempty"`
	// NeedsReplacement: a write to the member failed and the data plane kept it in the RAID
	// (md records the range as a bad block and flags the disk for replacement). It still serves
	// I/O, so its State stays ACTIVE (or REBUILDING), but the disk should be replaced. Kept
	// (md forgets it at a restart) until another disk takes the slot or an admin clears it.
	NeedsReplacement bool `json:"needs_replacement,omitempty"`
}

// LostExtent is a range of a pool's data that no disk can supply, and what held it.
type LostExtent struct {
	// Kind: "volume" (VolumeID or SnapshotID, OffsetBytes within it), "thin-metadata" (the
	// thin pool's own: every volume's mappings), "pool-metadata" (the on-pool configuration
	// copy), "lvm-metadata", "other" (Name), "unlocated" (where isn't known).
	Kind        string `json:"kind"`
	VolumeID    string `json:"volume_id,omitempty"`
	SnapshotID  string `json:"snapshot_id,omitempty"`
	Name        string `json:"name,omitempty"`
	OffsetBytes uint64 `json:"offset_bytes"`
	LengthBytes uint64 `json:"length_bytes"`
}

// Settings holds operator-adjustable, node-wide settings.
type Settings struct {
	// RebuildMaxMBps limits RAID rebuild bandwidth (for every array); 0 means
	// unlimited.
	RebuildMaxMBps uint32 `json:"rebuild_max_mbps"`
	// VolumeRetentionHours is how long a deleted volume is kept (unexported, hidden, its data
	// intact) before the reconciler purges it; nil means DefaultVolumeRetention, 0 deletes at
	// once.
	VolumeRetentionHours *uint32 `json:"volume_retention_hours,omitempty"`
	// SnapshotRetentionHours is how long a deleted snapshot is kept (hidden, restorable)
	// before the reconciler purges it; nil or 0 deletes it at once (unless clones depend on it).
	SnapshotRetentionHours *uint32 `json:"snapshot_retention_hours,omitempty"`
	// MonitoringEnabled runs the built-in Prometheus and Alertmanager (docs/review-history.md P1-1).
	MonitoringEnabled bool `json:"monitoring_enabled,omitempty"`
	// OSUpgrade records the OS image velod last staged, so that after the reboot it can tell
	// whether the appliance actually booted it (docs/review-history.md P1-7). nil: nothing pending.
	OSUpgrade *OSUpgradeRecord `json:"os_upgrade,omitempty"`
	// Alerting configures where the built-in Alertmanager sends alerts and how the shipped
	// rules are tuned. Its secrets stay in this database (and its backups), never in the pools'
	// metadata copies, and the API never returns them.
	Alerting AlertingSettings `json:"alerting,omitempty"`
	// Scrub schedules the pools' background scrubs (docs/review-history.md P2-2).
	Scrub ScrubSettings `json:"scrub,omitempty"`
	// NetworkChange is a network change waiting for confirmation (docs/review-history.md P1-3),
	// kept so that a velod restarted during its window can still confirm or roll it back.
	// nil: none pending.
	NetworkChange *PendingNetworkChange `json:"network_change,omitempty"`
}

// PendingNetworkChange is what velod needs to finish a network change after a restart.
type PendingNetworkChange struct {
	ID        string `json:"id"`
	Interface string `json:"interface"`
	// Request is the API request that made the change (the server's type, kept as JSON).
	Request      json.RawMessage `json:"request"`
	DNS          []string        `json:"dns,omitempty"`
	OldAddresses []string        `json:"old_addresses,omitempty"`
	NewAddress   string          `json:"new_address,omitempty"`
	AppliedAt    time.Time       `json:"applied_at"`
	Deadline     time.Time       `json:"deadline"`
	By           string          `json:"by"`
	// Checkpoint is NetworkManager's checkpoint; BootID the kernel's boot ID when it was
	// taken (checkpoints don't survive a reboot, and their paths are reused after one).
	Checkpoint string `json:"checkpoint"`
	BootID     string `json:"boot_id"`
}

// ScrubSettings schedule the pools' background scrubs. Zero values mean the defaults.
type ScrubSettings struct {
	// Disabled turns the schedule off; scrubs can still be started by hand.
	Disabled bool `json:"disabled,omitempty"`
	// IntervalDays is how often each pool is scrubbed (default 30).
	IntervalDays uint32 `json:"interval_days,omitempty"`
	// WindowStartHour and WindowEndHour (0-23, appliance local time) bound when scheduled
	// scrubs run; a scrub still running at the end pauses and resumes in the next window. Equal
	// hours mean any time. nil: 1 and 6 (01:00-06:00).
	WindowStartHour *uint8 `json:"window_start_hour,omitempty"`
	WindowEndHour   *uint8 `json:"window_end_hour,omitempty"`
	// MaxMBps limits a scrub's read bandwidth per pool; nil means 200, 0 unlimited.
	MaxMBps *uint32 `json:"max_mb_per_sec,omitempty"`
}

// Scrub defaults.
const (
	DefaultScrubIntervalDays = 30
	DefaultScrubWindowStart  = 1
	DefaultScrubWindowEnd    = 6
	DefaultScrubMaxMBps      = 200
)

// Effective returns the settings with defaults filled in.
func (s ScrubSettings) Effective() ScrubSettings {
	out := s
	if out.IntervalDays == 0 {
		out.IntervalDays = DefaultScrubIntervalDays
	}
	if out.WindowStartHour == nil {
		v := uint8(DefaultScrubWindowStart)
		out.WindowStartHour = &v
	}
	if out.WindowEndHour == nil {
		v := uint8(DefaultScrubWindowEnd)
		out.WindowEndHour = &v
	}
	if out.MaxMBps == nil {
		v := uint32(DefaultScrubMaxMBps)
		out.MaxMBps = &v
	}
	return out
}

// InWindow reports whether t (local time) falls in the scrub window of effective settings.
func (s ScrubSettings) InWindow(t time.Time) bool {
	start, end, h := int(*s.WindowStartHour), int(*s.WindowEndHour), t.Hour()
	switch {
	case start == end:
		return true
	case start < end:
		return h >= start && h < end
	default: // across midnight
		return h >= start || h < end
	}
}

// ScrubState is the state of a pool's current or last scrub run.
type ScrubState string

const (
	ScrubRunning ScrubState = "RUNNING"
	// ScrubPaused: a run that will resume where it stopped (its window ended, velod or the appliance
	// restarted, a member was removed or a rebuild started).
	ScrubPaused    ScrubState = "PAUSED"
	ScrubCompleted ScrubState = "COMPLETED"
	ScrubStopped   ScrubState = "STOPPED" // stopped by an operator; the next run starts afresh
	ScrubFailed    ScrubState = "FAILED"
)

// ScrubCounts are what a scrub found, in blocks of the members' data area.
type ScrubCounts struct {
	// RepairedBlocks were unreadable on a member and rewritten from a good copy. md doesn't
	// count these apart: they are among its MismatchedBlocks, rewritten in a check too.
	RepairedBlocks uint64 `json:"repaired_blocks"`
	// MismatchedBlocks differed between members (or were unreadable on one, on md);
	// MismatchRepairedBlocks were rewritten.
	MismatchedBlocks       uint64 `json:"mismatched_blocks"`
	MismatchRepairedBlocks uint64 `json:"mismatch_repaired_blocks"`
	// UnrecoverableBlocks could be read from no member: data there is lost.
	UnrecoverableBlocks uint64 `json:"unrecoverable_blocks"`
	// WriteErrors are blocks a repair write failed on: md recorded them as bad on the member
	// (or failed it out of the RAID if its bad-block log was full).
	WriteErrors uint64 `json:"write_errors"`
}

// Add returns c + o.
func (c ScrubCounts) Add(o ScrubCounts) ScrubCounts {
	return ScrubCounts{
		RepairedBlocks:         c.RepairedBlocks + o.RepairedBlocks,
		MismatchedBlocks:       c.MismatchedBlocks + o.MismatchedBlocks,
		MismatchRepairedBlocks: c.MismatchRepairedBlocks + o.MismatchRepairedBlocks,
		UnrecoverableBlocks:    c.UnrecoverableBlocks + o.UnrecoverableBlocks,
		WriteErrors:            c.WriteErrors + o.WriteErrors,
	}
}

// ScrubRecord is a pool's current or last scrub run. A run can span several scrubs of the array
// ("segments"): each resumes at the offset the previous one reached.
type ScrubRecord struct {
	PoolID string     `json:"pool_id"`
	State  ScrubState `json:"state"`
	// Manual runs were started by an operator and ignore the schedule's window.
	Manual    bool      `json:"manual,omitempty"`
	Repair    bool      `json:"repair"`
	MaxMBps   uint32    `json:"max_mb_per_sec"`
	StartedAt time.Time `json:"started_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// FinishedAt is when the run completed, failed or was stopped.
	FinishedAt time.Time `json:"finished_at,omitzero"`
	// Array is which of the pool's arrays the run is at (store.PoolArrays): a run checks them
	// one after the other (L-7). Progress is the current array's.
	Array int `json:"array,omitempty"`
	// Progress, in blocks of the members' data area.
	OffsetBlocks uint64 `json:"offset_blocks"`
	TotalBlocks  uint64 `json:"total_blocks"`
	// SegmentStartBlocks is where the current scrub of the array started; Counts covers the finished
	// segments and Segment the current one.
	SegmentStartBlocks uint64      `json:"segment_start_blocks"`
	Counts             ScrubCounts `json:"counts"`
	Segment            ScrubCounts `json:"segment"`
	// Stopping is the state velod asked the scrub to stop into (PAUSED at the end of the
	// window, STOPPED by an operator); it takes effect once the data plane reports the scrub stopped.
	Stopping ScrubState `json:"stopping,omitempty"`
	// Note explains a pause, a stop or a failure.
	Note string `json:"note,omitempty"`
	// LastCompletedAt is when a run last covered the whole pool, and LastCompleted what it
	// found (kept while later runs are in progress).
	LastCompletedAt time.Time    `json:"last_completed_at,omitzero"`
	LastCompleted   *ScrubCounts `json:"last_completed,omitempty"`
}

// Total returns the counts of the whole run so far.
func (r *ScrubRecord) Total() ScrubCounts { return r.Counts.Add(r.Segment) }

// OSUpgradeRecord is an OS image staged (or a rollback queued) for the next boot.
type OSUpgradeRecord struct {
	Image    string    `json:"image"`
	Digest   string    `json:"digest"`
	StagedAt time.Time `json:"staged_at"`
	By       string    `json:"by"`
	// BootID is the kernel's boot ID when it was staged: a different one means the appliance
	// has rebooted since.
	BootID string `json:"boot_id"`
}

// AlertingSettings are the built-in Alertmanager's receivers and the rules' tuning.
type AlertingSettings struct {
	Email   *EmailReceiver   `json:"email,omitempty"`
	Webhook *WebhookReceiver `json:"webhook,omitempty"`
	// HeartbeatURL receives the always-firing watchdog alert every few minutes (a dead man's
	// switch service raises an alarm when it stops). Secret.
	HeartbeatURL string `json:"heartbeat_url,omitempty"`
	// Rules tunes shipped rules by alert name.
	Rules map[string]RuleSetting `json:"rules,omitempty"`
}

// EmailReceiver sends alerts by SMTP.
type EmailReceiver struct {
	To       []string `json:"to"`
	From     string   `json:"from"`
	SMTPHost string   `json:"smtp_host"`
	SMTPPort int      `json:"smtp_port"`
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"` // secret
	// RequireTLS refuses to send unless the server offers STARTTLS (port 465 uses TLS anyway).
	RequireTLS bool `json:"require_tls"`
	// MinSeverity is "warning" (default) or "critical".
	MinSeverity string `json:"min_severity,omitempty"`
}

// WebhookReceiver posts alerts in Alertmanager's webhook format.
type WebhookReceiver struct {
	URL         string `json:"url"` // secret: such URLs often embed a token
	MinSeverity string `json:"min_severity,omitempty"`
}

// RuleSetting tunes one shipped rule.
type RuleSetting struct {
	Disabled bool `json:"disabled,omitempty"`
	// For overrides how long the condition must hold ("5m", "1h"); empty keeps the default.
	For string `json:"for,omitempty"`
	// Threshold overrides the rule's tunable value, for the rules that have one.
	Threshold *float64 `json:"threshold,omitempty"`
}

// DiskType categorizes physical flash media tiers.
type DiskType string

const (
	DiskTypeUnspecified DiskType = "UNSPECIFIED"
	DiskTypeNVMe        DiskType = "NVME"
	DiskTypeSSD         DiskType = "SSD"
)

// DiskDriverState says whether a disk is on its kernel driver or on a userspace one (an NVMe
// drive bound to vfio-pci or uio, e.g. passed through to a VM).
type DiskDriverState string

const (
	DiskDriverStateUnspecified DiskDriverState = "UNSPECIFIED"
	DiskDriverStateKernel      DiskDriverState = "KERNEL"
	DiskDriverStateUserspace   DiskDriverState = "USERSPACE"
)

// RaidLevel enumerates the RAID levels of pools.
type RaidLevel string

const (
	RaidLevelUnspecified RaidLevel = "UNSPECIFIED"
	RaidLevel0           RaidLevel = "RAID0"
	RaidLevel1           RaidLevel = "RAID1"
	RaidLevel10          RaidLevel = "RAID10"
	RaidLevel5           RaidLevel = "RAID5" // single parity, with md's partial parity log (L-3)
	RaidLevel6           RaidLevel = "RAID6" // double parity
)

// CompressionAlgorithm names compression algorithms (not implemented: FilterPolicy).
type CompressionAlgorithm string

const (
	CompressionAlgorithmUnspecified CompressionAlgorithm = "UNSPECIFIED"
	CompressionAlgorithmLZ4         CompressionAlgorithm = "LZ4"
	CompressionAlgorithmDeflate     CompressionAlgorithm = "DEFLATE"
)

// AttachmentState enforces exclusive ownership of a Volume between SAN exports
// and Phase 2 local NAS filesystem attachment.
type AttachmentState string

const (
	AttachmentStateUnspecified AttachmentState = "UNSPECIFIED"
	AttachmentStateUnattached  AttachmentState = "UNATTACHED"
	AttachmentStateBlockExport AttachmentState = "BLOCK_EXPORT"
	AttachmentStateFilesystem  AttachmentState = "FILESYSTEM"
)

// ExportProtocol specifies the SAN fabric transport used to expose a Volume.
type ExportProtocol string

const (
	ExportProtocolUnspecified ExportProtocol = "UNSPECIFIED"
	ExportProtocolNVMeoFTCP   ExportProtocol = "NVMEOF_TCP"
	ExportProtocolNVMeoFRDMA  ExportProtocol = "NVMEOF_RDMA"
	ExportProtocolISCSI       ExportProtocol = "ISCSI"
)

// AnaState defines Asymmetric Namespace Access state for NVMe-oF multipath failover.
type AnaState string

const (
	AnaStateUnspecified  AnaState = "UNSPECIFIED"
	AnaStateOptimized    AnaState = "OPTIMIZED"
	AnaStateNonOptimized AnaState = "NON_OPTIMIZED"
	AnaStateInaccessible AnaState = "INACCESSIBLE"
)

// Role defines RBAC permission tiers for human sessions and service tokens.
type Role string

const (
	RoleUnspecified    Role = "UNSPECIFIED"
	RoleAdmin          Role = "ADMIN"
	RoleCSIProvisioner Role = "CSI_PROVISIONER"
	RoleReadOnly       Role = "READONLY"
)

// FilterPolicy asks for encryption or compression of a volume (refused: not implemented).
type FilterPolicy struct {
	EncryptionEnabled  bool                 `json:"encryption_enabled"`
	KeyID              string               `json:"key_id,omitempty"`
	CompressionEnabled bool                 `json:"compression_enabled"`
	CompressionAlgo    CompressionAlgorithm `json:"compression_algo,omitempty"`
}

// SmartHealth captures NVMe/SSD S.M.A.R.T. health telemetry.
type SmartHealth struct {
	TemperatureCelsius             int32  `json:"temperature_celsius"`
	AvailableSparePercent          uint32 `json:"available_spare_percent"`
	AvailableSpareThresholdPercent uint32 `json:"available_spare_threshold_percent"`
	PercentageUsed                 uint32 `json:"percentage_used"`
	DataUnitsRead                  uint64 `json:"data_units_read"`
	DataUnitsWritten               uint64 `json:"data_units_written"`
	MediaErrors                    uint64 `json:"media_errors"`
	PowerOnHours                   uint64 `json:"power_on_hours"`
	UnsafeShutdowns                uint64 `json:"unsafe_shutdowns"`
	CriticalWarning                bool   `json:"critical_warning"`
}

// Disk represents a physical NVMe drive or SATA/SAS SSD on the node.
type Disk struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Type             DiskType        `json:"type"`
	PCIAddress       string          `json:"pci_address,omitempty"`
	DevicePath       string          `json:"device_path,omitempty"`
	SerialNumber     string          `json:"serial_number"`
	Model            string          `json:"model"`
	FirmwareRevision string          `json:"firmware_revision"`
	NUMANode         int32           `json:"numa_node"`
	SizeBytes        uint64          `json:"size_bytes"`
	BlockSize        uint32          `json:"block_size"`
	DriverState      DiskDriverState `json:"driver_state"`
	IsBootDevice     bool            `json:"is_boot_device"`
	// Unsupported says why Velocor can't use the disk (set by the hardware scan, e.g. an NVMe
	// drive with several namespaces); such a disk is listed but can't be claimed.
	Unsupported  string       `json:"unsupported,omitempty"`
	Claimed      bool         `json:"claimed"`
	PoolID       string       `json:"pool_id,omitempty"`
	Handle       string       `json:"handle,omitempty"`
	HealthStatus HealthStatus `json:"health_status"`
	Smart        SmartHealth  `json:"smart"`
	// WriteCache is what the hardware reports (refreshed by every scan; the last known value is
	// kept when a scan can't read it).
	WriteCache WriteCacheState `json:"write_cache"`
	// PowerLossProtected is declared by an operator: there is no standard field for it, and
	// drives with power-loss protection usually still report a volatile write cache.
	PowerLossProtected bool `json:"power_loss_protected"`
	// WriteCachePolicy is the operator's choice; DISABLED makes velod switch the drive's
	// volatile write cache off and keep it off.
	WriteCachePolicy WriteCachePolicy `json:"write_cache_policy,omitempty"`
	// WriteCacheError says why the DISABLED policy couldn't be applied (the drive refused);
	// the disk is reported once in the durability warnings instead of on every pass.
	WriteCacheError string    `json:"write_cache_error,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// WriteCacheState is a disk's volatile write cache as reported by the hardware.
type WriteCacheState string

const (
	WriteCacheUnknown      WriteCacheState = ""              // not determined (yet)
	WriteCacheWriteBack    WriteCacheState = "WRITE_BACK"    // volatile cache present and in use
	WriteCacheWriteThrough WriteCacheState = "WRITE_THROUGH" // no volatile cache in use
)

// WriteCachePolicy is what Velocor does with a disk's volatile write cache.
type WriteCachePolicy string

const (
	WriteCachePolicyLeave    WriteCachePolicy = ""         // leave the drive's setting alone
	WriteCachePolicyDisabled WriteCachePolicy = "DISABLED" // turn it off and keep it off
)

// Durability says when a write the drive has acknowledged survives a power cut. It is
// information, not a warning: flushes and FUA writes reach the drives through md, dm, nvmet and
// LIO, and both targets tell hosts about a volatile cache, so a host's flushed writes are durable
// either way (docs/review-history.md, "Durability is information").
type Durability string

const (
	// DurabilityDurable: every acknowledged write is on durable media (no volatile write cache,
	// or the drive is declared power-loss protected).
	DurabilityDurable Durability = "DURABLE"
	// DurabilityVolatileCache: the drive caches writes in volatile memory and isn't declared
	// power-loss protected. Writes are durable once the host flushes them, as on any disk with a
	// write cache; writes it hasn't flushed yet can be lost on power failure.
	DurabilityVolatileCache Durability = "VOLATILE_CACHE"
	DurabilityUnknown       Durability = "UNKNOWN"
)

// Durability derives the disk's durability from its write cache and the operator's
// power-loss-protection declaration.
func (d *Disk) Durability() Durability {
	switch {
	case d.PowerLossProtected, d.WriteCache == WriteCacheWriteThrough:
		return DurabilityDurable
	case d.WriteCache == WriteCacheWriteBack:
		return DurabilityVolatileCache
	default:
		return DurabilityUnknown
	}
}

// MarshalJSON adds the derived "durability" to every JSON form of a Disk (API responses);
// it's recomputed on output, so a stored copy is never trusted.
func (d Disk) MarshalJSON() ([]byte, error) {
	type plain Disk
	return json.Marshal(struct {
		plain
		Durability Durability `json:"durability"`
	}{plain(d), d.Durability()})
}

// Pool aggregates one or more claimed Disks into an array with a thin pool on it.
type Pool struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	RaidLevel RaidLevel `json:"raid_level"`
	// DiskIDs are the disks in the pool's RAID slots (ACTIVE or REBUILDING), in slot order.
	DiskIDs []string `json:"disk_ids"`
	// Durability is the weakest of the member disks' (maintained by the reconciler):
	// VOLATILE_CACHE when any member caches writes until the host flushes them.
	Durability Durability `json:"durability,omitempty"`
	// Members is the state of every RAID slot (maintained by the reconciler from the data plane).
	Members []PoolMember `json:"members,omitempty"`
	// DetachedDiskIDs are disks that left the RAID (failed, removed or replaced) but stay
	// bound to the pool until an operator releases them, so they can't be reused by accident.
	DetachedDiskIDs []string `json:"detached_disk_ids,omitempty"`
	// LastMove is the last member that came back under a new disk ID and was relinked (moved
	// to another port or PCIe slot; docs/review-history.md P1-14).
	LastMove       *MemberMove `json:"last_move,omitempty"`
	StripSizeKB    uint32      `json:"strip_size_kb"`
	ChunkSizeBytes uint32      `json:"chunk_size_bytes"`
	ArrayName      string      `json:"array_name"`
	// MoreArrays are the arrays added to the pool after its first (docs/review-history.md L-7),
	// in the order they were added: each is another PV of the pool's volume group, of the same
	// RAID level, and the pool needs every one of them to run.
	MoreArrays     []string `json:"more_arrays,omitempty"`
	Device         string   `json:"device"`
	ThinPoolUUID   string   `json:"thin_pool_uuid"`
	ThinPoolName   string   `json:"thin_pool_name"`
	TotalBytes     uint64   `json:"total_bytes"`
	FreeBytes      uint64   `json:"free_bytes"`
	AllocatedBytes uint64   `json:"allocated_bytes"`
	// Space accounting (P0-2), maintained by the reconciler: CommittedBytes is every volume's
	// full size plus what snapshots hold; AvailableBytes is how much more the pool accepts.
	SpacePolicy    SpacePolicy `json:"space_policy"`
	CommittedBytes uint64      `json:"committed_bytes"`
	AvailableBytes uint64      `json:"available_bytes"`
	SpaceState     SpaceState  `json:"space_state,omitempty"`

	// UnreadableBytes is how much of the pool's array no member can supply: bad blocks
	// recorded on every copy (on the only one, for RAID0). The data there is lost.
	UnreadableBytes uint64 `json:"unreadable_bytes,omitempty"`
	// LostData is what the unreadable part held, where the data plane worked it out.
	LostData []LostExtent `json:"lost_data,omitempty"`
	// GrowableBytes is how much larger the pool's arrays can be made (POST .../grow): the disks
	// of one were all replaced by larger ones. Only from GrowMinBytes, so that a replacement a little
	// larger than its disk doesn't offer a growth of a few MiB.
	GrowableBytes uint64 `json:"growable_bytes,omitempty"`

	// On-pool metadata copy (P0-3): the velocor-meta volume and the last manifest written to it.
	// ThinMetadataBytes and ThinMetadataUsedBytes are the thin pool's own metadata (kernel data
	// plane): finite, and worse to fill than the data.
	ThinMetadataBytes     uint64       `json:"thin_metadata_bytes,omitempty"`
	ThinMetadataUsedBytes uint64       `json:"thin_metadata_used_bytes,omitempty"`
	MetaVolumeUUID        string       `json:"meta_volume_uuid,omitempty"`
	MetaGeneration        uint64       `json:"meta_generation,omitempty"`
	MetaHash              string       `json:"meta_hash,omitempty"`
	MetaWrittenAt         time.Time    `json:"meta_written_at,omitempty"`
	MetaError             string       `json:"meta_error,omitempty"`
	FilterPolicy          FilterPolicy `json:"filter_policy"`
	HealthStatus          HealthStatus `json:"health_status"`
	StatusMessage         string       `json:"status_message,omitempty"`
	CreatedAt             time.Time    `json:"created_at"`
}

// Volume represents a volume inside a Pool.
type Volume struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	PoolID           string            `json:"pool_id"`
	UUID             string            `json:"uuid"`
	Handle           string            `json:"handle"`
	Device           string            `json:"device"`
	SizeBytes        uint64            `json:"size_bytes"`
	AllocatedBytes   uint64            `json:"allocated_bytes"`
	ThinProvision    bool              `json:"thin_provision"`
	ReadOnly         bool              `json:"read_only"`
	ParentSnapshotID string            `json:"parent_snapshot_id,omitempty"`
	FilterPolicy     FilterPolicy      `json:"filter_policy"`
	AttachmentState  AttachmentState   `json:"attachment_state"`
	HealthStatus     HealthStatus      `json:"health_status"`
	StatusMessage    string            `json:"status_message,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	// DeletionProtection refuses deletion until an administrator turns it off.
	DeletionProtection bool `json:"deletion_protection,omitempty"`
	// DeletedAt is set while a deleted volume waits for its retention period to end: it is
	// hidden from the API and can't be exported, but its data is intact and it can be restored.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	// PurgeAt is when the reconciler deletes a deleted volume's data for good.
	PurgeAt *time.Time `json:"purge_at,omitempty"`
	// DeletedBy is the API subject that deleted the volume.
	DeletedBy string `json:"deleted_by,omitempty"`
	// Purging is set once the purge of a deleted volume has started; it can't be restored then.
	Purging bool `json:"purging,omitempty"`
}

// Deleted reports whether the volume is deleted and waiting to be purged.
func (v *Volume) Deleted() bool { return v.DeletedAt != nil }

// MemberMove records a pool member that the reconciler found under a new disk ID and relinked.
type MemberMove struct {
	Slot      int       `json:"slot"`
	OldDiskID string    `json:"old_disk_id"`
	NewDiskID string    `json:"new_disk_id"`
	Serial    string    `json:"serial,omitempty"`
	At        time.Time `json:"at"`
}

// Snapshot represents an immutable point-in-time copy of a volume.
type Snapshot struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	VolumeID         string    `json:"volume_id"`
	PoolID           string    `json:"pool_id"`
	UUID             string    `json:"uuid"`
	Handle           string    `json:"handle"`
	SizeBytes        uint64    `json:"size_bytes"`
	AllocatedBytes   uint64    `json:"allocated_bytes"`
	ParentSnapshotID string    `json:"parent_snapshot_id,omitempty"`
	SequenceNumber   uint64    `json:"sequence_number"`
	CreatedAt        time.Time `json:"created_at"`
	// DeletedAt is set when a snapshot was deleted but is kept: for the snapshot retention
	// period (PurgeAt), and while volumes cloned from it still depend on it (live ones, or
	// deleted ones waiting to be purged). It is hidden from the API, can be restored, and the
	// reconciler deletes it once both are over.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	DeletedBy string     `json:"deleted_by,omitempty"`
	// PurgeAt is the end of its retention period; nil: kept only for its clones.
	PurgeAt *time.Time `json:"purge_at,omitempty"`
	// Purging is set once its deletion has started: it can't be restored any more.
	Purging bool `json:"purging,omitempty"`
}

// Deleted reports whether the snapshot is deleted (and kept until it is purged).
func (s *Snapshot) Deleted() bool { return s.DeletedAt != nil }

// VolumeGroupSnapshot represents a point-in-time consistent group of snapshots across multiple volumes.
type VolumeGroupSnapshot struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	VolumeIDs   []string  `json:"volume_ids"`
	SnapshotIDs []string  `json:"snapshot_ids"`
	ReadyToUse  bool      `json:"ready_to_use"`
	CreatedAt   time.Time `json:"created_at"`
}

// Portal defines an IP/Port listener endpoint for NVMe-oF or iSCSI traffic.
type Portal struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Protocol  ExportProtocol `json:"protocol"`
	IPAddress string         `json:"ip_address"`
	Port      uint32         `json:"port"`
	CreatedAt time.Time      `json:"created_at"`
}

// Host represents a registered SAN initiator host (ESXi, Linux, Kubernetes worker)
// with its NVMe-oF Host NQN and/or iSCSI Initiator IQN.
type Host struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	HostNQN      string    `json:"host_nqn,omitempty"`
	InitiatorIQN string    `json:"initiator_iqn,omitempty"`
	IPAddress    string    `json:"ip_address,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

// InitiatorGroup defines host ACLs (registered Host IDs, NVMe-oF Host NQNs, iSCSI Initiator IQNs,
// CIDRs) and, optionally, the credentials its initiators must log in with.
//
// Authentication is optional: without credentials the group's initiators get in by name. With
// them, iSCSI initiators must pass CHAP (CHAPUser; MutualCHAPUser makes the target prove itself
// too) and NVMe hosts DH-HMAC-CHAP (NVMeAuth; a controller key makes it bidirectional). Secrets
// are sealed with the appliance's key (internal/secrets), never returned by the API, and left out
// of pool metadata copies: there the user names and NVMeAuth remain, so an import knows to ask
// for them again.
type InitiatorGroup struct {
	ID                        string   `json:"id"`
	Name                      string   `json:"name"`
	HostIDs                   []string `json:"host_ids,omitempty"`
	HostNQNs                  []string `json:"host_nqns,omitempty"`
	InitiatorIQNs             []string `json:"initiator_iqns,omitempty"`
	AllowedCIDRs              []string `json:"allowed_cidrs,omitempty"`
	CHAPUser                  string   `json:"chap_user,omitempty"`
	CHAPSecretEncrypted       []byte   `json:"chap_secret_encrypted,omitempty"`
	MutualCHAPUser            string   `json:"mutual_chap_user,omitempty"`
	MutualCHAPSecretEncrypted []byte   `json:"mutual_chap_secret_encrypted,omitempty"`
	NVMeAuth                  bool     `json:"nvme_auth,omitempty"`
	NVMeKeyEncrypted          []byte   `json:"nvme_dhchap_key_encrypted,omitempty"`
	NVMeCtrlKeyEncrypted      []byte   `json:"nvme_dhchap_ctrl_key_encrypted,omitempty"`
	// CredentialsTag is an API client's own note of which credentials it set (the CSI driver:
	// a keyed hash of its secrets), so it can tell a changed secret without reading one back.
	CredentialsTag string    `json:"credentials_tag,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// HasCredentials reports whether the group's initiators must authenticate.
func (g *InitiatorGroup) HasCredentials() bool { return g.CHAPUser != "" || g.NVMeAuth }

// MissingSecrets reports whether a credential is named without its secret (a group restored
// from a pool's metadata copy).
func (g *InitiatorGroup) MissingSecrets() bool {
	return (g.CHAPUser != "" && g.CHAPSecretEncrypted == nil) ||
		(g.MutualCHAPUser != "" && g.MutualCHAPSecretEncrypted == nil) ||
		(g.NVMeAuth && g.NVMeKeyEncrypted == nil)
}

// StripSecrets drops the sealed secrets, keeping what says they were there.
func (g *InitiatorGroup) StripSecrets() {
	g.CHAPSecretEncrypted, g.MutualCHAPSecretEncrypted = nil, nil
	g.NVMeKeyEncrypted, g.NVMeCtrlKeyEncrypted = nil, nil
	g.CredentialsTag = "" // the credentials it noted must be set again
}

// Export maps a Volume's Device to an NVMe-oF Subsystem/Namespace or iSCSI Target/LUN.
type Export struct {
	ID                string         `json:"id"`
	Name              string         `json:"name"`
	VolumeID          string         `json:"volume_id"`
	Protocol          ExportProtocol `json:"protocol"`
	SubsystemNQN      string         `json:"subsystem_nqn,omitempty"`
	NamespaceID       uint32         `json:"namespace_id,omitempty"`
	AnaState          AnaState       `json:"ana_state,omitempty"`
	TargetIQN         string         `json:"target_iqn,omitempty"`
	LUNID             uint32         `json:"lun_id,omitempty"`
	PortalIDs         []string       `json:"portal_ids"`
	InitiatorGroupIDs []string       `json:"initiator_group_ids,omitempty"`
	AllowAnyHost      bool           `json:"allow_any_host"`
	// NodeID is the CSI node this export was published to (empty for manually created exports).
	NodeID string `json:"node_id,omitempty"`
	// Shared marks a CSI export that several nodes use at once (ReadWriteMany / ReadOnlyMany raw
	// block, e.g. a KubeVirt VM disk during live migration). One shared export per volume;
	// NodeIDs lists the nodes it's published to, each allowed in through its initiator group.
	Shared  bool     `json:"shared,omitempty"`
	NodeIDs []string `json:"node_ids,omitempty"`
	// Disabled exports are not served (no target). A pool import restores an export
	// disabled when it can't be served as recorded (its portal addresses aren't on this
	// appliance, or its CHAP secrets must be set again); DisabledReason says why.
	Disabled       bool         `json:"disabled,omitempty"`
	DisabledReason string       `json:"disabled_reason,omitempty"`
	HealthStatus   HealthStatus `json:"health_status"`
	StatusMessage  string       `json:"status_message,omitempty"`
	CreatedAt      time.Time    `json:"created_at"`
}

// AdminUser stores local user credentials and RBAC role.
type AdminUser struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
	Role         Role   `json:"role,omitempty"`
	// SessionsValidAfter revokes every session JWT issued before it (password change,
	// role change, user deletion and re-creation).
	SessionsValidAfter time.Time `json:"sessions_valid_after,omitempty"`
	// MustChangePassword restricts the account to changing its password (bootstrap admin).
	MustChangePassword bool      `json:"must_change_password,omitempty"`
	CreatedAt          time.Time `json:"created_at,omitempty"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// ApiToken represents a scoped Personal/Service Access Token (velo_pat_...).
type ApiToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	TokenHash  string     `json:"token_hash"`
	Role       Role       `json:"role"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// SystemConfig stores node-wide persistent cryptographic and identity metadata.
type SystemConfig struct {
	NodeID        string    `json:"node_id"`
	JWTSecret     []byte    `json:"jwt_secret"`
	MasterKeySalt []byte    `json:"master_key_salt"`
	InitializedAt time.Time `json:"initialized_at"`
}
