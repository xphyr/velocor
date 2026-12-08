package reconciler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/dataplane/planetest"
	"github.com/velocor/velocor/internal/store"
)

// spareDisk claims an extra NVMe disk that belongs to no pool.
func (e *env) spareDisk(id, pci string) *store.Disk {
	e.t.Helper()
	return e.addDisk(&store.Disk{ID: id, Name: "nvme", Type: store.DiskTypeNVMe, PCIAddress: pci, SizeBytes: 1 << 40})
}

func (e *env) pool() *store.Pool {
	e.t.Helper()
	p, err := e.st.GetPool("pool-1")
	if err != nil {
		e.t.Fatal(err)
	}
	return p
}

func TestOnlineMemberFailureIsDegraded(t *testing.T) {
	e := newEnv(t)
	e.provision(store.RaidLevel1, "0000:01:00.0", "0000:02:00.0")
	e.reconcile()
	if p := e.pool(); p.HealthStatus != store.HealthStatusOnline {
		t.Fatalf("healthy mirror: %s %q", p.HealthStatus, p.StatusMessage)
	}

	e.fake.FailDisk("0000:02:00.0")
	e.reconcile()
	p := e.pool()
	if p.HealthStatus != store.HealthStatusDegraded || !strings.Contains(p.StatusMessage, "disk-b") {
		t.Fatalf("after a member failed: %s %q, want DEGRADED naming disk-b", p.HealthStatus, p.StatusMessage)
	}
	if m := p.Members[1]; m.State != store.MemberStateFailed || m.DiskID != "disk-b" {
		t.Fatalf("slot 1: %+v, want FAILED disk-b", m)
	}
	if len(p.DiskIDs) != 1 || p.DiskIDs[0] != "disk-a" {
		t.Fatalf("DiskIDs %v, want [disk-a]", p.DiskIDs)
	}
}

func TestRebuildProgressAndCompletion(t *testing.T) {
	e := newEnv(t)
	pool, _ := e.provision(store.RaidLevel1, "0000:01:00.0", "0000:02:00.0")
	e.fake.FailDisk("0000:02:00.0")
	e.reconcile()

	spare := e.spareDisk("disk-c", "0000:03:00.0")
	if _, err := e.st.ReplacePoolMember(pool.ID, 1, spare.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.fake.AddMember(e.ctx, pool.ArrayName, spare.Handle); err != nil {
		t.Fatal(err)
	}
	e.fake.SetRebuildProgress(pool.ArrayName, 37)
	e.reconcile()
	p := e.pool()
	if p.HealthStatus != store.HealthStatusRebuilding || p.Members[1].RebuildPercent != 37 || p.Members[1].DiskID != "disk-c" {
		t.Fatalf("during rebuild: %s %q %+v", p.HealthStatus, p.StatusMessage, p.Members)
	}

	e.fake.SetRebuildProgress(pool.ArrayName, 100)
	e.reconcile()
	p = e.pool()
	if p.HealthStatus != store.HealthStatusOnline || p.Members[1].State != store.MemberStateActive {
		t.Fatalf("after rebuild: %s %q %+v", p.HealthStatus, p.StatusMessage, p.Members)
	}
	if len(p.DetachedDiskIDs) != 1 || p.DetachedDiskIDs[0] != "disk-b" {
		t.Fatalf("detached %v, want [disk-b]", p.DetachedDiskIDs)
	}
}

// A member that failed (an I/O error took it out) while its drive is still there must not be
// put back: that would rebuild onto a disk that just failed. It stays out until an operator acts.
// A resync (after an unclean stop) is said in the pool's status, but the pool stays ONLINE: both
// copies are readable while md makes them agree.
func TestResyncIsShownNotDegraded(t *testing.T) {
	e := newEnv(t)
	pool, _ := e.provision(store.RaidLevel1, "0000:01:00.0", "0000:02:00.0")
	e.fake.SetResync(pool.ArrayName, 40)
	e.reconcile()
	p := e.pool()
	if p.HealthStatus != store.HealthStatusOnline || !strings.Contains(p.StatusMessage, "resyncing its copies (40%") {
		t.Fatalf("during the resync: %s %q", p.HealthStatus, p.StatusMessage)
	}
	if st := e.rec.State(); len(st.DegradedResources) != 0 {
		t.Fatalf("a resync degraded %v", st.DegradedResources)
	}
	e.fake.SetResync(pool.ArrayName, -1)
	e.reconcile()
	if p := e.pool(); p.HealthStatus != store.HealthStatusOnline || p.StatusMessage != "" {
		t.Fatalf("after the resync: %s %q", p.HealthStatus, p.StatusMessage)
	}
}

func TestFailedMemberIsNotPutBack(t *testing.T) {
	e := newEnv(t)
	e.provision(store.RaidLevel1, "0000:01:00.0", "0000:02:00.0")
	e.reconcile()
	e.fake.FailDisk("0000:02:00.0")
	before := len(e.fake.Calls())
	for range 3 {
		e.reconcile()
	}
	p := e.pool()
	if p.HealthStatus != store.HealthStatusDegraded || p.Members[1].State != store.MemberStateFailed {
		t.Fatalf("after the member failed: %s %q %+v", p.HealthStatus, p.StatusMessage, p.Members)
	}
	for _, c := range e.fake.Calls()[before:] {
		if c == "AddMember" || c == "AttachDisk" {
			t.Fatalf("%s on the failed disk: %v", c, e.fake.Calls()[before:])
		}
	}
}

// racing runs a function in the middle of every pass, after the pools and arrays were read.
type racing struct {
	*planetest.Fake
	during func()
}

func (r *racing) ThinPools(ctx context.Context, name, uuid string) ([]dataplane.ThinPool, error) {
	if f := r.during; f != nil {
		r.during = nil
		f()
	}
	return r.Fake.ThinPools(ctx, name, uuid)
}

// A disk replaced while a pass looks at the pool keeps its slot: the pass doesn't write back the
// members it read before.
func TestReplaceDuringAPassIsKept(t *testing.T) {
	e := newEnv(t)
	e.provision(store.RaidLevel1, "0000:01:00.0", "0000:02:00.0")
	e.fake.FailDisk("0000:02:00.0")
	plane := &racing{Fake: e.fake}
	e.rec = New(e.st, plane, nil, nil)
	e.reconcile()
	c := e.addDisk(&store.Disk{ID: "disk-c", Name: "nvme", Type: store.DiskTypeNVMe, PCIAddress: "0000:03:00.0", SizeBytes: 1 << 40})
	plane.during = func() {
		if _, err := e.st.ReplacePoolMember("pool-1", 1, c.ID); err != nil {
			t.Error(err)
		}
	}
	e.reconcile()
	if p := e.pool(); p.Members[1].DiskID != "disk-c" || p.Members[1].State != store.MemberStateRebuilding {
		t.Fatalf("slot 1 after the pass: %+v", p.Members[1])
	}
}

func TestInRaidIgnoresEmptySlots(t *testing.T) {
	raids := []dataplane.Array{{Members: []dataplane.ArrayMember{{Name: "a"}, {Name: ""}}}}
	if inRaid(raids, "") || !inRaid(raids, "a") {
		t.Fatal("an empty slot has no member")
	}
}

// Restoring lasts until a pass has brought up the pools, not just until one has run.
func TestRestoringUntilThePoolsAreUp(t *testing.T) {
	e := newEnv(t)
	e.provision(store.RaidLevel1, "0000:01:00.0", "0000:02:00.0")
	if !e.rec.Restoring() {
		t.Fatal("not restoring before the first pass")
	}
	e.fake.Fail("Settle", 1)
	e.reconcile()
	if !e.rec.Restoring() {
		t.Fatal("not restoring after a pass that couldn't bring up the pools")
	}
	e.reconcile()
	if e.rec.Restoring() {
		t.Fatal("still restoring")
	}
	e.rec = New(e.st, e.fake, nil, nil)
	e.rec.started = time.Now().Add(-restoreTimeout)
	if e.rec.Restoring() {
		t.Fatal("restoring for ever")
	}
}

// A failed write flags the disk; the flag outlives a restart (md forgets it) until an admin
// clears it, which clears the data plane's too, or another disk takes the slot.
func TestNeedsReplacementPersists(t *testing.T) {
	e := newEnv(t)
	pool, _ := e.provision(store.RaidLevel1, "0000:01:00.0", "0000:02:00.0")
	e.reconcile()
	e.fake.FailWrite("0000:02:00.0")
	e.reconcile()
	p := e.pool()
	if !p.Members[1].NeedsReplacement || p.Members[0].NeedsReplacement || p.HealthStatus != store.HealthStatusOnline ||
		!strings.Contains(p.StatusMessage, "a write to disk disk-b failed") {
		t.Fatalf("flagged: %s %q %+v", p.HealthStatus, p.StatusMessage, p.Members)
	}

	e.fake.Reboot()
	e.reconcile()
	if a, _ := e.fake.Arrays(e.ctx); len(a) != 1 || a[0].Members[1].WriteFailed {
		t.Fatalf("the fake should have forgotten the flag: %+v", a)
	}
	if p := e.pool(); !p.Members[1].NeedsReplacement || p.Members[1].State != store.MemberStateActive {
		t.Fatalf("after a restart: %+v", p.Members)
	}

	if _, err := e.rec.ClearNeedsReplacement(e.ctx, pool.ID, "disk-a"); !errors.Is(err, store.ErrInvalidArgument) {
		t.Fatalf("clearing an unflagged disk: %v", err)
	}
	if _, err := e.rec.ClearNeedsReplacement(e.ctx, pool.ID, "disk-x"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("clearing a disk not in the pool: %v", err)
	}
	// Cleared while the data plane still has it: both go.
	e.fake.FailWrite("0000:02:00.0")
	p, err := e.rec.ClearNeedsReplacement(e.ctx, pool.ID, "disk-b")
	if err != nil || p.Members[1].NeedsReplacement {
		t.Fatalf("clear: %v %+v", err, p)
	}
	e.reconcile()
	if p := e.pool(); p.Members[1].NeedsReplacement || strings.Contains(p.StatusMessage, "a write to") {
		t.Fatalf("after clearing: %q %+v", p.StatusMessage, p.Members)
	}

	// Flagged again, then replaced: the new disk starts clean.
	e.fake.FailWrite("0000:02:00.0")
	e.reconcile()
	if !e.pool().Members[1].NeedsReplacement {
		t.Fatal("not flagged again")
	}
	spare := e.spareDisk("disk-c", "0000:03:00.0")
	if err := e.fake.RemoveMember(e.ctx, e.diskHandle("disk-b")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.ReplacePoolMember(pool.ID, 1, spare.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.fake.AddMember(e.ctx, pool.ArrayName, spare.Handle); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if m := e.pool().Members[1]; m.DiskID != "disk-c" || m.NeedsReplacement {
		t.Fatalf("after the replacement: %+v", m)
	}
}

func (e *env) diskHandle(id string) string {
	e.t.Helper()
	d, err := e.st.GetDisk(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return d.Handle
}
