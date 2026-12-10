// Package kernelplane is the Linux kernel implementation of dataplane.Plane
// (docs/design/kernel-dataplane.md): md RAID arrays, an LVM volume group with one thin pool per
// array, thin (or thick) LVs for volumes and snapshots, a dm-linear wrapper per volume, and the
// kernel's NVMe/TCP target (nvmet) and iSCSI target (LIO), all through internal/kernel.
//
// Handles, as velod stores them:
//   - a disk: a stable /dev/disk/by-path (NVMe) or by-id link to it (diskHandle);
//   - an array: its md name (DevRoot/md/<name>), Pool.ArrayName;
//   - a thin pool: its volume group, named Pool.ThinPoolName, with the VG's UUID;
//   - a volume or snapshot: the LV named by its velod ID in that VG, alias "vg/id", and a UUID
//     velod can use as the NVMe namespace UUID, kept in an LVM tag (LVM's own UUIDs aren't
//     RFC 4122);
//   - a volume's device: its wrapper, DevRoot/mapper/velocor-<id>, which the targets export.
package kernelplane

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/hardware"
	"github.com/velocor/velocor/internal/kernel"
	"github.com/velocor/velocor/internal/secrets"
	"github.com/velocor/velocor/internal/store"
)

const (
	// thinLV is the thin pool's LV name in each volume group.
	thinLV = "thin"
	// tagUUID prefixes the LVM tag holding a volume's or snapshot's velod UUID.
	tagUUID = "velocor.uuid."
	// tagSnapshot marks an LV as a snapshot (read-only to velod; clones don't carry it).
	tagSnapshot = "velocor.snapshot"
	// arrayPrefix is how velod names arrays (Pool.ArrayName): Settle assembles only these.
	arrayPrefix = "raid_"
	// dataPercent of an array's volume group goes to the thin pool's data; the rest holds the
	// pool's metadata (and LVM's spare copy), thick volumes and the on-pool metadata copy.
	dataPercent = 90
	// maxGroup is the most volumes one group snapshot takes.
	maxGroup = 64
)

// Plane is the kernel data plane.
type Plane struct {
	k  *kernel.Plane
	hw *hardware.Manager
	// MetadataGrowAt is how full (percent) a thin pool's metadata gets before GrowMetadata
	// doubles it.
	MetadataGrowAt float64
	// Secrets opens initiator groups' credentials for the targets; without it, exports whose
	// initiators must authenticate fail (and those without credentials work as ever).
	Secrets *secrets.Box
	// Logger gets what the plane notes beside its answers (velod's logger; nil: slog's default).
	Logger *slog.Logger
	// StateDir, if set, keeps the scrubs started (scrubs.json) across velod restarts; md itself
	// keeps only its last action. A directory cleared at boot (/run/velocor), as md's is.
	StateDir string

	// wrapMu is held while wrappers are created, changed, suspended or removed, so that a
	// reconciler pass (Settle) can't resume the volumes a group snapshot is holding, or put back
	// the wrapper of a volume being deleted.
	wrapMu sync.Mutex

	// targetMu is held while targets are set up or removed: exports share nvmet's ports (a new
	// one gets the next free ID, an unused one is removed) and a volume's iSCSI backstore.
	targetMu sync.Mutex

	mu sync.Mutex
	// waiting are arrays Settle found incomplete: md doesn't assemble an array with members
	// missing (without --run), so the plane keeps what it found until an operator starts it
	// degraded or the members come back.
	waiting map[string]kernel.ExaminedArray
	// handles are the disks' stable links by kernel name, for the kernel plane's InventoryTTL.
	handles   map[string]string
	handlesAt time.Time
	// nvme keeps each NVMe controller's SMART log and write-cache state for nvmeTTL.
	nvme map[string]nvmeState
	// examinedKey says which disks and arrays there were when Settle last looked for arrays to
	// assemble, at examinedAt.
	examinedKey string
	examinedAt  time.Time
	// scrubs are the scrubs started since velod started, by array: md keeps only the last
	// action, not where it began or whether it was stopped.
	scrubs map[string]*scrubRun
	// lost caches LostData by array, while its unreadable ranges stay the same.
	lost map[string]lostData
}

type scrubRun struct {
	Repair   bool   `json:"repair"`
	Start    uint64 `json:"start"`    // sectors
	Degraded int    `json:"degraded"` // the array's missing members when it started
	Last     uint64 `json:"last"`     // how far it was last seen (sectors)
	Stopped  bool   `json:"stopped"`  // StopScrub
	// Outcome is how it ended ("" while it runs), kept so that what happens to the array later
	// doesn't change it: dataplane.ScrubCompleted or ScrubStopped, with Status saying why.
	Outcome string `json:"outcome,omitempty"`
	Status  int32  `json:"status,omitempty"`
	// What md's bad-block logs held when it started: sectors per slot, and the sectors no copy
	// could supply. Growth while it runs is what it couldn't repair (scrubFindings). nil for a
	// scrub started before velod kept them: nothing is reported for it.
	BadAtStart  map[int]uint64 `json:"bad_at_start,omitempty"`
	LostAtStart uint64         `json:"lost_at_start,omitempty"`
	// The findings, kept when it ends.
	WriteErrors   uint64 `json:"write_errors,omitempty"`
	Unrecoverable uint64 `json:"unrecoverable,omitempty"`
}

var _ dataplane.Plane = (*Plane)(nil)

// New returns a kernel data plane. hw may be nil (tests); it rebinds NVMe drives left on a
// userspace driver to the kernel's nvme driver.
func New(k *kernel.Plane, hw *hardware.Manager) *Plane {
	return &Plane{k: k, hw: hw, MetadataGrowAt: 50, waiting: map[string]kernel.ExaminedArray{}, scrubs: map[string]*scrubRun{}}
}

func (p *Plane) log() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

// tagged keeps an error's text while also matching a dataplane error.
type tagged struct {
	err  error
	kind error
}

func (t *tagged) Error() string   { return t.err.Error() }
func (t *tagged) Unwrap() []error { return []error{t.err, t.kind} }

func notFound(format string, args ...any) error {
	return &tagged{err: fmt.Errorf(format, args...), kind: dataplane.ErrNotFound}
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Version is the running kernel's release.
func (p *Plane) Version(_ context.Context) (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return "", err
	}
	return "linux " + strings.TrimSpace(string(b)), nil
}

func (p *Plane) Endpoint() string { return "kernel (md, LVM thin, nvmet, LIO)" }

// MaxSnapshotGroup bounds a group snapshot (every member's I/O waits while all are taken).
func (p *Plane) MaxSnapshotGroup() int { return maxGroup }

// Settle brings up what the claimed disks hold: the targets' modules,
// every velod array on claimed disks whose members are all present, or all those it still had
// when it last ran (freshMembers; incomplete ones are kept as waiting), every volume group on them, a wrapper for every volume, and any wrapper a crash
// left suspended resumed (before anything else). An array with a member on a disk velod hasn't claimed is left alone
// (an import candidate, or disks from elsewhere). It is idempotent and runs on every
// reconciler pass.
func (p *Plane) Settle(ctx context.Context, claimed []string) error {
	if err := p.k.LoadTargetModules(ctx); err != nil {
		return fmt.Errorf("load target modules: %w", err)
	}
	// First, as I/O to a suspended device waits forever: LVs an LVM command was killed in the
	// middle of changing, then wrappers a group snapshot was.
	if err := p.resumeLVs(ctx); err != nil {
		return err
	}
	if err := p.resumeWrappers(ctx); err != nil {
		return err
	}
	if err := p.assembleArrays(ctx, claimed); err != nil {
		return err
	}
	p.restoreParityLogs()
	vgs, err := p.k.ListVGs(ctx)
	if err != nil {
		return fmt.Errorf("list volume groups: %w", err)
	}
	lvs, err := p.k.ListVolumes(ctx, "")
	if err != nil {
		return fmt.Errorf("list volumes: %w", err)
	}
	var errs []error
	incomplete := map[string]bool{}
	for _, vg := range vgs {
		if vg.MissingPVs > 0 {
			incomplete[vg.Name] = true // a group missing a PV waits for its array (a pool on several: L-7)
			continue
		}
		if allActive(lvs, vg.Name) {
			continue
		}
		if err := p.k.ActivatePool(ctx, vg.Name); err != nil {
			if _, ok, lerr := p.volumeGroup(ctx, vg.Name); lerr == nil && !ok {
				continue // deleted meanwhile
			}
			errs = append(errs, fmt.Errorf("activate %s: %w", vg.Name, err))
		}
	}
	for _, lv := range lvs {
		if !isVolume(lv) || isSnapshot(lv) || lv.Name == metaLV || incomplete[lv.VG] || p.k.WrapperCurrent(lv.Name, p.k.LVPath(lv.VG, lv.Name)) {
			continue
		}
		if err := p.ensureWrapper(ctx, lv); err != nil {
			if now, lerr := p.k.ListVolumes(ctx, ""); lerr == nil && !slices.ContainsFunc(now, func(l kernel.LV) bool { return l.VG == lv.VG && l.Name == lv.Name }) {
				continue // deleted meanwhile
			}
			errs = append(errs, fmt.Errorf("wrapper of %s/%s: %w", lv.VG, lv.Name, err))
		}
	}
	return errors.Join(errs...)
}

// restoreParityLogs turns the partial parity log of velod's RAID5 arrays back on where it is off:
// after a grow (kernel.GrowArray), once md has synced the new room, or on an array that came
// without it. Not while a sync runs or is still due (that deadlocks md).
func (p *Plane) restoreParityLogs() {
	for _, name := range p.k.ListArrays() {
		if !strings.HasPrefix(name, arrayPrefix) {
			continue
		}
		st, err := p.k.ArrayStatus(name)
		if err != nil || st.Level != "raid5" || st.ConsistencyPolicy == "ppl" || st.SyncAction != "idle" || st.ResyncStart != "none" ||
			st.ArrayState == "inactive" {
			continue
		}
		if err := p.k.SetConsistencyPolicy(name, "ppl"); err != nil {
			p.log().Warn("cannot turn the partial parity log back on", "array", name, "policy", st.ConsistencyPolicy, "err", err)
			continue
		}
		p.log().Info("partial parity log turned back on", "array", name, "was", st.ConsistencyPolicy)
	}
}

// allActive reports whether every LV of a volume group that is meant to be active is. (Velod's
// snapshots aren't, until they are needed: LVM's skip-activation flag.)
func allActive(lvs []kernel.LV, vg string) bool {
	n := 0
	for _, lv := range lvs {
		if lv.VG != vg || lv.SkipActivation {
			continue
		}
		if !lv.Active {
			return false
		}
		n++
	}
	return n > 0
}

// examineEvery is the longest Settle goes without looking for arrays to assemble on disks that
// are claimed but in none, when nothing about them changed.
const examineEvery = time.Minute

// assembleArrays assembles the arrays on the claimed disks. Looking for them reads the md metadata
// of the claimed disks in no array (mdadm --examine), so not when every claimed disk is in a
// running array, nor again when the others are the same as when the last look found nothing to do.
func (p *Plane) assembleArrays(ctx context.Context, claimed []string) error {
	running := p.k.ListArrays()
	slices.Sort(running)
	owned := map[string]bool{}
	var idle, idleDevs []string
	for _, h := range claimed {
		k := kernelName(h)
		if k == "" || owned[k] {
			continue
		}
		owned[k] = true
		if !p.k.ArrayMemberOf(k) {
			idle = append(idle, k+":"+p.k.DiskSeq(k))
			idleDevs = append(idleDevs, filepath.Join(p.k.DevRoot, k))
		}
	}
	slices.Sort(idle)
	key := strings.Join(running, ",") + " " + strings.Join(idle, ",")
	p.mu.Lock()
	done := len(p.waiting) == 0 && (len(idle) == 0 || key == p.examinedKey && time.Since(p.examinedAt) < examineEvery)
	p.mu.Unlock()
	if done {
		return nil
	}
	at := time.Now()
	examined, err := p.k.ExamineArrays(ctx, idleDevs)
	if err != nil {
		return fmt.Errorf("examine md metadata: %w", err)
	}
	waiting := map[string]kernel.ExaminedArray{}
	for _, a := range examined {
		if !strings.HasPrefix(a.Name, arrayPrefix) || slices.Contains(running, a.Name) {
			continue
		}
		// Only velod's disks: a copy of the array on a disk it hasn't claimed (an import
		// candidate, a member that left, disks from elsewhere) takes no part.
		a.Found = slices.DeleteFunc(a.Found, func(dev string) bool { return !owned[kernelName(dev)] })
		if len(a.Found) == 0 {
			continue
		}
		infos := map[string]*kernel.MemberInfo{}
		for _, dev := range a.Found {
			if info, err := p.k.ExamineMember(ctx, dev); err == nil && info != nil {
				infos[dev] = info
			}
		}
		fresh, complete := freshMembers(a.Found, infos)
		a.Found = fresh
		if !complete {
			waiting[a.Name] = a
			continue
		}
		// Already degraded before it was stopped (its failed member is gone): mdadm needs to
		// be told to run it with the members it knew it had.
		if err := p.k.AssembleArray(ctx, a.Name, a.UUID, fresh, len(fresh) < a.Devices); err != nil {
			waiting[a.Name] = a
		}
	}
	p.mu.Lock()
	p.waiting = waiting
	p.examinedKey, p.examinedAt = key, at
	p.mu.Unlock()
	return nil
}

// resumeLVs resumes the LVs of velod's volume groups that an LVM command left suspended, killed
// with velod in the middle of a snapshot or a change (kernel.ResumeSuspendedLVs).
func (p *Plane) resumeLVs(ctx context.Context) error {
	vgs, err := p.k.ListVGs(ctx)
	if err != nil {
		return fmt.Errorf("list volume groups: %w", err)
	}
	names := make([]string, 0, len(vgs))
	for _, vg := range vgs {
		names = append(names, vg.Name)
	}
	resumed, err := p.k.ResumeSuspendedLVs(ctx, names)
	if len(resumed) > 0 {
		p.log().Warn("resumed volumes an interrupted LVM command left suspended", "volumes", resumed)
	}
	if err != nil {
		return fmt.Errorf("resume suspended volumes: %w", err)
	}
	return nil
}

// resumeWrappers resumes the wrappers left suspended by a crash in the middle of a group snapshot;
// with the lock held, no group snapshot is running.
func (p *Plane) resumeWrappers(ctx context.Context) error {
	p.wrapMu.Lock()
	defer p.wrapMu.Unlock()
	vols, err := p.k.SuspendedWrappers(ctx)
	if err != nil {
		return fmt.Errorf("look for suspended wrappers: %w", err)
	}
	var errs []error
	for _, v := range vols {
		if err := p.k.ResumeWrapper(ctx, v); err != nil {
			errs = append(errs, fmt.Errorf("resume the wrapper of %s: %w", v, err))
		}
	}
	return errors.Join(errs...)
}

// ensureWrapper makes the volume's wrapper match its LV (kernel.EnsureWrapper, which resumes it
// after a change: not during a group snapshot).
func (p *Plane) ensureWrapper(ctx context.Context, lv kernel.LV) error {
	p.wrapMu.Lock()
	defer p.wrapMu.Unlock()
	return p.k.EnsureWrapper(ctx, lv.Name, p.k.LVPath(lv.VG, lv.Name))
}

func (p *Plane) volumeGroup(ctx context.Context, name string) (kernel.VG, bool, error) {
	vgs, err := p.k.ListVGs(ctx)
	if err != nil {
		return kernel.VG{}, false, err
	}
	i := slices.IndexFunc(vgs, func(vg kernel.VG) bool { return vg.Name == name })
	if i < 0 {
		return kernel.VG{}, false, nil
	}
	return vgs[i], true, nil
}

// freshMembers picks the devices whose md metadata is current and says whether every member the
// newest metadata still counts as active is among them. An array that lost a member while it ran
// recorded that ("A."), so it comes up degraded again without it, as md would; one
// whose member went missing while it was stopped ("AA" but one found) must wait, as the missing
// copy may be the newer one. A member that left the array has an older event count and takes no
// part (md itself treats a count one behind as current: an unclean stop can leave that).
func freshMembers(devs []string, infos map[string]*kernel.MemberInfo) (fresh []string, complete bool) {
	var newest *kernel.MemberInfo
	for _, dev := range devs {
		if m := infos[dev]; m != nil && (newest == nil || m.Events > newest.Events) {
			newest = m
		}
	}
	if newest == nil {
		return nil, false
	}
	active := 0
	for _, dev := range devs {
		m := infos[dev]
		if m == nil || m.Events+1 < newest.Events {
			continue
		}
		fresh = append(fresh, dev)
		if m.Role >= 0 && m.Role < newest.RaidDevices {
			active++
		}
	}
	need := strings.Count(newest.ArrayState, "A") + strings.Count(newest.ArrayState, "R")
	return fresh, need > 0 && active >= need
}

// metaLV is the on-pool metadata copy's volume (meta.VolumeName): velod reads and writes it
// directly, so it gets no wrapper.
const metaLV = "velocor-meta"

// --- disks ---

// kernelName resolves a device path (or link) to the kernel's name for it: sdb, nvme0n1.
func kernelName(path string) string {
	t, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	return filepath.Base(t)
}

// nvmeByPath matches udev's by-path link of an NVMe namespace: ...-nvme-<namespace ID>.
var nvmeByPath = regexp.MustCompile(`-nvme-\d+$`)

// diskHandle is the stable link velod keeps for a disk with kernel name kname: the NVMe
// namespace's by-path link (by PCI address), else the disk's
// by-id link, a WWN first; /dev/<kname> if there is none.
func (p *Plane) diskHandle(kname string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	h, ok := p.handles[kname]
	if !ok || time.Since(p.handlesAt) >= p.k.InventoryTTL {
		p.handles, p.handlesAt = p.diskHandles(), time.Now()
		h, ok = p.handles[kname]
	}
	if !ok {
		return filepath.Join(p.k.DevRoot, kname)
	}
	return h
}

// diskHandles is diskHandle for every disk with a stable link.
func (p *Plane) diskHandles() map[string]string {
	out := map[string]string{}
	each := func(dir string, f func(link, kname string)) {
		es, _ := os.ReadDir(filepath.Join(p.k.DevRoot, "disk", dir)) // sorted
		for _, e := range es {
			l := filepath.Join(p.k.DevRoot, "disk", dir, e.Name())
			if k := kernelName(l); k != "" && out[k] == "" {
				f(l, k)
			}
		}
	}
	each("by-path", func(l, k string) {
		if strings.HasPrefix(k, "nvme") && nvmeByPath.MatchString(l) {
			out[k] = l
		}
	})
	each("by-id", func(l, k string) {
		if strings.HasPrefix(filepath.Base(l), "wwn-") {
			out[k] = l
		}
	})
	each("by-id", func(l, k string) { out[k] = l })
	return out
}

// dropHandles forgets the disks' links: one has just appeared.
func (p *Plane) dropHandles() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handles = nil
}

// AttachDisk: the disk stays on its kernel driver (an NVMe drive a release with SPDK left on vfio-pci goes
// back to nvme); its handle is its stable link.
func (p *Plane) AttachDisk(ctx context.Context, d *store.Disk) (string, store.DiskDriverState, error) {
	if d.IsBootDevice {
		return "", "", store.ErrBootDeviceProtected
	}
	path := d.DevicePath
	switch d.Type {
	case store.DiskTypeNVMe:
		if p.hw != nil && d.PCIAddress != "" && p.hw.PCIDriver(d.PCIAddress) != "nvme" {
			if err := p.hw.BindNVMeToKernel(d.PCIAddress); err != nil {
				return "", "", fmt.Errorf("bind %s to the nvme driver: %w", d.PCIAddress, err)
			}
		}
		if d.PCIAddress != "" {
			byPath := filepath.Join(p.k.DevRoot, "disk", "by-path", "pci-"+d.PCIAddress+"-nvme-1")
			for deadline := time.Now().Add(10 * time.Second); ; {
				if _, err := os.Stat(byPath); err == nil {
					path = byPath
					break
				}
				if time.Now().After(deadline) || ctx.Err() != nil {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
		}
	case store.DiskTypeSSD:
	default:
		return "", "", fmt.Errorf("%w: unsupported disk type %q", store.ErrInvalidArgument, d.Type)
	}
	kname := kernelName(path)
	if path == "" || kname == "" {
		return "", "", fmt.Errorf("disk %s has no block device", d.ID)
	}
	p.dropHandles()
	return p.diskHandle(kname), store.DiskDriverStateKernel, nil
}

// DetachDisk: nothing holds the disk but its array, which velod has stopped or left.
func (p *Plane) DetachDisk(context.Context, *store.Disk) error { return nil }

// nvmeController is the controller device (/dev/nvme0) of an NVMe disk's namespace.
func (p *Plane) nvmeController(d *store.Disk) (string, error) {
	kname := kernelName(d.Handle)
	if kname == "" {
		kname = kernelName(d.DevicePath)
	}
	i := strings.LastIndex(kname, "n")
	if !strings.HasPrefix(kname, "nvme") || i <= len("nvme") {
		return "", fmt.Errorf("disk %s is not an NVMe namespace (%q)", d.ID, kname)
	}
	return filepath.Join(p.k.DevRoot, kname[:i]), nil
}

// --- devices and I/O statistics ---

// Devices lists arrays (by name), volumes and snapshots (by alias, with their UUIDs), and every
// whole disk by its handle.
func (p *Plane) Devices(ctx context.Context) ([]dataplane.Device, error) {
	var out []dataplane.Device
	for _, name := range p.k.ListArrays() {
		out = append(out, dataplane.Device{Name: name, Aliases: []string{p.k.ArrayPath(name)}, Product: "md array",
			SizeBytes: p.sizeOf(kernelName(p.k.ArrayPath(name)))})
	}
	lvs, err := p.k.ListVolumes(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, lv := range lvs {
		if !isVolume(lv) {
			continue
		}
		dev := dataplane.Device{Name: lv.VG + "/" + lv.Name, UUID: volumeUUID(lv), Aliases: []string{volumeUUID(lv)}, Product: "LVM " + lv.SegType,
			SizeBytes: lv.Size, Origin: lv.Origin}
		out = append(out, dev)
	}
	for _, kname := range p.wholeDisks() {
		out = append(out, dataplane.Device{Name: p.diskHandle(kname), Aliases: []string{filepath.Join(p.k.DevRoot, kname)},
			Product: "disk", SizeBytes: p.sizeOf(kname)})
	}
	return out, nil
}

// wholeDisks lists the host's whole disks by kernel name: not partitions (sysfs lists those
// under their disk), arrays, device-mapper devices, zram or optical drives.
func (p *Plane) wholeDisks() []string {
	es, _ := os.ReadDir(filepath.Join(p.k.SysRoot, "block"))
	var out []string
	for _, e := range es {
		kname := e.Name()
		if strings.HasPrefix(kname, "md") || strings.HasPrefix(kname, "dm-") || strings.HasPrefix(kname, "zram") || strings.HasPrefix(kname, "sr") {
			continue
		}
		out = append(out, kname)
	}
	return out
}

func (p *Plane) sizeOf(kname string) uint64 {
	b, _ := os.ReadFile(filepath.Join(p.k.SysRoot, "block", kname, "size"))
	n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n * 512
}

// IOStats reads /sys/block/*/stat for arrays (by name), volumes (their wrappers, by alias) and
// whole disks (by handle).
// Times are in milliseconds, so the tick rate is 1000.
func (p *Plane) IOStats(ctx context.Context, device string) (*dataplane.IOStats, error) {
	out := &dataplane.IOStats{TickRate: 1000, Devices: []dataplane.DeviceIO{}}
	add := func(name, kname string) {
		if device != "" && device != name {
			return
		}
		if io, ok := p.blockStat(kname); ok {
			io.Name = name
			out.Devices = append(out.Devices, io)
		}
	}
	for _, name := range p.k.ListArrays() {
		add(name, kernelName(p.k.ArrayPath(name)))
	}
	lvs, err := p.k.ListVolumes(ctx, "")
	if err != nil {
		return nil, err
	}
	for _, lv := range lvs {
		if isVolume(lv) && !isSnapshot(lv) {
			add(lv.VG+"/"+lv.Name, kernelName(p.k.WrapperPath(lv.Name)))
		}
	}
	for _, kname := range p.wholeDisks() {
		add(p.diskHandle(kname), kname)
	}
	if device != "" && len(out.Devices) == 0 {
		return nil, notFound("device %s not found", device)
	}
	return out, nil
}

// blockStat parses /sys/block/<kname>/stat (Documentation/block/stat.rst).
func (p *Plane) blockStat(kname string) (dataplane.DeviceIO, bool) {
	if kname == "" {
		return dataplane.DeviceIO{}, false
	}
	b, err := os.ReadFile(filepath.Join(p.k.SysRoot, "block", kname, "stat"))
	if err != nil {
		return dataplane.DeviceIO{}, false
	}
	f := strings.Fields(string(b))
	n := func(i int) uint64 {
		if i >= len(f) {
			return 0
		}
		v, _ := strconv.ParseUint(f[i], 10, 64)
		return v
	}
	return dataplane.DeviceIO{
		NumReadOps: n(0), BytesRead: n(2) * 512, ReadLatencyTicks: n(3),
		NumWriteOps: n(4), BytesWritten: n(6) * 512, WriteLatencyTicks: n(7),
		NumUnmapOps: n(11), BytesUnmapped: n(13) * 512, UnmapLatencyTicks: n(14),
	}, true
}
