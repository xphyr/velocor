package kernelplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/kernel"
	"github.com/velocor/velocor/internal/store"
)

// raidSpeedLimitMax is md's global resync/rebuild limit (KiB/s); 200000 is the kernel default.
var raidSpeedLimitMax = "/proc/sys/dev/raid/speed_limit_max"

const defaultSpeedLimitMax = 200000

// Arrays lists the running md arrays and the velod arrays waiting for members.
func (p *Plane) Arrays(ctx context.Context) ([]dataplane.Array, error) {
	var out []dataplane.Array
	for _, name := range p.k.ListArrays() {
		st, err := p.k.ArrayStatus(name)
		if err != nil {
			continue // stopped between the listing and now
		}
		out = append(out, p.arrayOf(name, st))
	}
	p.mu.Lock()
	waiting := make([]kernel.ExaminedArray, 0, len(p.waiting))
	for _, a := range p.waiting {
		waiting = append(waiting, a)
	}
	p.mu.Unlock()
	for _, a := range waiting {
		if slices.Contains(p.k.ListArrays(), a.Name) {
			continue
		}
		out = append(out, p.waitingArray(ctx, a))
	}
	return out, nil
}

func (p *Plane) arrayOf(name string, st *kernel.ArrayStatus) dataplane.Array {
	a := dataplane.Array{
		Name:        name,
		UUID:        st.UUID,
		Level:       st.Level,
		StripKB:     uint32(st.ChunkSectors / 2),
		Slots:       uint32(st.RaidDisks),
		Operational: uint32(max(st.RaidDisks-st.Degraded, 0)),
		Members:     make([]dataplane.ArrayMember, st.RaidDisks),
	}
	switch st.ArrayState {
	case "inactive":
		a.State = dataplane.ArrayConfiguring
	case "broken", "clear", "":
		a.State = dataplane.ArrayOffline
	default:
		a.State = dataplane.ArrayOnline
	}
	if st.Level == "raid0" {
		a.Operational = uint32(st.RaidDisks) // md reports no degraded count for raid0
	}
	// A parity array that lost more members than it has parity stays assembled ("broken", or
	// still "active" while md is busy), failing all I/O.
	if data := dataMembers(st.Level, st.RaidDisks); (st.Level == "raid5" || st.Level == "raid6") && st.Degraded > st.RaidDisks-data {
		a.State = dataplane.ArrayOffline
	}
	for _, m := range st.Members {
		if m.Slot < 0 || m.Slot >= len(a.Members) || m.Has("faulty") {
			continue // spares and failed members hold no slot
		}
		a.Members[m.Slot] = dataplane.ArrayMember{Name: p.diskHandle(m.Device), Configured: m.Has("in_sync"), BadBlockBytes: m.BadSectors() * 512,
			WriteFailed: m.Has("write_error") || m.Has("want_replacement")}
		a.Discovered++
		if st.SyncAction == "recover" && !m.Has("in_sync") {
			a.Rebuild = &dataplane.Rebuild{Target: a.Members[m.Slot].Name, Percent: syncPercent(st)}
		}
	}
	if st.SyncAction == "resync" {
		a.Resync = &dataplane.Resync{Percent: syncPercent(st)}
	}
	if a.Rebuild == nil && a.Resync == nil {
		a.GrowableBytes = growable(st)
	}
	a.Scrub = p.scrubOf(name, st)
	a.UnreadableBytes = unreadableOf(st).sectors * 512
	return a
}

// syncPercent is how far md's running sync (rebuild, resync) is.
func syncPercent(st *kernel.ArrayStatus) uint32 {
	if st.SyncTotal == 0 {
		return 0
	}
	return uint32(min(st.SyncDone*100/st.SyncTotal, 100))
}

// waitingArray describes an incomplete array from its members' metadata, members in their
// slots and the missing ones empty.
func (p *Plane) waitingArray(ctx context.Context, e kernel.ExaminedArray) dataplane.Array {
	a := dataplane.Array{
		Name: e.Name, UUID: e.UUID, State: dataplane.ArrayConfiguring, Level: e.Level,
		Slots: uint32(e.Devices), Members: make([]dataplane.ArrayMember, e.Devices),
	}
	for i := range a.Members {
		a.Members[i].UUID = "missing" // awaited: its slot has a member somewhere
	}
	for _, dev := range e.Found {
		slot, err := p.k.MemberRole(ctx, dev)
		if err != nil || slot < 0 || slot >= len(a.Members) {
			continue
		}
		a.Members[slot] = dataplane.ArrayMember{Name: p.diskHandle(kernelName(dev)), UUID: e.UUID, Configured: true}
		a.Discovered++
	}
	a.Operational = a.Discovered
	return a
}

func (p *Plane) CreateArray(ctx context.Context, name string, level store.RaidLevel, stripKB uint32, members []string) error {
	_, err := p.k.CreateArray(ctx, kernel.ArraySpec{Name: name, Level: strings.ToLower(string(level)), Devices: members, ChunkKB: stripKB})
	return err
}

// DeleteArray stops the array and erases md's metadata from its members (its volume group is
// already gone: DeleteThinPool).
func (p *Plane) DeleteArray(ctx context.Context, name string) error {
	p.mu.Lock()
	w, waiting := p.waiting[name]
	delete(p.waiting, name)
	delete(p.scrubs, name)
	p.saveScrubsLocked()
	p.mu.Unlock()
	var members []string
	if st, err := p.k.ArrayStatus(name); err == nil {
		for _, m := range st.Members {
			members = append(members, filepath.Join(p.k.DevRoot, m.Device))
		}
		if err := p.k.StopArray(ctx, name); err != nil {
			return err
		}
	} else if waiting {
		members = w.Found
	} else {
		return notFound("array %s not found", name)
	}
	var errs []error
	for _, m := range members {
		if err := p.k.ZeroSuperblock(ctx, m); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// AddMember adds a disk; md rebuilds onto it when the array has an empty slot. Members that
// failed are removed first, so their slots can be reused.
func (p *Plane) AddMember(ctx context.Context, array, member string) error {
	if _, err := p.k.ArrayStatus(array); err != nil {
		return notFound("array %s not found", array)
	}
	_, _ = p.k.Run.Run(ctx, "mdadm", p.k.ArrayPath(array), "--remove", "failed")
	return p.k.AddMember(ctx, array, member)
}

// growable is how much larger a RAID1, RAID5 or RAID6 could grow: the room its members have
// beyond the array's component size (in whole MiB) times the members' worth of data a stripe
// holds; 0 unless every slot holds an in-sync member.
func growable(st *kernel.ArrayStatus) uint64 {
	if !resizable(st.Level) || st.Degraded > 0 || st.ComponentSectors == 0 {
		return 0
	}
	var smallest uint64
	n := 0
	for _, m := range st.Members {
		if m.Slot < 0 || !m.Has("in_sync") || m.Has("faulty") {
			continue
		}
		if n == 0 || m.Size < smallest {
			smallest = m.Size
		}
		n++
	}
	if n < st.RaidDisks || smallest <= st.ComponentSectors {
		return 0
	}
	per := (smallest - st.ComponentSectors) * 512 / (1 << 20) * (1 << 20)
	return per * uint64(dataMembers(st.Level, st.RaidDisks))
}

// resizable levels are those md grows onto larger members (mdadm --grow --size).
func resizable(level string) bool { return level == "raid1" || level == "raid5" || level == "raid6" }

// dataMembers is how many members' worth of data a stripe of the level holds.
func dataMembers(level string, n int) int {
	switch level {
	case "raid1":
		return 1
	case "raid5":
		return n - 1
	case "raid6":
		return n - 2
	case "raid10":
		return n / 2
	}
	return n
}

// GrowArray grows an array to its members' size (mdadm --grow --size=max).
func (p *Plane) GrowArray(ctx context.Context, array string) error {
	st, err := p.k.ArrayStatus(array)
	if err != nil {
		return notFound("array %s: %v", array, err)
	}
	if growable(st) == 0 {
		return fmt.Errorf("%w: array %s has no room to grow into (every member must be in sync and larger than the array uses)", dataplane.ErrUnsupported, array)
	}
	return p.k.GrowArray(ctx, array)
}

// GrowThinPool resizes the volume group's physical volumes to their arrays and grows the thin pool
// to the share of the larger group a new pool would get (CreatePool): metadata first, as data
// needs it, then data. Idempotent: with no new room it changes nothing and returns 0.
func (p *Plane) GrowThinPool(ctx context.Context, uuid string) (uint64, error) {
	vg, err := p.vgByUUID(ctx, uuid)
	if err != nil {
		return 0, err
	}
	for _, pv := range vg.PVs {
		if err := p.k.ResizePV(ctx, pv); err != nil {
			return 0, err
		}
	}
	if vg, err = p.vgByUUID(ctx, uuid); err != nil {
		return 0, err
	}
	lvs, err := p.k.ListVolumes(ctx, vg.Name)
	if err != nil {
		return 0, err
	}
	i := slices.IndexFunc(lvs, func(lv kernel.LV) bool { return lv.SegType == "thin-pool" && lv.Name == thinLV })
	if i < 0 {
		return 0, notFound("thin pool %s has no %s", vg.Name, thinLV)
	}
	pool := lvs[i]
	ext := max(vg.ExtentSize, 1)
	share := vg.Size * dataPercent / 100
	meta := max(pool.MetadataSize, (kernel.MetadataSize(share)+ext-1)/ext*ext)
	if share <= 2*meta {
		return 0, nil
	}
	data := (share - 2*meta) / ext * ext
	// What it takes from the free space: the data's growth, and the metadata's twice (LVM grows
	// its spare copy too). Never more than is free: thick volumes may use part of the rest.
	addMeta := 2 * (meta - pool.MetadataSize)
	if data <= pool.Size || addMeta >= vg.Free {
		return 0, nil
	}
	data = min(data, pool.Size+(vg.Free-addMeta)/ext*ext)
	if data <= pool.Size {
		return 0, nil
	}
	if meta > pool.MetadataSize {
		if err := p.k.GrowPoolMetadata(ctx, vg.Name, thinLV, meta); err != nil {
			return 0, err
		}
	}
	if err := p.k.ExtendThinPool(ctx, vg.Name, thinLV, data); err != nil {
		return 0, err
	}
	return data - pool.Size, nil
}

func (p *Plane) vgByUUID(ctx context.Context, uuid string) (kernel.VG, error) {
	vgs, err := p.k.ListVGs(ctx)
	if err != nil {
		return kernel.VG{}, err
	}
	i := slices.IndexFunc(vgs, func(vg kernel.VG) bool { return vg.UUID == uuid })
	if i < 0 {
		return kernel.VG{}, notFound("thin pool %s not found", uuid)
	}
	return vgs[i], nil
}

// ClearWriteFailed clears md's write_error and want_replacement flags on a member.
func (p *Plane) ClearWriteFailed(_ context.Context, member string) error {
	kname := kernelName(member)
	for _, name := range p.k.ListArrays() {
		st, err := p.k.ArrayStatus(name)
		if err != nil {
			continue
		}
		for _, m := range st.Members {
			if m.Device != kname {
				continue
			}
			var set []string
			for _, f := range []string{"write_error", "want_replacement"} {
				if m.Has(f) {
					set = append(set, f)
				}
			}
			return p.k.ClearMemberFlags(name, kname, set...)
		}
	}
	return notFound("%s is not in an array", member)
}

// RemoveMember fails a member and takes it out of its array.
func (p *Plane) RemoveMember(ctx context.Context, member string) error {
	kname := kernelName(member)
	for _, name := range p.k.ListArrays() {
		st, err := p.k.ArrayStatus(name)
		if err != nil {
			continue
		}
		for _, m := range st.Members {
			if m.Device != kname {
				continue
			}
			dev := filepath.Join(p.k.DevRoot, kname)
			if !m.Has("faulty") {
				if err := p.k.FailMember(ctx, name, dev); err != nil {
					return err
				}
			}
			// md lets go of a failed member asynchronously (longer while it resyncs): until
			// then the remove fails with EBUSY.
			var err error
			for deadline := time.Now().Add(15 * time.Second); ; {
				if err = p.k.RemoveMember(ctx, name, dev); err == nil || time.Now().After(deadline) || ctx.Err() != nil {
					return err
				}
				time.Sleep(250 * time.Millisecond)
			}
		}
	}
	return notFound("%s is not in an array", member)
}

// StartDegraded starts a waiting array with the members it has. md refuses a raid6 (or a raid5
// without its partial parity log) that stopped dirty: force has mdadm mark it clean.
func (p *Plane) StartDegraded(ctx context.Context, array string, force bool) error {
	p.mu.Lock()
	w, ok := p.waiting[array]
	p.mu.Unlock()
	if !ok {
		// Assembled but not run: the kernel has it, so Settle doesn't. mdadm leaves a dirty
		// degraded parity array like that; only a new assembly can force it.
		st, err := p.k.ArrayStatus(array)
		if err != nil || st.ArrayState != "inactive" {
			return notFound("array %s is not waiting for members", array)
		}
		if !force {
			return dirty(p.k.RunArray(ctx, array))
		}
		var devs []string
		for _, m := range st.Members {
			devs = append(devs, filepath.Join(p.k.DevRoot, m.Device))
		}
		if err := p.k.StopArray(ctx, array); err != nil {
			return err
		}
		return p.k.AssembleArrayForced(ctx, array, st.UUID, devs)
	}
	assemble := p.k.AssembleArray
	if force {
		assemble = func(ctx context.Context, name, uuid string, devs []string, _ bool) error {
			return p.k.AssembleArrayForced(ctx, name, uuid, devs)
		}
	}
	if err := dirty(assemble(ctx, w.Name, w.UUID, w.Found, true)); err != nil {
		return err
	}
	p.mu.Lock()
	delete(p.waiting, array)
	p.mu.Unlock()
	return nil
}

// RebuildLimit is md's global limit in MB/s; 0 when it is the kernel's default.
func (p *Plane) RebuildLimit(context.Context) (uint32, error) {
	b, err := os.ReadFile(raidSpeedLimitMax)
	if err != nil {
		return 0, err
	}
	kib, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 32)
	if err != nil {
		return 0, err
	}
	if kib == defaultSpeedLimitMax {
		return 0, nil
	}
	return uint32(kib / 1024), nil
}

func (p *Plane) SetRebuildLimit(_ context.Context, mbps uint32) error {
	kib := uint64(defaultSpeedLimitMax)
	if mbps > 0 {
		kib = uint64(mbps) * 1024
	}
	return os.WriteFile(raidSpeedLimitMax, []byte(strconv.FormatUint(kib, 10)), 0o644)
}

// --- scrub ---

// StartScrub starts md's check (or repair) at offsetBlocks (sectors), limited to mbps.
func (p *Plane) StartScrub(_ context.Context, array string, repair bool, mbps uint32, offsetBlocks uint64) error {
	st, err := p.k.ArrayStatus(array)
	if err != nil {
		return notFound("array %s not found", array)
	}
	speed := "system"
	if mbps > 0 {
		speed = strconv.FormatUint(uint64(mbps)*1024, 10)
	}
	if err := p.k.SetSyncSpeedMax(array, speed); err != nil {
		return err
	}
	err = p.k.SetSyncMin(array, offsetBlocks)
	if err == nil {
		err = p.k.StartScrub(array, repair)
	}
	if err != nil {
		// The limit applies to a rebuild too, which may be why md refused the scrub.
		return errors.Join(err, p.k.SetSyncSpeedMax(array, "system"))
	}
	p.mu.Lock()
	p.scrubs[array] = &scrubRun{Repair: repair, Start: offsetBlocks, Last: offsetBlocks, Degraded: st.Degraded,
		BadAtStart: badBySlot(st), LostAtStart: unreadableOf(st).sectors}
	p.saveScrubsLocked()
	p.mu.Unlock()
	return nil
}

func (p *Plane) StopScrub(_ context.Context, array string) error {
	st, err := p.k.ArrayStatus(array)
	if err != nil {
		return notFound("array %s not found", array)
	}
	p.mu.Lock()
	if r := p.scrubs[array]; r != nil && r.Outcome == "" {
		r.Stopped = true
		if scrubbing(st) {
			r.Last = st.SyncDone
		}
		p.saveScrubsLocked()
	}
	p.mu.Unlock()
	if err := p.k.StopScrub(array); err != nil {
		return err
	}
	return p.k.SetSyncSpeedMax(array, "system")
}

// badBySlot is the bad-block log size (sectors) of each in-sync member, by slot.
func badBySlot(st *kernel.ArrayStatus) map[int]uint64 {
	bad := map[int]uint64{}
	for _, m := range st.Members {
		if m.Slot >= 0 && m.Has("in_sync") && !m.Has("faulty") {
			bad[m.Slot] = m.BadSectors()
		}
	}
	return bad
}

// scrubFindings is what a scrub couldn't repair, from md's bad-block logs: md rewrites a block
// one member can't read from a good copy (in a check too) and counts it as a mismatch; when
// that write fails it records the block as bad on the member (and fails the member only if
// its log is full). So the sectors the logs gained while the scrub ran are its failed repair
// writes, and those no copy can supply any more are lost. A host write failing meanwhile is
// counted too; a log shrinking (a later write succeeded) or a member leaving counts as none.
func scrubFindings(run *scrubRun, st *kernel.ArrayStatus) (writeErrors, unrecoverable uint64) {
	if run.BadAtStart == nil {
		return 0, 0
	}
	for slot, n := range badBySlot(st) {
		if was := run.BadAtStart[slot]; n > was {
			writeErrors += n - was
		}
	}
	if lost := unreadableOf(st).sectors; lost > run.LostAtStart {
		unrecoverable = lost - run.LostAtStart
	}
	return writeErrors, unrecoverable
}

func scrubbing(st *kernel.ArrayStatus) bool {
	return st.SyncAction == "check" || st.SyncAction == "repair"
}

// scrubOf reports the running scrub from md, or the last one this plane started: md says only
// that the last action was a check or repair, so whether it finished, where it began and how far
// it got, and what cut it short, come from the plane's own record of it. A check a failing
// member cuts short looks finished to md: the array has fewer members than when it started.
func (p *Plane) scrubOf(name string, st *kernel.ArrayStatus) *dataplane.Scrub {
	p.mu.Lock()
	defer p.mu.Unlock()
	run := p.scrubs[name]
	sc := &dataplane.Scrub{MismatchedBlocks: st.MismatchCnt}
	if scrubbing(st) {
		sc.State, sc.Repair = dataplane.ScrubRunning, st.SyncAction == "repair"
		sc.OffsetBlocks, sc.TotalBlocks = st.SyncDone, st.SyncTotal
		if run != nil {
			sc.StartOffsetBlocks = run.Start
			run.Last = max(run.Last, st.SyncDone)
			sc.WriteErrors, sc.UnrecoverableBlocks = scrubFindings(run, st)
		}
		if sc.Repair {
			sc.MismatchRepairedBlocks = sc.MismatchedBlocks
		}
		return sc
	}
	if run == nil {
		return nil
	}
	if run.Outcome == "" {
		rebuilding := st.SyncAction == "recover" || st.SyncAction == "resync"
		switch {
		case run.Stopped:
			run.Outcome, run.Status = dataplane.ScrubStopped, dataplane.ScrubStatusCanceled
		case st.Degraded > run.Degraded:
			run.Outcome, run.Status = dataplane.ScrubStopped, dataplane.ScrubStatusMemberRemoved
		case rebuilding:
			run.Outcome, run.Status = dataplane.ScrubStopped, dataplane.ScrubStatusRebuild
		case st.LastSyncAction == "check" || st.LastSyncAction == "repair":
			run.Outcome = dataplane.ScrubCompleted
		default:
			return nil // md doesn't say it ran one
		}
		run.WriteErrors, run.Unrecoverable = scrubFindings(run, st)
		_ = p.k.SetSyncSpeedMax(name, "system")
		p.saveScrubsLocked()
	}
	sc.State, sc.Status, sc.Repair, sc.StartOffsetBlocks = run.Outcome, run.Status, run.Repair, run.Start
	sc.WriteErrors, sc.UnrecoverableBlocks = run.WriteErrors, run.Unrecoverable
	sc.TotalBlocks = p.sizeOf(st.Kernel) / 512
	if st.Level != "raid10" && st.Level != "raid0" { // md syncs raid1/5/6 by member sectors
		sc.TotalBlocks = p.componentSectors(st.Kernel, sc.TotalBlocks)
	}
	sc.OffsetBlocks = sc.TotalBlocks
	if run.Outcome != dataplane.ScrubCompleted {
		sc.OffsetBlocks = min(run.Last, sc.TotalBlocks)
	}
	if sc.Repair {
		sc.MismatchRepairedBlocks = sc.MismatchedBlocks
	}
	return sc
}

// componentSectors is md's component_size (KiB) in sectors: what a raid1, raid5 or raid6 sync
// covers (each member's part, not the array's size).
func (p *Plane) componentSectors(kname string, fallback uint64) uint64 {
	b, err := os.ReadFile(filepath.Join(p.k.SysRoot, "block", kname, "md", "component_size"))
	if err != nil {
		return fallback
	}
	kib, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return fallback
	}
	return kib * 2
}

// scrubOf needs the scrubs started before a velod restart: they are kept in StateDir.

func (p *Plane) scrubsFile() string {
	if p.StateDir == "" {
		return ""
	}
	return filepath.Join(p.StateDir, "scrubs.json")
}

// LoadState reads the scrubs kept in StateDir (velod calls it once, after setting StateDir).
func (p *Plane) LoadState() error {
	f := p.scrubsFile()
	if f == "" {
		return nil
	}
	b, err := os.ReadFile(f)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	runs := map[string]*scrubRun{}
	if err := json.Unmarshal(b, &runs); err != nil {
		return fmt.Errorf("%s: %w", f, err)
	}
	p.mu.Lock()
	p.scrubs = runs
	p.mu.Unlock()
	return nil
}

// saveScrubsLocked writes the scrubs (p.mu held); best effort: losing it only loses where a
// scrub began.
func (p *Plane) saveScrubsLocked() {
	f := p.scrubsFile()
	if f == "" {
		return
	}
	b, err := json.Marshal(p.scrubs)
	if err == nil {
		tmp := f + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, f)
		}
	}
	if err != nil {
		slog.Warn("cannot keep the scrub state", "file", f, "err", err)
	}
}

// dirty turns the kernel's dirty-degraded refusal into the data plane's.
func dirty(err error) error {
	if errors.Is(err, kernel.ErrDirtyDegraded) {
		return fmt.Errorf("%w: %w", dataplane.ErrDirtyDegraded, err)
	}
	return err
}
