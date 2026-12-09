package store

import (
	"errors"
	"slices"
	"testing"
)

func TestAddAndRemovePoolArray(t *testing.T) {
	st := memberTestPool(t)
	if _, err := st.MutatePool("p1", func(p *Pool) error { p.ArrayName = "raid_p1"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertDisk(&Disk{ID: "d4", Type: DiskTypeSSD}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		array string
		disks []string
		want  error
	}{
		{"raid_p1_2", []string{"d3"}, ErrInUse},                 // not the next name
		{"raid_p1_1", nil, ErrInvalidArgument},                  // no disks
		{"raid_p1_1", []string{"d3", "d3"}, ErrInvalidArgument}, // twice
		{"raid_p1_1", []string{"d3", "d4"}, ErrInvalidArgument}, // d4 unclaimed
		{"raid_p1_1", []string{"d3", "d1"}, ErrInUse},           // d1 in the pool
		{"raid_p1_1", []string{"boot", "d3"}, ErrBootDeviceProtected},
	} {
		if _, err := st.AddPoolArray("p1", c.array, c.disks); !errors.Is(err, c.want) {
			t.Errorf("%s %v: %v, want %v", c.array, c.disks, err, c.want)
		}
	}
	if d, _ := st.GetDisk("d3"); d.PoolID != "" {
		t.Fatal("a refused add bound d3")
	}

	if _, err := st.ClaimDisk("d4", DiskDriverStateKernel, "/dev/disk/by-id/d4"); err != nil {
		t.Fatal(err)
	}
	p, err := st.AddPoolArray("p1", "raid_p1_1", []string{"d3", "d4"})
	if err != nil {
		t.Fatal(err)
	}
	want := []PoolMember{
		{Slot: 0, DiskID: "d1", State: MemberStateActive},
		{Slot: 1, DiskID: "d2", State: MemberStateActive},
		{Slot: 2, Array: 1, DiskID: "d3", State: MemberStateActive},
		{Slot: 3, Array: 1, DiskID: "d4", State: MemberStateActive},
	}
	if !slices.Equal(p.Members, want) || !slices.Equal(PoolArrays(p), []string{"raid_p1", "raid_p1_1"}) {
		t.Fatalf("after adding: %+v %v", p.Members, PoolArrays(p))
	}
	if !slices.Equal(p.DiskIDs, []string{"d1", "d2", "d3", "d4"}) {
		t.Fatalf("disk IDs %v", p.DiskIDs)
	}
	if d, _ := st.GetDisk("d4"); d.PoolID != "p1" {
		t.Fatalf("d4 not bound: %+v", d)
	}
	if local, base := ArrayMembers(p.Members, 1); base != 2 || len(local) != 2 || local[0].DiskID != "d3" {
		t.Fatalf("array 1: %+v base %d", local, base)
	}
	if NextArrayName(p) != "raid_p1_2" || ArrayIndex(p, "raid_p1_1") != 1 || ArrayIndex(p, "raid_x") != -1 {
		t.Fatalf("next %s", NextArrayName(p))
	}

	if _, err := st.RemovePoolArray("p1", "raid_p1"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("removing the first array: %v", err)
	}
	if p, err = st.RemovePoolArray("p1", "raid_p1_1"); err != nil {
		t.Fatal(err)
	}
	if len(p.Members) != 2 || len(p.MoreArrays) != 0 {
		t.Fatalf("after removing: %+v", p)
	}
	for _, id := range []string{"d3", "d4"} {
		if d, _ := st.GetDisk(id); d.PoolID != "" || !d.Claimed {
			t.Fatalf("%s after removing the array: %+v", id, d)
		}
	}
}

func TestArrayPoolID(t *testing.T) {
	for name, want := range map[string]string{
		"raid_pool-ab12":   "pool-ab12",
		"raid_pool-ab12_3": "pool-ab12",
		"md127":            "",
		"lvs_pool-ab12":    "",
	} {
		if got := ArrayPoolID(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}
