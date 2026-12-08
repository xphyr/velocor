package reconciler

import (
	"strings"
	"testing"

	"github.com/velocor/velocor/internal/store"
)

// ssdPool builds a pool of SSDs at the given device paths, the way the API does, with a volume.
func (e *env) ssdPool(level store.RaidLevel, paths ...string) *store.Pool {
	e.t.Helper()
	var ids, handles []string
	for _, path := range paths {
		d := e.addDisk(&store.Disk{ID: "ssd-" + path[strings.LastIndex(path, "/")+1:], Name: "sd", Type: store.DiskTypeSSD,
			DevicePath: path, SizeBytes: 1 << 40, BlockSize: 512, WriteCachePolicy: store.WriteCachePolicyDisabled})
		ids, handles = append(ids, d.ID), append(handles, d.Handle)
	}
	pool, _ := e.provisionOn("pool-ssd", "ssd", "vol-ssd", level, ids, handles)
	e.reconcile()
	if p, _ := e.st.GetPool(pool.ID); p.HealthStatus != store.HealthStatusOnline {
		e.t.Fatalf("new pool: %s %q", p.HealthStatus, p.StatusMessage)
	}
	return pool
}

// scanFinds makes the reconciler's hardware scan report SSDs at these paths (ID ssd-<base>).
func (e *env) scanFinds(paths ...string) {
	e.rec.discover = func() ([]*store.Disk, error) {
		var out []*store.Disk
		for _, path := range paths {
			out = append(out, &store.Disk{ID: "ssd-" + path[strings.LastIndex(path, "/")+1:], Name: "sd", Type: store.DiskTypeSSD,
				DevicePath: path, SizeBytes: 1 << 40, BlockSize: 512, HealthStatus: store.HealthStatusOnline})
		}
		return out, nil
	}
}

func TestMirrorUnderNewDiskIDsComesBack(t *testing.T) {
	e := newEnv(t)
	pool := e.ssdPool(store.RaidLevel1, "/dev/disk/by-id/ata-a", "/dev/disk/by-id/ata-b")
	old := append([]string{}, pool.DiskIDs...)

	// Both disks move to another controller: new paths, new IDs, same contents.
	e.fake.Reboot()
	e.fake.MoveDisk("/dev/disk/by-id/ata-a", "/dev/disk/by-id/wwn-x")
	e.fake.MoveDisk("/dev/disk/by-id/ata-b", "/dev/disk/by-id/wwn-y")
	e.scanFinds("/dev/disk/by-id/wwn-x", "/dev/disk/by-id/wwn-y")
	e.reconcile()
	e.reconcile() // assembles once both are claimed

	p, _ := e.st.GetPool(pool.ID)
	if p.HealthStatus != store.HealthStatusOnline {
		t.Fatalf("pool after the move: %s %q", p.HealthStatus, p.StatusMessage)
	}
	if strings.Join(p.DiskIDs, ",") != "ssd-wwn-x,ssd-wwn-y" {
		t.Fatalf("members %v, want the new IDs", p.DiskIDs)
	}
	for _, id := range p.DiskIDs {
		d, err := e.st.GetDisk(id)
		if err != nil {
			t.Fatal(err)
		}
		if !d.Claimed || d.PoolID != pool.ID || d.WriteCachePolicy != store.WriteCachePolicyDisabled {
			t.Fatalf("new disk %s: %+v", id, d)
		}
	}
	for _, id := range old {
		if _, err := e.st.GetDisk(id); err == nil {
			t.Fatalf("old record %s still there", id)
		}
	}
	if v, _ := e.st.GetVolume("vol-ssd"); v.HealthStatus != store.HealthStatusOnline {
		t.Fatalf("volume: %s %q", v.HealthStatus, v.StatusMessage)
	}

	// And again after another reboot and scan.
	e.fake.Reboot()
	e.reconcile()
	e.reconcile()
	if p, _ := e.st.GetPool(pool.ID); p.HealthStatus != store.HealthStatusOnline {
		t.Fatalf("after another reboot: %s %q", p.HealthStatus, p.StatusMessage)
	}
}

func TestOneMovedMirrorMemberComesBack(t *testing.T) {
	e := newEnv(t)
	pool := e.ssdPool(store.RaidLevel1, "/dev/disk/by-id/ata-a", "/dev/disk/by-id/ata-b")
	e.fake.Reboot()
	e.fake.MoveDisk("/dev/disk/by-id/ata-b", "/dev/disk/by-id/wwn-y")
	e.scanFinds("/dev/disk/by-id/ata-a", "/dev/disk/by-id/wwn-y")
	e.reconcile()
	e.reconcile()
	p, _ := e.st.GetPool(pool.ID)
	if p.HealthStatus != store.HealthStatusOnline || strings.Join(p.DiskIDs, ",") != "ssd-ata-a,ssd-wwn-y" {
		t.Fatalf("pool: %s %q %v", p.HealthStatus, p.StatusMessage, p.DiskIDs)
	}
}

// md's metadata names each member's slot, so a stripe whose disks all moved comes back too.
func TestMovedStripeComesBack(t *testing.T) {
	e := newEnv(t)
	pool := e.ssdPool(store.RaidLevel0, "/dev/disk/by-id/ata-a", "/dev/disk/by-id/ata-b")
	e.fake.Reboot()
	e.fake.MoveDisk("/dev/disk/by-id/ata-a", "/dev/disk/by-id/wwn-x")
	e.fake.MoveDisk("/dev/disk/by-id/ata-b", "/dev/disk/by-id/wwn-y")
	e.scanFinds("/dev/disk/by-id/wwn-x", "/dev/disk/by-id/wwn-y")
	e.reconcile()
	e.reconcile()
	p, _ := e.st.GetPool(pool.ID)
	if p.HealthStatus != store.HealthStatusOnline || strings.Join(p.DiskIDs, ",") != "ssd-wwn-x,ssd-wwn-y" {
		t.Fatalf("pool: %s %q %v", p.HealthStatus, p.StatusMessage, p.DiskIDs)
	}
}

// One of two moved members back: relinked (its metadata says which it is), but the array waits for
// the other, which may hold the newer copy.
func TestMovedMirrorWaitsForEveryMember(t *testing.T) {
	e := newEnv(t)
	pool := e.ssdPool(store.RaidLevel1, "/dev/disk/by-id/ata-a", "/dev/disk/by-id/ata-b")
	e.fake.Reboot()
	e.fake.MoveDisk("/dev/disk/by-id/ata-a", "/dev/disk/by-id/wwn-x")
	e.fake.RemoveDisk("/dev/disk/by-id/ata-b")
	e.scanFinds("/dev/disk/by-id/wwn-x")
	e.reconcile()
	e.reconcile()
	if p, _ := e.st.GetPool(pool.ID); p.HealthStatus != store.HealthStatusUnavailable {
		t.Fatalf("pool: %s %q", p.HealthStatus, p.StatusMessage)
	}
	if n := e.fake.CallCount("StartDegraded"); n != 0 {
		t.Fatal("started without the missing member")
	}
}

// A disk that left the array earlier and turns up under a new ID isn't taken back in: the member
// still in place has newer metadata.
func TestMovedStaleMemberIsNotRelinked(t *testing.T) {
	e := newEnv(t)
	pool := e.ssdPool(store.RaidLevel1, "/dev/disk/by-id/ata-a", "/dev/disk/by-id/ata-b")
	e.fake.RemoveDisk("/dev/disk/by-id/ata-b") // pulled while running: the array goes on without it
	e.reconcile()
	e.fake.Reboot()
	e.fake.MoveDisk("/dev/disk/by-id/ata-b", "/dev/disk/by-id/wwn-y")
	e.fake.AddDisk("/dev/disk/by-id/wwn-y")
	e.scanFinds("/dev/disk/by-id/ata-a", "/dev/disk/by-id/wwn-y")
	e.reconcile()
	e.reconcile()
	p, _ := e.st.GetPool(pool.ID)
	if p.HealthStatus != store.HealthStatusDegraded {
		t.Fatalf("pool: %s %q", p.HealthStatus, p.StatusMessage)
	}
	if d, err := e.st.GetDisk("ssd-wwn-y"); err != nil || d.Claimed || d.PoolID != "" {
		t.Fatalf("the stale disk was taken back: %+v %v", d, err)
	}
}

// nvmePool builds a pool of NVMe drives in these PCIe slots (ID nvme-<bdf>), with a volume.
func (e *env) nvmePool(level store.RaidLevel, bdfs ...string) *store.Pool {
	e.t.Helper()
	var ids, handles []string
	for _, bdf := range bdfs {
		d := e.addDisk(nvmeDisk(bdf, "SN-"+bdf))
		ids, handles = append(ids, d.ID), append(handles, d.Handle)
	}
	pool, _ := e.provisionOn("pool-nvme", "nvme", "vol-nvme", level, ids, handles)
	e.reconcile()
	if p, _ := e.st.GetPool(pool.ID); p.HealthStatus != store.HealthStatusOnline {
		e.t.Fatalf("new pool: %s %q", p.HealthStatus, p.StatusMessage)
	}
	return pool
}

func nvmeDisk(bdf, serial string) *store.Disk {
	return &store.Disk{ID: "nvme-" + strings.NewReplacer(":", "-", ".", "-").Replace(bdf), Name: "nvme", Type: store.DiskTypeNVMe,
		PCIAddress: bdf, DevicePath: "/dev/nvme-" + bdf, SerialNumber: serial, SizeBytes: 1 << 40, BlockSize: 512,
		HealthStatus: store.HealthStatusOnline, WriteCachePolicy: store.WriteCachePolicyDisabled}
}

// scanFindsNVMe makes the hardware scan report NVMe drives: slot -> serial.
func (e *env) scanFindsNVMe(slots map[string]string) {
	e.rec.discover = func() ([]*store.Disk, error) {
		var out []*store.Disk
		for bdf, serial := range slots {
			d := nvmeDisk(bdf, serial)
			d.WriteCachePolicy = ""
			out = append(out, d)
		}
		return out, nil
	}
}

// An NVMe drive's ID is its PCIe slot: one moved to another slot comes back under a new ID
// and is relinked, and the move is recorded (docs/review-history.md P1-14).
func TestMovedNVMeMemberComesBack(t *testing.T) {
	e := newEnv(t)
	pool := e.nvmePool(store.RaidLevel1, "0000:03:00.0", "0000:04:00.0")
	e.fake.Reboot()
	e.fake.MoveDisk("0000:04:00.0", "0000:07:00.0")
	e.scanFindsNVMe(map[string]string{"0000:03:00.0": "SN-0000:03:00.0", "0000:07:00.0": "SN-0000:04:00.0"})
	e.reconcile()
	e.reconcile()
	p, _ := e.st.GetPool(pool.ID)
	if p.HealthStatus != store.HealthStatusOnline || strings.Join(p.DiskIDs, ",") != "nvme-0000-03-00-0,nvme-0000-07-00-0" {
		t.Fatalf("pool: %s %q %v", p.HealthStatus, p.StatusMessage, p.DiskIDs)
	}
	mv := p.LastMove
	if mv == nil || mv.Slot != 1 || mv.OldDiskID != "nvme-0000-04-00-0" || mv.NewDiskID != "nvme-0000-07-00-0" || mv.Serial != "SN-0000:04:00.0" || mv.At.IsZero() {
		t.Fatalf("last move: %+v", mv)
	}
	if d, _ := e.st.GetDisk("nvme-0000-07-00-0"); d == nil || !d.Claimed || d.WriteCachePolicy != store.WriteCachePolicyDisabled {
		t.Fatalf("new record: %+v", d)
	}
}

// A drive moved, and another (blank) drive put into its old slot: the slot's ID now names the
// blank drive, which isn't a member; the moved drive is relinked and the blank one left alone.
func TestMovedNVMeMemberWithAnotherDriveInItsSlot(t *testing.T) {
	e := newEnv(t)
	pool := e.nvmePool(store.RaidLevel1, "0000:03:00.0", "0000:04:00.0")
	e.fake.Reboot()
	e.fake.MoveDisk("0000:04:00.0", "0000:07:00.0")
	e.fake.AddDisk("0000:04:00.0") // a new, blank drive
	e.scanFindsNVMe(map[string]string{"0000:03:00.0": "SN-0000:03:00.0", "0000:04:00.0": "SN-NEW", "0000:07:00.0": "SN-0000:04:00.0"})
	e.reconcile()
	e.reconcile()
	e.reconcile()
	p, _ := e.st.GetPool(pool.ID)
	if p.HealthStatus != store.HealthStatusOnline || strings.Join(p.DiskIDs, ",") != "nvme-0000-03-00-0,nvme-0000-07-00-0" {
		t.Fatalf("pool: %s %q %v", p.HealthStatus, p.StatusMessage, p.DiskIDs)
	}
	if p.LastMove == nil || p.LastMove.OldDiskID != "nvme-0000-04-00-0" {
		t.Fatalf("last move: %+v", p.LastMove)
	}
	blank, err := e.st.GetDisk("nvme-0000-04-00-0")
	if err != nil || blank.Claimed || blank.PoolID != "" || blank.SerialNumber != "SN-NEW" {
		t.Fatalf("the blank drive in the old slot: %+v %v", blank, err)
	}
}

// Both members present in their slots (the array waits for nothing): nothing is relinked.
func TestNVMeMembersInPlaceAreLeftAlone(t *testing.T) {
	e := newEnv(t)
	pool := e.nvmePool(store.RaidLevel1, "0000:03:00.0", "0000:04:00.0")
	e.fake.Reboot()
	e.fake.AddDisk("0000:09:00.0") // an unrelated blank drive
	e.scanFindsNVMe(map[string]string{"0000:03:00.0": "SN-0000:03:00.0", "0000:04:00.0": "SN-0000:04:00.0", "0000:09:00.0": "SN-X"})
	e.reconcile()
	e.reconcile()
	p, _ := e.st.GetPool(pool.ID)
	if p.HealthStatus != store.HealthStatusOnline || p.LastMove != nil || strings.Join(p.DiskIDs, ",") != "nvme-0000-03-00-0,nvme-0000-04-00-0" {
		t.Fatalf("pool: %s %q %v %+v", p.HealthStatus, p.StatusMessage, p.DiskIDs, p.LastMove)
	}
}
