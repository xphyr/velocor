package kernelplane

import (
	"slices"
	"testing"

	"github.com/velocor/velocor/internal/kernel"
)

func br(start, sectors uint64) kernel.SectorRange {
	return kernel.SectorRange{Start: start, Sectors: sectors}
}

func member(slot int, state string, bad ...kernel.SectorRange) kernel.MemberStatus {
	return kernel.MemberStatus{Device: "x", Slot: slot, State: []string{state}, BadBlocks: bad}
}

func parity(level, n int, ms ...kernel.MemberStatus) *kernel.ArrayStatus {
	return &kernel.ArrayStatus{Level: "raid" + string(rune('0'+level)), RaidDisks: n, Layout: leftSymmetric, ChunkSectors: 128, Members: ms}
}

func TestUnreadableSectors(t *testing.T) {
	raid10 := func(n int, ms ...kernel.MemberStatus) *kernel.ArrayStatus {
		return &kernel.ArrayStatus{Level: "raid10", RaidDisks: n, Layout: raid10Near2, ChunkSectors: 128, Members: ms}
	}
	for _, tc := range []struct {
		name string
		st   *kernel.ArrayStatus
		want uint64
	}{
		{"raid1: bad on one copy only", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(1000, 8)), member(1, "in_sync")}}, 0},
		{"raid1: the same range on both copies (P0-7 after the rebuild)", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(4194304, 8)), member(1, "in_sync", br(4194304, 8))}}, 8},
		{"raid1: overlapping ranges: only the overlap", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(1000, 16), br(5000, 8)), member(1, "in_sync", br(1008, 16))}}, 8},
		{"raid1: degraded, bad on the last copy", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(1000, 8))}}, 8},
		{"raid1: the rebuild target holds no copy yet", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(1000, 8)), member(1, "spare")}}, 8},
		{"raid1: three copies, two bad", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 3, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(1000, 8)), member(1, "in_sync", br(1000, 8)), member(2, "in_sync")}}, 0},
		{"raid0: every bad block", &kernel.ArrayStatus{Level: "raid0", RaidDisks: 2, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(1000, 8)), member(1, "in_sync", br(50, 4))}}, 12},
		// Four members: pairs (0,1) and (2,3), at the same offsets.
		{"raid10/4: bad on both copies of a chunk", raid10(4, member(0, "in_sync", br(10, 8)), member(1, "in_sync", br(12, 8)),
			member(2, "in_sync"), member(3, "in_sync")), 6},
		{"raid10/4: bad on two members of different pairs", raid10(4, member(0, "in_sync", br(10, 8)), member(1, "in_sync"),
			member(2, "in_sync", br(10, 8)), member(3, "in_sync")), 0},
		{"raid10/4: the other copy missing", raid10(4, member(0, "in_sync", br(10, 8)), member(2, "in_sync"), member(3, "in_sync")), 8},
		// Five members: position 4 (slot 4, row 0) pairs with position 5 (slot 0, row 1).
		{"raid10/5: a pair across rows", raid10(5, member(0, "in_sync", br(128+5, 4)), member(1, "in_sync"), member(2, "in_sync"),
			member(3, "in_sync"), member(4, "in_sync", br(5, 4))), 4},
		{"raid10/5: same offsets, but not copies of each other", raid10(5, member(0, "in_sync", br(5, 4)), member(1, "in_sync"), member(2, "in_sync"),
			member(3, "in_sync"), member(4, "in_sync", br(5, 4))), 0},
		{"raid10/4: a range across a chunk boundary", raid10(4, member(0, "in_sync", br(120, 16)), member(1, "in_sync", br(124, 4)),
			member(2, "in_sync"), member(3, "in_sync")), 4},
		{"raid10: another layout isn't worked out", &kernel.ArrayStatus{Level: "raid10", RaidDisks: 4, Layout: 0x201, ChunkSectors: 128,
			Members: []kernel.MemberStatus{member(0, "in_sync", br(10, 8)), member(1, "in_sync", br(10, 8))}}, 0},
	} {
		if got := unreadableOf(tc.st); got.sectors != tc.want {
			t.Errorf("%s: %d sectors, want %d", tc.name, got.sectors, tc.want)
		}
	}
}

// Where in the array the lost ranges are: what the volumes are mapped from.
func TestUnreadableRanges(t *testing.T) {
	raid10 := func(n int, ms ...kernel.MemberStatus) *kernel.ArrayStatus {
		return &kernel.ArrayStatus{Level: "raid10", RaidDisks: n, Layout: raid10Near2, ChunkSectors: 128, Members: ms}
	}
	for _, tc := range []struct {
		name    string
		st      *kernel.ArrayStatus
		want    []kernel.SectorRange
		located bool
	}{
		{"raid1: member sectors are array sectors", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, Members: []kernel.MemberStatus{
			member(0, "in_sync", br(4194304, 8), br(100, 8)), member(1, "in_sync", br(4194304, 8))}}, []kernel.SectorRange{br(4194304, 8)}, true},
		// Two members, 128-sector chunks: member 1's row 2 is array chunk 5.
		{"raid0: striped", &kernel.ArrayStatus{Level: "raid0", RaidDisks: 2, ChunkSectors: 128, Members: []kernel.MemberStatus{
			member(0, "in_sync"), member(1, "in_sync", br(2*128+10, 4))}}, []kernel.SectorRange{br(5*128+10, 4)}, true},
		{"raid0: members of different sizes: zones, not located", &kernel.ArrayStatus{Level: "raid0", RaidDisks: 2, ChunkSectors: 128, Members: []kernel.MemberStatus{
			{Device: "a", Slot: 0, State: []string{"in_sync"}, Size: 1000}, {Device: "b", Slot: 1, State: []string{"in_sync"}, Size: 2000, BadBlocks: []kernel.SectorRange{br(5, 4)}}}},
			nil, false},
		// Four members: row 1 of members 2 and 3 holds array chunk 3.
		{"raid10/4: chunk 3", raid10(4, member(0, "in_sync"), member(1, "in_sync"), member(2, "in_sync", br(128+10, 8)),
			member(3, "in_sync", br(128+12, 8))), []kernel.SectorRange{br(3*128+12, 6)}, true},
		// Five members: position 4 (member 4, row 0) and 5 (member 0, row 1) hold array chunk 2.
		{"raid10/5: across rows", raid10(5, member(0, "in_sync", br(128+5, 4)), member(1, "in_sync"), member(2, "in_sync"),
			member(3, "in_sync"), member(4, "in_sync", br(5, 4))), []kernel.SectorRange{br(2*128+5, 4)}, true},
		// RAID5 of three, left-symmetric: stripe 0 has P on member 2 and data chunks 0, 1 on
		// members 0, 1; stripe 1 has P on member 1, chunk 2 on member 2 and chunk 3 on member 0.
		{"raid5/3: two data chunks of a stripe, where they overlap", parity(5, 3, member(0, "in_sync", br(10, 8)), member(1, "in_sync", br(12, 8)),
			member(2, "in_sync")), []kernel.SectorRange{br(12, 6), br(128+12, 6)}, true},
		{"raid5/3: a data chunk and the parity", parity(5, 3, member(0, "in_sync", br(10, 8)), member(1, "in_sync"),
			member(2, "in_sync", br(10, 8))), []kernel.SectorRange{br(10, 8)}, true},
		{"raid5/3: degraded: the missing member's chunk goes too", parity(5, 3, member(0, "in_sync", br(128+10, 8)), member(1, "in_sync")),
			[]kernel.SectorRange{br(2*128+10, 8), br(3*128+10, 8)}, true},
		{"raid5/3: bad on two members at different places", parity(5, 3, member(0, "in_sync", br(10, 8)), member(1, "in_sync", br(40, 8)),
			member(2, "in_sync")), nil, true},
		// RAID6 of four: stripe 0 has P on member 3, Q on member 0, chunks 0, 1 on members 1, 2.
		{"raid6/4: two bad members are covered", parity(6, 4, member(0, "in_sync"), member(1, "in_sync", br(10, 8)),
			member(2, "in_sync", br(10, 8)), member(3, "in_sync")), nil, true},
		{"raid6/4: three are not", parity(6, 4, member(0, "in_sync", br(10, 8)), member(1, "in_sync", br(10, 8)),
			member(2, "in_sync", br(10, 8)), member(3, "in_sync")), []kernel.SectorRange{br(10, 8), br(128+10, 8)}, true},
		{"raid6/4: one missing, one bad: still covered", parity(6, 4, member(1, "in_sync", br(10, 8)),
			member(2, "in_sync"), member(3, "in_sync")), nil, true},
		{"raid5: another layout isn't worked out", &kernel.ArrayStatus{Level: "raid5", RaidDisks: 3, Layout: 0, ChunkSectors: 128,
			Members: []kernel.MemberStatus{member(0, "in_sync", br(10, 8)), member(1, "in_sync", br(10, 8))}}, nil, true},
	} {
		got := unreadableOf(tc.st)
		if !slices.Equal(got.ranges, tc.want) || got.located != tc.located {
			t.Errorf("%s: %v (located %v), want %v", tc.name, got.ranges, got.located, tc.want)
		}
	}
}

// A member md flags after a failed write (write_error, want_replacement) is reported as such.
func TestArrayMemberWriteFailed(t *testing.T) {
	dir := t.TempDir()
	p := New(&kernel.Plane{SysRoot: dir, DevRoot: dir}, nil)
	a := p.arrayOf("a", &kernel.ArrayStatus{Level: "raid1", RaidDisks: 3, ArrayState: "clean", Members: []kernel.MemberStatus{
		{Device: "sda", Slot: 0, State: []string{"in_sync"}},
		{Device: "sdb", Slot: 1, State: []string{"in_sync", "write_error", "want_replacement"}, BadBlocks: []kernel.SectorRange{br(64, 8)}},
		{Device: "sdc", Slot: 2, State: []string{"in_sync", "want_replacement"}},
	}})
	if a.Members[0].WriteFailed || !a.Members[1].WriteFailed || !a.Members[2].WriteFailed || a.Members[1].BadBlockBytes != 4096 {
		t.Fatalf("members: %+v", a.Members)
	}
}

func TestGrowable(t *testing.T) {
	in := func(slot int, size uint64) kernel.MemberStatus {
		return kernel.MemberStatus{Device: "x", Slot: slot, State: []string{"in_sync"}, Size: size}
	}
	const comp = 16758784 // 8 GiB disks, as md uses them
	for _, tc := range []struct {
		name string
		st   kernel.ArrayStatus
		want uint64
	}{
		{"same size", kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, ComponentSectors: comp, Members: []kernel.MemberStatus{in(0, comp), in(1, comp)}}, 0},
		{"one replaced", kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, ComponentSectors: comp, Members: []kernel.MemberStatus{in(0, 25147392), in(1, comp)}}, 0},
		{"both replaced (lab: 8 -> 12 GiB)", kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, ComponentSectors: comp, Members: []kernel.MemberStatus{in(0, 25147392), in(1, 25147392)}},
			(25147392 - comp) * 512},
		{"the smaller one counts", kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, ComponentSectors: comp, Members: []kernel.MemberStatus{in(0, 25147392), in(1, comp+2*1024*1024)}},
			1 << 30},
		{"degraded", kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, Degraded: 1, ComponentSectors: comp, Members: []kernel.MemberStatus{in(0, 25147392)}}, 0},
		{"a spare doesn't count", kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, ComponentSectors: comp, Members: []kernel.MemberStatus{in(0, 25147392), in(1, 25147392),
			{Device: "y", Slot: -1, State: []string{"spare"}, Size: comp}}}, (25147392 - comp) * 512},
		{"raid10: not yet", kernel.ArrayStatus{Level: "raid10", RaidDisks: 2, ComponentSectors: comp, Members: []kernel.MemberStatus{in(0, 25147392), in(1, 25147392)}}, 0},
		{"raid5/3: two members' worth", kernel.ArrayStatus{Level: "raid5", RaidDisks: 3, ComponentSectors: comp,
			Members: []kernel.MemberStatus{in(0, comp+2*1024*1024), in(1, comp+2*1024*1024), in(2, comp+2*1024*1024)}}, 2 << 30},
		{"raid6/5: three members' worth", kernel.ArrayStatus{Level: "raid6", RaidDisks: 5, ComponentSectors: comp,
			Members: []kernel.MemberStatus{in(0, comp+2*1024*1024), in(1, comp+2*1024*1024), in(2, comp+2*1024*1024), in(3, comp+2*1024*1024), in(4, comp+2*1024*1024)}}, 3 << 30},
	} {
		if got := growable(&tc.st); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// md's resync (after an unclean stop, or of a new array) is reported with its progress, apart
// from a rebuild, and the array isn't offered for growing meanwhile.
func TestArrayResync(t *testing.T) {
	dir := t.TempDir()
	p := New(&kernel.Plane{SysRoot: dir, DevRoot: dir}, nil)
	in := []kernel.MemberStatus{{Device: "sda", Slot: 0, State: []string{"in_sync"}, Size: 4 << 20}, {Device: "sdb", Slot: 1, State: []string{"in_sync"}, Size: 4 << 20}}
	st := kernel.ArrayStatus{Level: "raid1", RaidDisks: 2, ArrayState: "active", SyncAction: "resync", SyncDone: 250, SyncTotal: 1000,
		ComponentSectors: 1 << 20, Members: in}
	a := p.arrayOf("a", &st)
	if a.Resync == nil || a.Resync.Percent != 25 || a.Rebuild != nil || a.GrowableBytes != 0 {
		t.Fatalf("resyncing: resync %+v rebuild %+v growable %d", a.Resync, a.Rebuild, a.GrowableBytes)
	}
	st.SyncAction, st.SyncDone, st.SyncTotal = "idle", 0, 0
	if a := p.arrayOf("a", &st); a.Resync != nil || a.GrowableBytes == 0 {
		t.Fatalf("idle: resync %+v growable %d", a.Resync, a.GrowableBytes)
	}
}
