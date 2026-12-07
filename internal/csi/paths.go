package csi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Path repair (docs/review-history.md P1-13). A volume is staged on the paths that answered at
// the time. The host reconnects the paths it had (iscsid, the NVMe host's reconnect), but never
// tries one it didn't get: a portal that was down when the volume was attached stayed out until
// the next attach. So the node plugin looks at its staged volumes every pathRepairInterval and
// connects the portals they have no path through, where the host merges paths into the volume's
// device: dm-multipath for iSCSI, native NVMe multipath.

var (
	pathRepairInterval = time.Minute
	// pathRepairTimeout bounds one volume's repair, which holds the volume's lock (a stage or
	// unstage meanwhile gets Aborted and is retried).
	pathRepairTimeout = 2 * time.Minute
)

// SetKubeletDir tells the node plugin where the kubelet keeps staged volumes (its root
// directory), for the path repair; "" turns the repair off.
func (s *NodeServer) SetKubeletDir(dir string) { s.kubeletDir = dir }

// RunPathRepair repairs the staged volumes' paths every pathRepairInterval until ctx ends.
func (s *NodeServer) RunPathRepair(ctx context.Context) {
	if s.kubeletDir == "" {
		return
	}
	t := time.NewTicker(pathRepairInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.repairPaths(ctx)
		}
	}
}

// stagedVolume is a volume staged on this node, found by its stage metadata.
type stagedVolume struct {
	id       string
	metaPath string
}

// stagedVolumes finds the volumes staged on this node from their stage metadata in the kubelet's
// staging paths: plugins/kubernetes.io/csi/<driver>/<hash>/globalmount for filesystems (pv/<name>
// before Kubernetes 1.24), plugins/kubernetes.io/csi/volumeDevices/staging/<pv> for raw block.
func (s *NodeServer) stagedVolumes() []stagedVolume {
	root := filepath.Join(s.kubeletDir, "plugins", "kubernetes.io", "csi")
	var files []string
	for _, pattern := range []string{
		filepath.Join(root, "*", "*", "globalmount", stageMetaFilename),
		filepath.Join(root, "volumeDevices", "staging", "*", stageMetaFilename),
	} {
		m, _ := filepath.Glob(pattern)
		files = append(files, m...)
	}
	var out []stagedVolume
	for _, f := range files {
		meta, ok := readStageMeta(f)
		if !ok {
			continue
		}
		id := meta.VolumeID
		if id == "" { // staged by a node plugin from before volume_id was recorded
			id = volumeIDFromTarget(meta.PublishContext)
		}
		if id != "" {
			out = append(out, stagedVolume{id: id, metaPath: f})
		}
	}
	return out
}

func readStageMeta(path string) (stageMetadata, bool) {
	var meta stageMetadata
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &meta) != nil {
		return meta, false
	}
	return meta, true
}

// volumeIDFromTarget reads the volume ID from its target's name: exports are named
// csi-<volume ID>-<node hash, or "shared"> (DisconnectVolume).
func volumeIDFromTarget(pc map[string]string) string {
	name := pc["target_iqn"]
	if name == "" {
		name = pc["target_nqn"]
	}
	_, rest, ok := strings.Cut(name, ":csi-")
	if !ok {
		return ""
	}
	i := strings.LastIndex(rest, "-")
	if i <= 0 {
		return ""
	}
	return rest[:i]
}

func (s *NodeServer) repairPaths(ctx context.Context) {
	for _, v := range s.stagedVolumes() {
		if ctx.Err() != nil {
			return
		}
		s.repairVolume(ctx, v)
	}
}

func (s *NodeServer) repairVolume(ctx context.Context, v stagedVolume) {
	unlock, err := s.lockVolume(v.id)
	if err != nil {
		return // busy: next round
	}
	defer unlock()
	// Read again under the lock: an unstage that finished meanwhile removed it.
	meta, ok := readStageMeta(v.metaPath)
	if !ok || meta.DevicePath == "" {
		return
	}
	id, err := s.connectAs(meta.PublishContext)
	if err != nil {
		s.notePathError(v.id, err)
		return
	}
	rctx, cancel := context.WithTimeout(ctx, pathRepairTimeout)
	defer cancel()
	added, err := s.mounter.RepairPaths(rctx, meta.PublishContext, meta.DevicePath, id)
	for _, a := range added {
		log.Printf("volume %s: path through %s added", v.id, a)
	}
	s.notePathError(v.id, err)
}

// notePathError logs a volume's repair error when it differs from the last one logged for it:
// a portal that stays down is tried every round, but logged once.
func (s *NodeServer) notePathError(volumeID string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.pathErrs, volumeID)
		return
	}
	if s.pathErrs[volumeID] == err.Error() {
		return
	}
	s.pathErrs[volumeID] = err.Error()
	log.Printf("volume %s: missing paths not connected (tried again every %v): %v", volumeID, pathRepairInterval, err)
}

// RepairPaths connects the portals of a staged volume that it has no path through, and returns
// the ones it connected. Only where the host merges the paths into the device the volume is
// staged on: an iSCSI volume on a multipath map (a disk staged by itself can't take another
// path), NVMe/TCP with native multipath. A path the host still has, even one it's trying to get
// back, is left to the host.
func (m *LinuxMounter) RepairPaths(ctx context.Context, publishCtx map[string]string, devicePath string, id HostIdentity) ([]string, error) {
	addrs, err := targetAddrs(publishCtx)
	if err != nil || len(addrs) < 2 {
		return nil, err
	}
	var added []string
	var errs []error
	switch string(normalizeProtocol(publishCtx["protocol"])) {
	case "ISCSI":
		if !strings.HasPrefix(filepath.Base(devicePath), "dm-") || !multipathdRunning(ctx) {
			return nil, nil
		}
		iqn, lun := publishCtx["target_iqn"], publishCtx["lun_id"]
		if lun == "" {
			lun = "0"
		}
		iface := ""
		for _, a := range addrs {
			if _, err := filepath.EvalSymlinks(m.iscsiByPath(a, iqn, lun)); err == nil {
				continue
			}
			if iface == "" {
				if iface, err = m.ifaceFor(ctx, id.InitiatorIQN); err != nil {
					return nil, err
				}
			}
			portal := iscsiPortalAddr(a.ip, a.port)
			// Probed first (iscsiDiscover), so a portal still down costs seconds, not iscsiadm's
			// retries. multipathd adds the new disk to the volume's map: it knows the WWID.
			if err := iscsiLogin(ctx, portal, iqn, iface, m.Auth); err != nil {
				errs = append(errs, err)
				continue
			}
			added = append(added, portal)
		}
	default:
		if readTrim(m.sys("module", "nvme_core", "parameters", "multipath")) != "Y" {
			return nil, nil
		}
		nqn := publishCtx["target_nqn"]
		trtype := "tcp"
		if normalizeProtocol(publishCtx["protocol"]) == "NVMEOF_RDMA" {
			trtype = "rdma"
		}
		have := m.nvmePaths(nqn)
		for _, a := range addrs {
			if have[a] {
				continue
			}
			// nvme connect to an address that doesn't answer waits for TCP to give up (minutes).
			addr := net.JoinHostPort(a.ip, a.port)
			if err := portalProbe(ctx, addr); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := m.nvmeConnect(ctx, trtype, a, nqn, id); err != nil {
				errs = append(errs, err)
				continue
			}
			added = append(added, addr)
		}
	}
	return added, errors.Join(errs...)
}

// nvmePaths returns the addresses this host has a controller of subsystem nqn at, whatever its
// state (one that's reconnecting is still the host's).
func (m *LinuxMounter) nvmePaths(nqn string) map[targetAddr]bool {
	out := map[targetAddr]bool{}
	ctrls, _ := filepath.Glob(m.sys("class", "nvme", "nvme*"))
	for _, c := range ctrls {
		if readTrim(filepath.Join(c, "subsysnqn")) != nqn {
			continue
		}
		var a targetAddr
		for _, kv := range strings.Split(readTrim(filepath.Join(c, "address")), ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
			switch k {
			case "traddr":
				a.ip = v
			case "trsvcid":
				a.port = v
			}
		}
		out[a] = true
	}
	return out
}
