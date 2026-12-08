package kernelplane

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/kernel"
)

// md's RAID10 layout number for near-2 (two copies, adjacent): the only one velod creates.
const raid10Near2 = 0x102

// md's RAID5/6 layout number for left-symmetric, mdadm's default and the only one velod creates.
const leftSymmetric = 2

// unreadable is the part of an array no in-sync member can supply: the ranges md's bad-block
// logs hold on every copy (on the only copy, for RAID0). md fails reads there until the data is
// written again, so whatever was there is lost. Members that aren't in sync (being rebuilt,
// spares, failed) hold no usable copy. Ranges are in array sectors, sorted and merged; located
// is false where the layout isn't worked out (RAID0 over members of different sizes, which md
// lays out in zones), with sectors still the total.
type unreadable struct {
	ranges  []kernel.SectorRange
	sectors uint64
	located bool
}

func unreadableOf(st *kernel.ArrayStatus) unreadable {
	bad := map[int][]kernel.SectorRange{}
	inSync := map[int]bool{}
	var sizes []uint64
	for _, m := range st.Members {
		if m.Slot >= 0 && m.Has("in_sync") && !m.Has("faulty") {
			inSync[m.Slot] = true
			bad[m.Slot] = m.BadBlocks
			sizes = append(sizes, m.Size)
		}
	}
	var lost []kernel.SectorRange
	switch st.Level {
	case "raid0":
		n, chunk := uint64(st.RaidDisks), st.ChunkSectors
		equal := len(sizes) > 0 && !slices.ContainsFunc(sizes, func(s uint64) bool { return s != sizes[0] })
		if !equal || chunk == 0 {
			var total uint64
			for _, rs := range bad {
				total += sum(rs)
			}
			return unreadable{sectors: total}
		}
		// One zone: chunk c of the array is chunk c/n of member c%n.
		for slot, rs := range bad {
			for _, r := range rs {
				eachChunk(r, chunk, func(row, in, n2 uint64) {
					lost = append(lost, kernel.SectorRange{Start: (row*n+uint64(slot))*chunk + in, Sectors: n2})
				})
			}
		}
	case "raid1":
		first := true
		for slot := range st.RaidDisks {
			if !inSync[slot] {
				continue
			}
			if first {
				lost, first = slices.Clone(bad[slot]), false
			} else {
				lost = intersect(lost, bad[slot])
			}
		}
	case "raid10":
		if st.Layout != raid10Near2 || st.ChunkSectors == 0 || st.RaidDisks < 2 {
			return unreadable{located: true} // not a layout velod makes: not worked out
		}
		lost = raid10Near2Lost(uint64(st.RaidDisks), st.ChunkSectors, inSync, bad)
	case "raid5", "raid6":
		parity := 1
		if st.Level == "raid6" {
			parity = 2
		}
		if st.Layout != leftSymmetric || st.ChunkSectors == 0 || st.RaidDisks <= parity {
			return unreadable{located: true} // not a layout velod makes: not worked out
		}
		lost = parityLost(st.RaidDisks, parity, st.ChunkSectors, inSync, bad)
	default:
		return unreadable{located: true}
	}
	lost = merge(lost)
	return unreadable{ranges: lost, sectors: sum(lost), located: true}
}

// raid10Near2Lost: near-2 lays the chunks out two by two along the members, row after row:
// chunk positions p = row*n + slot, with positions 2k and 2k+1 holding the two copies of array
// chunk k (with an odd number of members a pair spans the end of one row and the start of the
// next). A bad range is lost where its other copy is bad too, or not in sync.
func raid10Near2Lost(n, chunk uint64, inSync map[int]bool, bad map[int][]kernel.SectorRange) []kernel.SectorRange {
	var lost []kernel.SectorRange
	for slot, rs := range bad {
		for _, r := range rs {
			eachChunk(r, chunk, func(row, in, size uint64) {
				p := row*n + uint64(slot)
				q := p ^ 1 // the other copy's position
				qslot, qstart := int(q%n), (q/n)*chunk+in
				arrayStart := (p/2)*chunk + in
				if !inSync[qslot] {
					lost = append(lost, kernel.SectorRange{Start: arrayStart, Sectors: size})
					return
				}
				for _, x := range intersect([]kernel.SectorRange{{Start: qstart, Sectors: size}}, bad[qslot]) {
					lost = append(lost, kernel.SectorRange{Start: arrayStart + x.Start - qstart, Sectors: x.Sectors})
				}
			})
		}
	}
	return lost // each piece found from both copies: merge takes it once
}

// parityLost: a stripe of RAID5 (parity 1) or RAID6 (parity 2) can lose as many of its chunks as
// it has parity; where more members than that have a bad block (or aren't in sync), the data
// chunks among them are lost. Left-symmetric puts stripe r's P on member n-1-r%n, Q (RAID6) on the
// one after it, and data chunk i on the (i+1)th (RAID5) or (i+2)th (RAID6) member after P, so
// data chunk i of stripe r is array chunk r*(n-parity)+i.
func parityLost(n, parity int, chunk uint64, inSync map[int]bool, bad map[int][]kernel.SectorRange) []kernel.SectorRange {
	rows := map[uint64]bool{}
	for _, rs := range bad {
		for _, r := range rs {
			eachChunk(r, chunk, func(row, _, _ uint64) { rows[row] = true })
		}
	}
	data := uint64(n - parity)
	var lost []kernel.SectorRange
	for row := range rows {
		// The members' bad parts of this stripe, as offsets within the chunk; a member not in
		// sync has none of it.
		cut := []uint64{0, chunk}
		gone := map[int][]kernel.SectorRange{}
		for slot := range n {
			if !inSync[slot] {
				gone[slot] = []kernel.SectorRange{{Start: 0, Sectors: chunk}}
				continue
			}
			for _, x := range intersect([]kernel.SectorRange{{Start: row * chunk, Sectors: chunk}}, bad[slot]) {
				in := kernel.SectorRange{Start: x.Start - row*chunk, Sectors: x.Sectors}
				gone[slot] = append(gone[slot], in)
				cut = append(cut, in.Start, in.Start+in.Sectors)
			}
		}
		slices.Sort(cut)
		cut = slices.Compact(cut)
		pd := n - 1 - int(row%uint64(n))
		for j := 0; j+1 < len(cut); j++ {
			piece := kernel.SectorRange{Start: cut[j], Sectors: cut[j+1] - cut[j]}
			var missing []int
			for slot, rs := range gone {
				if len(intersect([]kernel.SectorRange{piece}, rs)) > 0 {
					missing = append(missing, slot)
				}
			}
			if len(missing) <= parity {
				continue
			}
			for _, slot := range missing {
				i := (slot - pd - parity + 2*n) % n // its data index; parity members come out >= n-parity
				if i >= n-parity {
					continue
				}
				lost = append(lost, kernel.SectorRange{Start: (row*data+uint64(i))*chunk + piece.Start, Sectors: piece.Sectors})
			}
		}
	}
	return lost
}

// eachChunk calls fn for the parts of r within one chunk each: the chunk's row on the member,
// the offset in it, and the part's size.
func eachChunk(r kernel.SectorRange, chunk uint64, fn func(row, in, size uint64)) {
	for s, end := r.Start, r.Start+r.Sectors; s < end; {
		in := s % chunk
		size := min(end-s, chunk-in)
		fn(s/chunk, in, size)
		s += size
	}
}

// intersect returns the parts of a that are also in b.
func intersect(a, b []kernel.SectorRange) []kernel.SectorRange {
	var out []kernel.SectorRange
	for _, x := range a {
		for _, y := range b {
			lo, hi := max(x.Start, y.Start), min(x.Start+x.Sectors, y.Start+y.Sectors)
			if lo < hi {
				out = append(out, kernel.SectorRange{Start: lo, Sectors: hi - lo})
			}
		}
	}
	return merge(out)
}

// merge sorts ranges and joins those that overlap or touch.
func merge(rs []kernel.SectorRange) []kernel.SectorRange {
	slices.SortFunc(rs, func(a, b kernel.SectorRange) int { return cmp.Compare(a.Start, b.Start) })
	var out []kernel.SectorRange
	for _, r := range rs {
		if n := len(out); n > 0 && out[n-1].Start+out[n-1].Sectors >= r.Start {
			out[n-1].Sectors = max(out[n-1].Start+out[n-1].Sectors, r.Start+r.Sectors) - out[n-1].Start
			continue
		}
		out = append(out, r)
	}
	return out
}

func sum(rs []kernel.SectorRange) uint64 {
	var n uint64
	for _, r := range rs {
		n += r.Sectors
	}
	return n
}

// lostDataTTL is how long LostData's answer is kept while the lost ranges stay the same: working
// it out dumps the thin pool's mappings, and what they point at changes only as the volumes
// over the lost range are written, discarded or deleted.
const lostDataTTL = 10 * time.Minute

type lostData struct {
	key string
	at  time.Time
	out []dataplane.LostExtent
}

// LostData maps the array's unreadable ranges to what held them: LVM's extents, then within
// the thin pool's data the volumes and snapshots mapping those blocks (kernel.RangeOwners).
func (p *Plane) LostData(ctx context.Context, array string) ([]dataplane.LostExtent, error) {
	st, err := p.k.ArrayStatus(array)
	if err != nil {
		return nil, notFound("array %s not found", array)
	}
	u := unreadableOf(st)
	if u.sectors == 0 {
		return nil, nil
	}
	if !u.located {
		return []dataplane.LostExtent{{Kind: dataplane.LostUnlocated, Length: u.sectors * 512}}, nil
	}
	key := fmt.Sprint(u.ranges)
	p.mu.Lock()
	c, ok := p.lost[array]
	p.mu.Unlock()
	if ok && c.key == key && time.Since(c.at) < lostDataTTL {
		return c.out, nil
	}
	out, err := p.lostData(ctx, array, u)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.lost == nil {
		p.lost = map[string]lostData{}
	}
	p.lost[array] = lostData{key: key, at: time.Now(), out: out}
	p.mu.Unlock()
	return out, nil
}

func (p *Plane) lostData(ctx context.Context, array string, u unreadable) ([]dataplane.LostExtent, error) {
	vgs, err := p.k.ListVGs(ctx)
	if err != nil {
		return nil, err
	}
	// The volume group with a PV on this array (a pool may span several arrays: L-7).
	vg, pv := "", ""
	for _, g := range vgs {
		for _, d := range g.PVs {
			if p.arrayName(d) == array {
				vg, pv = g.Name, d
			}
		}
	}
	if vg == "" { // no volume group on it (yet): nothing to map onto
		return []dataplane.LostExtent{{Kind: dataplane.LostUnlocated, Length: u.sectors * 512}}, nil
	}
	ranges := make([]kernel.Extent, len(u.ranges))
	for i, r := range u.ranges {
		ranges[i] = kernel.Extent{Offset: r.Start * 512, Length: r.Sectors * 512}
	}
	owners, err := p.k.RangeOwners(ctx, vg, pv, thinLV, ranges)
	if err != nil {
		return nil, err
	}
	lvs, err := p.k.ListVolumes(ctx, vg)
	if err != nil {
		return nil, err
	}
	var out []dataplane.LostExtent
	for _, o := range owners {
		e := dataplane.LostExtent{Offset: o.Offset, Length: o.Length}
		switch o.Kind {
		case kernel.OwnerThin:
			j := slices.IndexFunc(lvs, func(lv kernel.LV) bool { return lv.SegType == "thin" && lv.ThinID == o.ThinID })
			if j < 0 {
				e.Kind, e.Name = dataplane.LostOther, fmt.Sprintf("thin device %d", o.ThinID)
			} else {
				e.Kind, e.UUID = dataplane.LostVolume, volumeUUID(lvs[j])
			}
		case kernel.OwnerThinMetadata:
			e.Kind = dataplane.LostThinMetadata
		case kernel.OwnerLVMMetadata:
			e.Kind = dataplane.LostLVMMetadata
		case kernel.OwnerLV:
			j := slices.IndexFunc(lvs, func(lv kernel.LV) bool { return lv.Name == o.LV })
			switch {
			case o.LV == metaLV:
				e.Kind = dataplane.LostPoolMetadata
			case j >= 0 && isVolume(lvs[j]): // a thick volume
				e.Kind, e.UUID = dataplane.LostVolume, volumeUUID(lvs[j])
			default:
				e.Kind, e.Name = dataplane.LostOther, o.LV
			}
		default: // free space, the spare metadata copy: nothing lost
			continue
		}
		out = append(out, e)
	}
	return out, nil
}
