package csi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// iSCSI multipath (docs/review-history.md P1-13). NVMe/TCP merges the paths to a namespace in the
// kernel; iSCSI gives the node one SCSI disk per session, and only dm-multipath turns them into
// one device. So the node plugin uses every portal for iSCSI only when the host runs multipathd
// (an admin's choice: on OpenShift a MachineConfig); without it, one session as before.

// Timings, variables for the tests.
var (
	// multipathPathGrace: once one path is up, how long the other portals get to log in before
	// the volume is staged without them (a portal that doesn't answer would hold the stage
	// for iscsiadm's whole login retry time).
	multipathPathGrace = 30 * time.Second
	// multipathMapWait: how long multipathd gets to set up the map for the volume's disks,
	// before and again after it's asked to with `multipath <disk>`.
	multipathMapWait = 10 * time.Second
	multipathPoll    = 300 * time.Millisecond
)

// multipathdRunning reports whether the host's multipathd answers.
func multipathdRunning(ctx context.Context) bool {
	out, err := hostTool(ctx, "multipathd", "show", "daemon").CombinedOutput()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "pid ")
}

// connectISCSIMultipath logs in to iqn on every portal (at once) and returns the volume's
// multipath device; a single disk only when there's one path and multipath won't take it.
// Portals that fail are logged and left out: the volume is staged on the paths it has.
func (m *LinuxMounter) connectISCSIMultipath(ctx context.Context, addrs []targetAddr, iqn string, id HostIdentity, byPath func(targetAddr) string) (string, error) {
	iface, err := m.ifaceFor(ctx, id.InitiatorIQN)
	if err != nil {
		return "", err
	}
	type result struct {
		dev string
		err error
	}
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan result, len(addrs))
	for _, a := range addrs {
		go func() {
			// A session that's already there (a restage) is kept as it is.
			if dev, err := filepath.EvalSymlinks(byPath(a)); err == nil {
				results <- result{dev: dev}
				return
			}
			// The sessions get the node record's replacement timeout (iscsiDiscover: queue until
			// back): multipathd lowers it on the paths it takes (fast_io_fail_tmo, 5 s), and a
			// disk it leaves alone is a single path, which needs the long one.
			if err := m.iscsiLogin(lctx, iscsiPortalAddr(a.ip, a.port), iqn, iface, m.Auth); err != nil {
				results <- result{err: err}
				return
			}
			dev, err := waitForDevice(lctx, byPath(a))
			results <- result{dev, err}
		}()
	}
	var devs []string
	var errs []error
	var grace <-chan time.Time
	for range addrs {
		var r result
		select {
		case r = <-results:
		case <-grace:
			cancel() // the slow portals' iscsiadm runs are killed
			r = <-results
		}
		if r.err != nil {
			errs = append(errs, r.err)
			continue
		}
		if !slices.Contains(devs, r.dev) {
			devs = append(devs, r.dev)
		}
		if grace == nil {
			grace = time.After(multipathPathGrace)
		}
	}
	if len(devs) == 0 {
		return "", errors.Join(errs...)
	}
	if len(errs) > 0 {
		m.log().Warn("iSCSI volume logged in on some portals only", "iqn", iqn, "logged_in", len(devs), "portals", len(addrs), "err", errors.Join(errs...))
	}
	disks := make([]string, len(devs))
	for i, d := range devs {
		disks[i] = filepath.Base(d)
	}
	// With one path, multipath may leave the disk alone (find_multipaths); it says so.
	if len(disks) == 1 && hostTool(ctx, "multipath", "-c", devs[0]).Run() != nil {
		if len(addrs) == 1 {
			return devs[0], nil
		}
		// Portals that didn't answer: the volume still goes on a map, so that their paths join it
		// when the path repair (paths.go) logs in later; a disk staged by itself can't be put
		// under a map while it's in use.
		if dev := m.createMultipathMap(ctx, disks[0]); dev != "" {
			return dev, nil
		}
		return devs[0], nil
	}
	return m.waitForMultipathMap(ctx, disks)
}

// createMultipathMap sets up a multipath map over the one disk of a volume, which multipathd
// left alone (find_multipaths: one path), and returns its device; "" if there's none, logged.
// `multipath <disk>` sets one up for a disk it's given, find_multipaths aside, and records its
// WWID, so multipathd adds the volume's other paths as they come.
func (m *LinuxMounter) createMultipathMap(ctx context.Context, disk string) string {
	if out, err := hostTool(ctx, "multipath", m.dev(disk)).CombinedOutput(); err != nil {
		m.log().Warn("multipath failed", "disk", disk, "err", err, "output", strings.TrimSpace(string(out)))
	}
	deadline := time.Now().Add(multipathMapWait)
	for {
		dm, err := m.multipathMapOf([]string{disk})
		if err != nil {
			m.log().Warn("volume staged without multipath", "disk", disk, "err", err)
			return ""
		}
		if dm != "" {
			return m.dev(dm)
		}
		if time.Now().After(deadline) {
			m.log().Warn("volume staged without multipath: multipath set up no map for it", "disk", disk)
			return ""
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(multipathPoll):
		}
	}
}

// waitForMultipathMap waits for multipathd to set up the map holding disks (asking it once
// with `multipath <disk>` if it doesn't) and returns the map's device.
func (m *LinuxMounter) waitForMultipathMap(ctx context.Context, disks []string) (string, error) {
	for try := range 2 {
		deadline := time.Now().Add(multipathMapWait)
		for {
			dm, err := m.multipathMapOf(disks)
			if err != nil {
				return "", err
			}
			if dm != "" {
				return m.dev(dm), nil
			}
			if time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(multipathPoll):
			}
		}
		if try == 0 {
			if out, err := hostTool(ctx, "multipath", m.dev(disks[0])).CombinedOutput(); err != nil {
				m.log().Warn("multipath failed", "disk", disks[0], "err", err, "output", strings.TrimSpace(string(out)))
			}
		}
	}
	return "", fmt.Errorf("multipathd set up no map for %s, the paths of one volume: check that multipath.conf "+
		"doesn't exclude them (blacklist)", strings.Join(disks, ", "))
}

// multipathMapOf returns the multipath map (dm-N) holding disks, "" while there's none. Disks
// held by different maps, or by a device-mapper device that isn't multipath, are an error.
func (m *LinuxMounter) multipathMapOf(disks []string) (string, error) {
	var found string
	for _, d := range disks {
		dm, other := m.mpathHolder(d)
		if other != "" {
			return "", fmt.Errorf("%s is held by %s, which isn't a multipath map", d, other)
		}
		if dm == "" {
			continue
		}
		if found != "" && found != dm {
			return "", fmt.Errorf("the paths of one volume are in two multipath maps (%s and %s)", found, dm)
		}
		found = dm
	}
	return found, nil
}

// mpathHolder returns the multipath map holding disk, or else any other holder.
func (m *LinuxMounter) mpathHolder(disk string) (mpath, other string) {
	holders, _ := os.ReadDir(m.sys("block", disk, "holders"))
	for _, h := range holders {
		if strings.HasPrefix(readTrim(m.sys("block", h.Name(), "dm", "uuid")), "mpath-") {
			return h.Name(), ""
		}
		other = h.Name()
	}
	return "", other
}

// sessionDisks lists the SCSI disks of iSCSI sessions (from sysfs).
func (m *LinuxMounter) sessionDisks(sessions []iscsiSession) []string {
	var disks []string
	for _, s := range sessions {
		blocks, _ := filepath.Glob(m.sys("class", "iscsi_session", "session"+s.SID, "device", "target*", "*", "block", "*"))
		for _, b := range blocks {
			if d := filepath.Base(b); !slices.Contains(disks, d) {
				disks = append(disks, d)
			}
		}
	}
	return disks
}

// multipathMaps returns the multipath maps holding disks, by their dm-N name, each once.
func (m *LinuxMounter) multipathMaps(disks []string) []string {
	var maps []string
	for _, d := range disks {
		if dm, _ := m.mpathHolder(d); dm != "" && !slices.Contains(maps, dm) {
			maps = append(maps, dm)
		}
	}
	return maps
}

// removeMultipathMaps removes the multipath maps over disks before their sessions are logged
// out: a map left without paths queues I/O forever (no_path_retry queue) or errors, and holds a
// device name the next volume may want. A map still in use stays, and the unstage fails, to be
// retried.
func (m *LinuxMounter) removeMultipathMaps(ctx context.Context, disks []string) error {
	for _, dm := range m.multipathMaps(disks) {
		name := readTrim(m.sys("block", dm, "dm", "name"))
		if name == "" {
			continue // gone meanwhile
		}
		if out, err := hostTool(ctx, "multipath", "-f", name).CombinedOutput(); err != nil {
			return fmt.Errorf("remove multipath map %s (%s): %w (%s)", name, dm, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// resizeMultipathMaps makes the multipath maps over disks take their paths' new size.
func (m *LinuxMounter) resizeMultipathMaps(ctx context.Context, disks []string) error {
	for _, dm := range m.multipathMaps(disks) {
		name := readTrim(m.sys("block", dm, "dm", "name"))
		if out, err := hostTool(ctx, "multipathd", "resize", "map", name).CombinedOutput(); err != nil ||
			!strings.HasPrefix(strings.TrimSpace(string(out)), "ok") {
			return fmt.Errorf("multipathd resize map %s (%s): %v (%s)", name, dm, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
