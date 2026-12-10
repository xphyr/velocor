package kernel

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ResumeSuspendedLVs resumes the LVs of the volume groups vgs that an LVM command left suspended
// when it was killed: LVM suspends a volume while it snapshots it or changes its table, and
// resumes it when done. Until then I/O to it waits, and so does anything that reads every block
// device. It waits for this Plane's LVM commands to finish and holds new ones off meanwhile, so
// what it finds suspended is left over. A table LVM loaded and never swapped in is dropped, and the
// volume group's tables are reloaded from LVM's committed metadata. It returns the devices resumed
// ("vg/lv", with a layer such as "-tpool" where LVM has one).
func (p *Plane) ResumeSuspendedLVs(ctx context.Context, vgs []string) ([]string, error) {
	p.lvmMu.Lock()
	defer p.lvmMu.Unlock()
	out, err := p.Run.Run(ctx, "dmsetup", "info", "-c", "--noheadings", "--separator", " ", "-o", "name,suspended,uuid")
	if err != nil {
		return nil, err
	}
	type dev struct{ name, vg, lv, layer string }
	var found []dev
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "Suspended" || !strings.HasPrefix(f[2], "LVM-") {
			continue
		}
		vg, lv, layer, ok := splitDMName(f[0])
		if ok && slices.Contains(vgs, vg) {
			found = append(found, dev{f[0], vg, lv, layer})
		}
	}
	// The layers below (a thin pool's -tpool, _tdata, _tmeta) first, as LVM resumes them.
	below := func(d dev) bool {
		return d.layer != "" || strings.HasSuffix(d.lv, "_tdata") || strings.HasSuffix(d.lv, "_tmeta")
	}
	slices.SortStableFunc(found, func(a, b dev) int {
		switch {
		case below(a) == below(b):
			return 0
		case below(a):
			return -1
		}
		return 1
	})
	var resumed []string
	var errs []error
	refresh := map[string]bool{}
	for _, d := range found {
		if t, err := p.Run.Run(ctx, "dmsetup", "table", "--inactive", d.name); err == nil && strings.TrimSpace(string(t)) != "" {
			if _, err := p.Run.Run(ctx, "dmsetup", "clear", d.name); err != nil {
				errs = append(errs, fmt.Errorf("drop the table loaded for %s: %w", d.name, err))
				continue
			}
			refresh[d.vg] = true
		}
		if _, err := p.Run.Run(ctx, "dmsetup", "resume", d.name); err != nil {
			errs = append(errs, fmt.Errorf("resume %s: %w", d.name, err))
			continue
		}
		name := d.vg + "/" + d.lv
		if d.layer != "" {
			name += "-" + d.layer
		}
		resumed = append(resumed, name)
	}
	for _, vg := range slices.Sorted(maps.Keys(refresh)) {
		// Not through p.lvm: it would wait for the lock held here.
		if _, err := p.Run.Run(ctx, "lvm", "vgchange", "--config", lvmConfig, "--refresh", vg); err != nil {
			errs = append(errs, fmt.Errorf("reload the tables of %s: %w", vg, err))
		}
	}
	if len(resumed) > 0 || len(refresh) > 0 {
		p.inv.drop()
	}
	return resumed, errors.Join(errs...)
}

// splitDMName splits a device-mapper name LVM gave an LV ("vg-lv" or "vg-lv-layer", each part's
// own hyphens doubled) into its parts.
func splitDMName(name string) (vg, lv, layer string, ok bool) {
	var parts []string
	var cur strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] != '-' {
			cur.WriteByte(name[i])
			continue
		}
		if i+1 < len(name) && name[i+1] == '-' {
			cur.WriteByte('-')
			i++
			continue
		}
		parts = append(parts, cur.String())
		cur.Reset()
	}
	parts = append(parts, cur.String())
	switch {
	case len(parts) == 2 && parts[0] != "" && parts[1] != "":
		return parts[0], parts[1], "", true
	case len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != "":
		return parts[0], parts[1], parts[2], true
	}
	return "", "", "", false
}
