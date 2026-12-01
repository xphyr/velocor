package store

import (
	"errors"
	"testing"
	"time"
)

// Lookups by name skip records whose bytes can't hold the name, and stop at the first match: names
// that JSON escapes must still be found, deleted volumes ignored, and the scope respected.
func TestLookupsByName(t *testing.T) {
	st := newTestStore(t)
	for _, p := range []string{"pool-1", "pool-2"} {
		var disks []string
		for _, n := range []string{"a", "b"} {
			id := p + "-disk-" + n
			if err := st.UpsertDisk(&Disk{ID: id, Name: id, Type: DiskTypeSSD, SizeBytes: 1 << 40}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.ClaimDisk(id, DiskDriverStateKernel, id); err != nil {
				t.Fatal(err)
			}
			disks = append(disks, id)
		}
		if err := st.CreatePool(&Pool{ID: p, Name: "pool <" + p + "> & \"co\"", RaidLevel: RaidLevel1, DiskIDs: disks}); err != nil {
			t.Fatal(err)
		}
	}
	name := `pvc "quoted" <a&b> é`
	mk := func(id, pool string) {
		t.Helper()
		if err := st.CreateVolume(&Volume{ID: id, Name: name, PoolID: pool, SizeBytes: 1 << 30}); err != nil {
			t.Fatal(err)
		}
	}
	mk("vol-old", "pool-1")
	now := time.Now()
	if _, err := st.MutateVolume("vol-old", func(v *Volume) error { v.DeletedAt = &now; return nil }); err != nil {
		t.Fatal(err)
	}
	mk("vol-1", "pool-1")
	mk("vol-2", "pool-2")

	for pool, want := range map[string]string{"pool-1": "vol-1", "pool-2": "vol-2"} {
		if v, err := st.GetVolumeByName(pool, name); err != nil || v.ID != want {
			t.Errorf("volume %q in %s: %v %v, want %s", name, pool, v, err, want)
		}
	}
	if _, err := st.GetVolumeByName("pool-1", "pvc"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a name that's only part of another: %v", err)
	}
	if p, err := st.GetPoolByName(`pool <pool-2> & "co"`); err != nil || p.ID != "pool-2" {
		t.Errorf("pool by name: %v %v", p, err)
	}

	if err := st.CreateSnapshot(&Snapshot{ID: "snap-1", Name: name, VolumeID: "vol-2"}); err != nil {
		t.Fatal(err)
	}
	if s, err := st.GetSnapshotByName("vol-2", name); err != nil || s.ID != "snap-1" {
		t.Errorf("snapshot by name: %v %v", s, err)
	}
	if _, err := st.GetSnapshotByName("vol-1", name); !errors.Is(err, ErrNotFound) {
		t.Errorf("snapshot of another volume: %v", err)
	}
}

// The revision moves with every committed write and with nothing else.
func TestRevision(t *testing.T) {
	st := newTestStore(t)
	rev := func() uint64 {
		t.Helper()
		r, err := st.Revision()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, id := range []string{"a", "b"} {
		if err := st.UpsertDisk(&Disk{ID: id, Name: id, Type: DiskTypeSSD, SizeBytes: 1 << 40}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ClaimDisk(id, DiskDriverStateKernel, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreatePool(&Pool{ID: "p", Name: "p", RaidLevel: RaidLevel1, DiskIDs: []string{"a", "b"}}); err != nil {
		t.Fatal(err)
	}
	r0 := rev()
	if _, err := st.ListPools(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MutatePool("p", func(*Pool) error { return ErrSkipWrite }); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MutatePool("p", func(*Pool) error { return nil }); err != nil { // the same bytes
		t.Fatal(err)
	}
	if r := rev(); r != r0 {
		t.Fatalf("reads and writes that change nothing moved the revision: %d -> %d", r0, r)
	}
	if _, err := st.MutatePool("p", func(p *Pool) error { p.Name = "renamed"; return nil }); err != nil {
		t.Fatal(err)
	}
	if r := rev(); r == r0 {
		t.Fatal("a write didn't move the revision")
	}
}
