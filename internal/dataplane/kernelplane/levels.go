package kernelplane

import (
	"fmt"

	"github.com/velocor/velocor/internal/store"
)

// minDisks: md RAID0, RAID1, RAID10 (near-2 layout: two copies; at least four disks, where it
// stripes over mirrored pairs), RAID5 (single parity, with md's partial parity log) and RAID6
// (double parity, with the write-intent bitmap): TODO.md L-3.
var minDisks = map[store.RaidLevel]int{
	store.RaidLevel0: 1, store.RaidLevel1: 2, store.RaidLevel10: 4, store.RaidLevel5: 3, store.RaidLevel6: 4,
}

func (p *Plane) CheckLevel(l store.RaidLevel, disks int) error {
	n, ok := minDisks[l]
	if !ok {
		return fmt.Errorf("%w: unsupported raid_level %q (the kernel data plane builds RAID0, RAID1, RAID10, RAID5 and RAID6)", store.ErrInvalidArgument, l)
	}
	if disks < n {
		return fmt.Errorf("%w: %s requires at least %d disks", store.ErrInvalidArgument, l, n)
	}
	return nil
}
