package csi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/velocor/velocor/internal/chap"
)

// VolumeStats holds filesystem or block device capacity/inode usage.
type VolumeStats struct {
	AvailableBytes  int64
	TotalBytes      int64
	UsedBytes       int64
	AvailableInodes int64
	TotalInodes     int64
	UsedInodes      int64
	IsBlock         bool
}

// Mounter abstracts Linux NVMe-oF/iSCSI target connection, formatting, mounting, and stats.
type Mounter interface {
	// ConnectTarget connects the volume as host id (the names its initiator group admits).
	ConnectTarget(ctx context.Context, publishCtx map[string]string, id HostIdentity) (string, error)
	DisconnectTarget(ctx context.Context, publishCtx map[string]string) error
	// DisconnectVolume disconnects whatever this node still has of a volume, found by the
	// volume ID in the target names: for an unstage that lost its stage metadata.
	DisconnectVolume(ctx context.Context, volumeID string) error
	// FlushDevice writes out what the node still caches for a raw block device.
	FlushDevice(ctx context.Context, devicePath string) error
	FormatAndMount(ctx context.Context, source, target, fsType string, mountOpts []string) error
	BindMount(ctx context.Context, source, target string, mountOpts []string, isBlock bool) error
	Unmount(ctx context.Context, target string) error
	IsMountPoint(target string) (bool, error)
	ResizeFilesystem(ctx context.Context, devicePath, mountPath string) error
	// RescanTarget makes the host pick up a capacity change of an attached volume.
	RescanTarget(ctx context.Context, publishCtx map[string]string) error
	// RepairPaths connects the paths a staged volume (on devicePath) is missing, as host id,
	// and returns the portals it connected (paths.go).
	RepairPaths(ctx context.Context, publishCtx map[string]string, devicePath string, id HostIdentity) ([]string, error)
	GetVolumeStats(path string) (VolumeStats, error)
}

// LinuxMounter implements Mounter using nvme-cli, iscsiadm, mount/umount, mkfs, and unix syscalls.
type LinuxMounter struct {
	SysRoot string // defaults to /sys
	DevRoot string // defaults to /dev
	// Auth: the credentials to log in with (credentials.go); none unless CHAP is enabled.
	Auth chap.Credentials
	// HostIQN: the host's own initiator name (/etc/iscsi/initiatorname.iscsi), if any.
	HostIQN string
	// Logger: the driver's (nil: slog's default).
	Logger *slog.Logger
}

func (m *LinuxMounter) log() *slog.Logger {
	if m != nil && m.Logger != nil {
		return m.Logger
	}
	return slog.Default()
}

// NewLinuxMounter creates a LinuxMounter.
func NewLinuxMounter() *LinuxMounter {
	return &LinuxMounter{SysRoot: "/sys"}
}

func (m *LinuxMounter) sys(parts ...string) string {
	root := m.SysRoot
	if root == "" {
		root = "/sys"
	}
	return filepath.Join(append([]string{root}, parts...)...)
}

func (m *LinuxMounter) dev(parts ...string) string {
	root := m.DevRoot
	if root == "" {
		root = "/dev"
	}
	return filepath.Join(append([]string{root}, parts...)...)
}

// hostMountNS is the host's mount namespace: the node plugin runs with hostPID, so PID 1 is the
// host's init.
const hostMountNS = "/proc/1/ns/mnt"

// hostIPCNS is the host's IPC namespace, for tools that use device-mapper (hostTool).
const hostIPCNS = "/proc/1/ns/ipc"

var (
	hostISCSIAdmOnce sync.Once
	hostISCSIAdm     bool
)

// iscsiadm runs open-iscsi's iscsiadm. iscsiadm passes node records to iscsid as raw C structs,
// so it must be the same build as the host's iscsid: a container's iscsiadm talking to a
// different host build fails logins with "iSCSI driver not found" (error 12) although
// everything is set up (seen on OpenShift/RHCOS with a Fedora-based image). So it runs the
// host's own iscsiadm, in the host's mount namespace, whenever the plugin runs beside a host;
// VELOCOR_ISCSIADM=container forces the bundled one.
func iscsiadm(ctx context.Context, args ...string) *exec.Cmd {
	return hostTool(ctx, "iscsiadm", args...)
}

// hostTool runs one of the host's storage tools (iscsiadm, multipath, multipathd) as iscsiadm
// above: the host's own build in the host's mount namespace when the plugin runs beside a host,
// as they must agree with the host's daemons and their configuration; else (VELOCOR_ISCSIADM=
// container, or no host) the one on PATH.
func hostTool(ctx context.Context, name string, args ...string) *exec.Cmd {
	hostISCSIAdmOnce.Do(func() {
		if os.Getenv("VELOCOR_ISCSIADM") == "container" {
			return
		}
		host, err1 := os.Readlink(hostMountNS)
		self, err2 := os.Readlink("/proc/self/ns/mnt")
		hostISCSIAdm = err1 == nil && err2 == nil && host != self
	})
	var cmd *exec.Cmd
	if !hostISCSIAdm {
		cmd = exec.CommandContext(ctx, name, args...)
	} else {
		ns := []string{"--mount=" + hostMountNS}
		if name != "iscsiadm" {
			// device-mapper waits for udev on a System V semaphore, which is per IPC namespace:
			// in the pod's, udev on the host never releases it, and `multipath -f` without
			// multipathd hung until killed (lab).
			ns = append(ns, "--ipc="+hostIPCNS)
		}
		full := append(append(ns, "--", "/usr/bin/env", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", name), args...)
		cmd = exec.CommandContext(ctx, "nsenter", full...)
	}
	// Once ctx ends and the tool is killed, don't wait on its output for longer than this
	// (anything it started may still hold it open).
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// iscsiadm keeps its configuration in files that it rewrites in place without locking them,
// while node operations are only serialized per volume: two volumes staged at once on one node
// made one `iscsiadm -m iface -o update` read the iface file half-written ("not a valid iSCSI
// interface configuration file", exit 7). So writes are serialized: the iface by
// iscsiIfaceMu, and discovery, which rewrites the portal's send_targets entry and creates its
// node records, per portal (a portal that hangs only holds up attaches through that portal).
// Logins stay outside the locks: they only read records, which discovery (-o new) no longer
// rewrites once they exist.
//
// Discoveries also run one at a time on the node (iscsiDiscoveryMu): open-iscsi fails
// SendTargets discoveries run at once, even on different portals ("iSCSI PDU timed out": 14 of
// 20 pairs in the lab, none run one after another). So each is bounded too
// (iscsiDiscoveryTimeout): to a portal that doesn't answer it takes iscsiadm 83 s (five tries of
// 15 s), and every other volume's discovery would wait behind it.
var (
	iscsiIfaceMu     sync.Mutex
	iscsiPortalMus   sync.Map // portal -> *sync.Mutex
	iscsiDiscoveryMu sync.Mutex
)

// iscsiDiscoveryTimeout bounds one discovery (a variable for the tests). A discovery that
// answers takes milliseconds.
var iscsiDiscoveryTimeout = 20 * time.Second

// portalProbe checks that portal (address:port) accepts connections: before an iSCSI discovery
// waits for the node's turn (a portal that's down would otherwise make every volume staged
// after it wait out the discovery timeout in turn: four volumes with a dead portal staged at 20,
// 40, 61 and 81 s in the lab), and before the path repair connects a missing path. A variable
// for the tests, whose portals are documentation addresses.
var portalProbe = func(ctx context.Context, portal string) error {
	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", portal)
	if err != nil {
		return err
	}
	return conn.Close()
}

func lockISCSIPortal(portal string) (unlock func()) {
	m, _ := iscsiPortalMus.LoadOrStore(portal, new(sync.Mutex))
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// ifaceFor returns the open-iscsi interface to log in through as initiatorIQN. The host's own
// name goes through its "default" iface, which already has it: a second iface with the same
// name would be picked up by every other iSCSI user on the node (discovery and login without
// -I use all ifaces), which would then log in twice and get two disks for one LUN. Any other
// name (the derived one) needs an iface of its own.
func (m *LinuxMounter) ifaceFor(ctx context.Context, initiatorIQN string) (string, error) {
	if initiatorIQN == "" || initiatorIQN == m.HostIQN {
		return "default", nil
	}
	return iscsiIface(ctx, initiatorIQN)
}

// iscsiIface returns the dedicated open-iscsi interface used for an initiator IQN, creating
// it on first use. Logging in through our own iface avoids rewriting the host's global
// /etc/iscsi/initiatorname.iscsi, which other iSCSI users on the node depend on.
func iscsiIface(ctx context.Context, initiatorIQN string) (string, error) {
	if initiatorIQN == "" {
		return "default", nil
	}
	sum := sha256.Sum256([]byte(initiatorIQN))
	name := "velocor-" + hex.EncodeToString(sum[:4])
	iscsiIfaceMu.Lock()
	defer iscsiIfaceMu.Unlock()
	// Create it only if it's missing: for an existing iface, `-o new` fails with exit 15 and
	// "Could not create new interface" (iscsi-initiator-utils 6.2.1.11, RHCOS 9.8), which made
	// every attach after the node's first fail.
	if out, err := iscsiadm(ctx, "-m", "iface", "-I", name).Output(); err != nil {
		if out, err := iscsiadm(ctx, "-m", "iface", "-I", name, "-o", "new").CombinedOutput(); err != nil &&
			!strings.Contains(strings.ToLower(string(out)), "exists") {
			return "", fmt.Errorf("iscsiadm iface new %s: %w (%s)", name, err, strings.TrimSpace(string(out)))
		}
	} else if ifaceInitiatorName(string(out)) == initiatorIQN {
		return name, nil // already set up: rewrite nothing that logins elsewhere may be reading
	}
	if out, err := iscsiadm(ctx, "-m", "iface", "-I", name, "-o", "update",
		"-n", "iface.initiatorname", "-v", initiatorIQN).CombinedOutput(); err != nil {
		return "", fmt.Errorf("iscsiadm iface update %s: %w (%s)", name, err, strings.TrimSpace(string(out)))
	}
	return name, nil
}

// ifaceInitiatorName returns iface.initiatorname from `iscsiadm -m iface -I <name>` output
// (lines "iface.initiatorname = <value>"; "<empty>" when unset).
func ifaceInitiatorName(out string) string {
	for line := range strings.Lines(out) {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "iface.initiatorname" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// targetAddr is one portal address a volume can be reached at.
type targetAddr struct{ ip, port string }

// targetAddrs lists where a volume can be reached, in the controller's order:
// VELOCOR_PORTAL_OVERRIDE (one address, deprecated), else the publish context's "portals",
// else portal_ip/portal_port (controllers from before "portals", docs/review-history.md P1-13).
func targetAddrs(publishCtx map[string]string) ([]targetAddr, error) {
	if override := strings.TrimSpace(os.Getenv("VELOCOR_PORTAL_OVERRIDE")); override != "" {
		if h, p, ok := strings.Cut(override, ":"); ok && h != "" && p != "" {
			return []targetAddr{{h, p}}, nil
		}
	}
	var out []targetAddr
	for _, a := range strings.Split(publishCtx["portals"], ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		h, p, err := net.SplitHostPort(a)
		if err != nil {
			return nil, fmt.Errorf("bad portal %q in publish_context: %w", a, err)
		}
		out = append(out, targetAddr{h, p})
	}
	if len(out) == 0 {
		if ip, port := publishCtx["portal_ip"], publishCtx["portal_port"]; ip != "" && port != "" {
			out = append(out, targetAddr{ip, port})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("missing portal_ip or portal_port in publish_context")
	}
	return out, nil
}

func (m *LinuxMounter) ConnectTarget(ctx context.Context, publishCtx map[string]string, id HostIdentity) (string, error) {
	proto := normalizeProtocol(publishCtx["protocol"])
	addrs, err := targetAddrs(publishCtx)
	if err != nil {
		return "", err
	}

	switch string(proto) {
	case "ISCSI":
		iqn := publishCtx["target_iqn"]
		lun := publishCtx["lun_id"]
		if lun == "" {
			lun = "0"
		}
		if iqn == "" {
			return "", fmt.Errorf("missing target_iqn in publish_context")
		}
		byPath := func(a targetAddr) string { return m.iscsiByPath(a, iqn, lun) }
		// With dm-multipath on the host, every portal is a path (multipath.go).
		if multipathdRunning(ctx) {
			return m.connectISCSIMultipath(ctx, addrs, iqn, id, byPath)
		}
		// One session only: without dm-multipath, sessions on two portals would give the node
		// two separate disks for one volume. Keep a session that already exists (a restage,
		// or an earlier failover), else log in to the first portal that answers.
		for _, a := range addrs {
			if dev, err := filepath.EvalSymlinks(byPath(a)); err == nil {
				return dev, nil
			}
		}
		iface, err := m.ifaceFor(ctx, id.InitiatorIQN)
		if err != nil {
			return "", err
		}
		var errs []error
		for _, a := range addrs {
			if err := m.iscsiLogin(ctx, iscsiPortalAddr(a.ip, a.port), iqn, iface, m.Auth); err != nil {
				errs = append(errs, err)
				continue
			}
			return waitForDevice(ctx, byPath(a))
		}
		return "", errors.Join(errs...)

	default:
		nqn := publishCtx["target_nqn"]
		if nqn == "" {
			return "", fmt.Errorf("missing target_nqn in publish_context")
		}
		trtype := "tcp"
		if proto == "NVMEOF_RDMA" {
			trtype = "rdma"
		}
		// Every portal is a path to the same namespace; the kernel's native NVMe multipath
		// merges them into one device. Without it each path would be a separate device, so
		// only one is connected.
		multipath := readTrim(m.sys("module", "nvme_core", "parameters", "multipath")) == "Y"
		connected := 0
		var errs []error
		for _, a := range addrs {
			if connected > 0 && !multipath {
				break
			}
			if err := m.nvmeConnect(ctx, trtype, a, nqn, id); err != nil {
				errs = append(errs, err)
				continue
			}
			connected++
		}
		if connected == 0 {
			return "", errors.Join(errs...)
		}
		if len(errs) > 0 {
			m.log().Warn("NVMe volume connected on some paths only", "nqn", nqn, "connected", connected, "paths", len(addrs), "err", errors.Join(errs...))
		}
		return m.waitForNVMeDevice(ctx, nqn, publishCtx["namespace_id"], publishCtx["volume_uuid"])
	}
}

// iscsiByPath is the udev link to LUN lun of target iqn through portal a: there while the
// host has a session there (logged in, or trying to get back).
func (m *LinuxMounter) iscsiByPath(a targetAddr, iqn, lun string) string {
	return m.dev("disk", "by-path", fmt.Sprintf("ip-%s-iscsi-%s-lun-%s", iscsiPortalAddr(a.ip, a.port), iqn, lun))
}

// nvmeConnect connects this host to subsystem nqn at a; a path that's already there is kept.
func (m *LinuxMounter) nvmeConnect(ctx context.Context, trtype string, a targetAddr, nqn string, id HostIdentity) error {
	// Keep reconnecting for as long as it takes: an appliance or data-plane restart (which can
	// include volume-store recovery) must stall I/O, not fail it. With the kernel's default
	// ctrl_loss_tmo (600 s) pods got I/O errors during a 16-minute recovery.
	args := []string{"connect", "-t", trtype, "-a", a.ip, "-s", a.port, "-n", nqn, "--ctrl-loss-tmo=-1", "--reconnect-delay=5"}
	if id.HostNQN != "" {
		args = append(args, "-q", id.HostNQN, "-I", id.HostID)
	}
	if m.Auth.NVMeKey != "" {
		args = append(args, "--dhchap-secret", m.Auth.NVMeKey)
		if m.Auth.NVMeCtrlKey != "" {
			args = append(args, "--dhchap-ctrl-secret", m.Auth.NVMeCtrlKey)
		}
	}
	out, err := exec.CommandContext(ctx, "nvme", args...).CombinedOutput()
	if err != nil && !strings.Contains(strings.ToLower(string(out)), "already connected") {
		return fmt.Errorf("nvme connect %s at %s: %w (%s)", nqn, net.JoinHostPort(a.ip, a.port), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// iscsiLogin discovers iqn at portal and logs in through iface.
func (m *LinuxMounter) iscsiLogin(ctx context.Context, portal, iqn, iface string, auth chap.Credentials) error {
	if err := m.iscsiDiscover(ctx, portal, iqn, iface, auth); err != nil {
		return err
	}
	// Ignore error if already logged in (exit code 15).
	out, err := iscsiadm(ctx, "-m", "node", "-T", iqn, "-p", portal, "-I", iface, "--login").CombinedOutput()
	if err != nil && !strings.Contains(string(out), "already present") {
		return fmt.Errorf("iscsiadm login %s at %s: %w (%s)", iqn, portal, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// iscsiDiscover discovers the portal's targets and makes sure iqn's record there won't log in
// at boot, under the portal's lock. -o new only adds records: the default also rewrites the
// existing ones (other volumes' records, which their logins read, and their node.startup).
func (m *LinuxMounter) iscsiDiscover(ctx context.Context, portal, iqn, iface string, auth chap.Credentials) error {
	// Before any lock: volumes staged together probe a portal that's down at the same time.
	if err := portalProbe(ctx, portal); err != nil {
		return fmt.Errorf("iSCSI portal %s doesn't answer: %w", portal, err)
	}
	defer lockISCSIPortal(portal)()
	if err := m.iscsiSendTargets(ctx, portal, iface, iqn); err != nil {
		return err
	}
	for _, kv := range [][2]string{
		// Kubernetes decides when this node uses the volume: iscsid must never log in on its own
		// at boot (node.startup defaults to automatic for discovered records).
		{"node.startup", "manual"},
		// A session that drops queues I/O until it's back, as NVMe/TCP does (--ctrl-loss-tmo=-1):
		// an appliance restart or a long network outage must stall a pod, not fail its writes
		// (open-iscsi's default fails them after 120 s). multipathd lowers this to its
		// fast_io_fail_tmo on the paths it takes; its map then queues (no_path_retry queue).
		{"node.session.timeo.replacement_timeout", "-1"},
	} {
		if out, err := iscsiadm(ctx, "-m", "node", "-T", iqn, "-p", portal, "-I", iface, "-o", "update",
			"-n", kv[0], "-v", kv[1]).CombinedOutput(); err != nil {
			return fmt.Errorf("iscsiadm set %s for %s at %s: %w (%s)", kv[0], iqn, portal, err, strings.TrimSpace(string(out)))
		}
	}
	return iscsiSetAuth(ctx, portal, iqn, iface, auth)
}

// iscsiSendTargets runs a SendTargets discovery of portal for target iqn, one at a time on the
// node and bounded in time (see iscsiDiscoveryMu).
//
// The portal lists every target it offers, other hosts' volumes too, and the discovery makes a
// node record of each: never logged in to, so never deleted at a logout, they piled up on every
// node (dozens per node on the clusters). So the records it made for other targets are deleted
// again. Only those: a record that was there before may be another volume's, between its own
// discovery and its login. Every discovery holds iscsiDiscoveryMu, so none runs in between.
func (m *LinuxMounter) iscsiSendTargets(ctx context.Context, portal, iface, iqn string) error {
	iscsiDiscoveryMu.Lock()
	defer iscsiDiscoveryMu.Unlock()
	before, berr := iscsiNodeRecords(ctx)
	dctx, cancel := context.WithTimeout(ctx, iscsiDiscoveryTimeout)
	defer cancel()
	out, err := iscsiadm(dctx, "-m", "discovery", "-t", "sendtargets", "-p", portal, "-I", iface, "-o", "new").CombinedOutput()
	if berr == nil {
		after, _ := iscsiNodeRecords(ctx)
		for _, r := range after {
			if r.target != iqn && !slices.Contains(before, r) {
				m.iscsiDeleteRecord(ctx, r)
			}
		}
	}
	if err != nil && dctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return fmt.Errorf("iscsiadm discovery %s: no answer within %v (%s)", portal, iscsiDiscoveryTimeout, strings.TrimSpace(string(out)))
	}
	if err != nil {
		return fmt.Errorf("iscsiadm discovery %s: %w (%s)", portal, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// iscsiRecord is a node record: a target at a portal (address:port), for every iface.
type iscsiRecord struct{ portal, target string }

// iscsiNodeRecords lists the node's records ("address:port,tpgt target" per line).
func iscsiNodeRecords(ctx context.Context) ([]iscsiRecord, error) {
	out, err := iscsiadm(ctx, "-m", "node").CombinedOutput()
	if exitCode(err) == 21 { // no records
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("iscsiadm -m node: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	var recs []iscsiRecord
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		portal := f[0]
		if i := strings.LastIndex(portal, ","); i > 0 {
			portal = portal[:i]
		}
		if r := (iscsiRecord{portal, f[1]}); !slices.Contains(recs, r) {
			recs = append(recs, r)
		}
	}
	return recs, nil
}

func (m *LinuxMounter) iscsiDeleteRecord(ctx context.Context, r iscsiRecord) {
	if out, err := iscsiadm(ctx, "-m", "node", "-T", r.target, "-p", r.portal, "-o", "delete").CombinedOutput(); err != nil {
		m.log().Warn("iSCSI node record not deleted", "target", r.target, "portal", r.portal, "err", err, "output", strings.TrimSpace(string(out)))
	}
}

// csiTargetPrefix starts the names of the targets the appliance makes for CSI volumes
// (internal/server: "iqn.2026-11.io.velocor:" + the export's name, csi-<volume ID>-...).
const csiTargetPrefix = "iqn.2026-11.io.velocor:csi-"

// PruneISCSIRecords deletes the node records of Velocor CSI targets the node has no session
// with: the ones discoveries left before they cleaned up after themselves. Run when the node
// plugin starts, before it serves: no stage is between its discovery and its login then, and a
// later stage discovers again.
func (m *LinuxMounter) PruneISCSIRecords(ctx context.Context) {
	sessions, err := listISCSISessions(ctx)
	if err != nil {
		m.log().Warn("iSCSI node records not pruned", "err", err)
		return
	}
	recs, err := iscsiNodeRecords(ctx)
	if err != nil {
		if !errors.Is(err, exec.ErrNotFound) && exitCode(err) != 127 { // no iscsiadm: an NVMe-only node
			m.log().Warn("iSCSI node records not pruned", "err", err)
		}
		return
	}
	n := 0
	for _, r := range recs {
		if !strings.HasPrefix(r.target, csiTargetPrefix) ||
			slices.ContainsFunc(sessions, func(s iscsiSession) bool { return s.Target == r.target }) {
			continue
		}
		m.iscsiDeleteRecord(ctx, r)
		n++
	}
	if n > 0 {
		m.log().Info("deleted iSCSI node records of Velocor targets this node has no session with", "records", n)
	}
}

// iscsiSetAuth writes the node record's CHAP settings (under the portal's lock, like every
// record update): always, so that a record from before a change (CHAP turned on or off)
// doesn't keep the old ones. iscsiadm takes the secrets as
// arguments; only root on the node can read another process's arguments from a host-PID pod.
func iscsiSetAuth(ctx context.Context, portal, iqn, iface string, auth chap.Credentials) error {
	settings := [][2]string{{"node.session.auth.authmethod", "None"}}
	if auth.User != "" {
		settings = [][2]string{{"node.session.auth.authmethod", "CHAP"},
			{"node.session.auth.username", auth.User}, {"node.session.auth.password", auth.Secret}}
		if auth.MutualUser != "" {
			settings = append(settings, [2]string{"node.session.auth.username_in", auth.MutualUser},
				[2]string{"node.session.auth.password_in", auth.MutualSecret})
		}
	}
	for _, kv := range settings {
		if out, err := iscsiadm(ctx, "-m", "node", "-T", iqn, "-p", portal, "-I", iface, "-o", "update",
			"-n", kv[0], "-v", kv[1]).CombinedOutput(); err != nil {
			// Never the value: it may be a secret.
			return fmt.Errorf("iscsiadm set %s for %s at %s: %w (%s)", kv[0], iqn, portal, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (m *LinuxMounter) DisconnectTarget(ctx context.Context, publishCtx map[string]string) error {
	proto := normalizeProtocol(publishCtx["protocol"])
	switch string(proto) {
	case "ISCSI":
		iqn := publishCtx["target_iqn"]
		if iqn == "" {
			return nil
		}
		return m.iscsiLogoutTargets(ctx, func(t string) bool { return t == iqn })
	default:
		return nvmeDisconnect(ctx, publishCtx["target_nqn"])
	}
}

// DisconnectVolume disconnects every iSCSI session and NVMe subsystem of volumeID on this node.
// Export names are csi-<volume ID>-<node hash> (or -shared), so the volume's targets carry
// ":csi-<volume ID>-" in their IQN/NQN.
func (m *LinuxMounter) DisconnectVolume(ctx context.Context, volumeID string) error {
	if volumeID == "" {
		return nil
	}
	mark := ":csi-" + strings.ToLower(volumeID) + "-"
	var errs []error
	if err := m.iscsiLogoutTargets(ctx, func(t string) bool { return strings.Contains(strings.ToLower(t), mark) }); err != nil {
		errs = append(errs, err)
	}
	subs, _ := filepath.Glob(m.sys("class", "nvme-subsystem", "*"))
	for _, sub := range subs {
		if nqn := readTrim(filepath.Join(sub, "subsysnqn")); strings.Contains(strings.ToLower(nqn), mark) {
			if err := nvmeDisconnect(ctx, nqn); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func nvmeDisconnect(ctx context.Context, nqn string) error {
	if nqn == "" {
		return nil
	}
	// Disconnects every path (controller) of the subsystem.
	out, err := exec.CommandContext(ctx, "nvme", "disconnect", "-n", nqn).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "disconnected 0 controller") {
		return fmt.Errorf("nvme disconnect %s: %w (%s)", nqn, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// iscsiSession is one line of `iscsiadm -m session`.
type iscsiSession struct {
	SID    string
	Portal string // ip:port
	Target string
}

var iscsiSessionRe = regexp.MustCompile(`^\S+: \[(\d+)\] (\S+?),\d+ (\S+)`)

// parseISCSISessions parses `iscsiadm -m session` ("tcp: [2] 10.0.0.1:3260,1 iqn... (non-flash)").
func parseISCSISessions(out string) []iscsiSession {
	var sessions []iscsiSession
	for _, line := range strings.Split(out, "\n") {
		if m := iscsiSessionRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			sessions = append(sessions, iscsiSession{SID: m[1], Portal: m[2], Target: m[3]})
		}
	}
	return sessions
}

func listISCSISessions(ctx context.Context) ([]iscsiSession, error) {
	out, err := iscsiadm(ctx, "-m", "session").CombinedOutput()
	// No iscsiadm (an NVMe-only node, exit 127 through nsenter/env): no sessions either.
	if errors.Is(err, exec.ErrNotFound) || exitCode(err) == 127 {
		return nil, nil
	}
	// Exit status 21: no sessions at all.
	if err != nil && exitCode(err) != 21 {
		return nil, fmt.Errorf("iscsiadm -m session: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return parseISCSISessions(string(out)), nil
}

// iscsiLogoutTargets logs out of every session whose target matches, whatever portal or iface it
// was opened on, forgets their node records, and checks that none is left: a session that
// outlives its volume keeps a node logging in to a target that's gone, and an unstage that
// reported success without logging out would let Kubernetes detach under it. A multipath map
// over the sessions' disks is removed first, or it would be left without paths.
func (m *LinuxMounter) iscsiLogoutTargets(ctx context.Context, match func(target string) bool) error {
	sessions, err := listISCSISessions(ctx)
	if err != nil {
		return err
	}
	var mine []iscsiSession
	for _, s := range sessions {
		if match(s.Target) {
			mine = append(mine, s)
		}
	}
	if err := m.removeMultipathMaps(ctx, m.sessionDisks(mine)); err != nil {
		return err
	}
	targets := map[string]bool{}
	var errs []error
	for _, s := range sessions {
		if !match(s.Target) {
			continue
		}
		targets[s.Target] = true
		if out, err := iscsiadm(ctx, "-m", "session", "-r", s.SID, "-u").CombinedOutput(); err != nil && exitCode(err) != 21 {
			errs = append(errs, fmt.Errorf("iscsiadm logout of session %s (%s at %s): %w (%s)", s.SID, s.Target, s.Portal, err, strings.TrimSpace(string(out))))
		}
	}
	// Forget the targets too (every portal and iface), so iscsid has nothing to retry and the
	// node keeps no record of volumes it no longer uses.
	if out, err := iscsiadm(ctx, "-m", "node").CombinedOutput(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) == 2 && match(f[1]) {
				targets[f[1]] = true
			}
		}
	}
	for t := range targets {
		_ = iscsiadm(ctx, "-m", "node", "-T", t, "-o", "delete").Run()
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	left, err := listISCSISessions(ctx)
	if err != nil {
		return err
	}
	for _, s := range left {
		if match(s.Target) {
			return fmt.Errorf("still logged in to %s at %s (session %s) after logging out", s.Target, s.Portal, s.SID)
		}
	}
	return nil
}

// ErrDeviceGone is FlushDevice's error for a block device that isn't there any more.
var ErrDeviceGone = errors.New("the block device is gone")

// FlushDevice writes out what the kernel still holds for a raw block device. Raw block
// volumes go through the page cache with no filesystem to flush them; tearing the connection
// down first would race the data against the next node's reads.
func (m *LinuxMounter) FlushDevice(ctx context.Context, devicePath string) error {
	f, err := os.Open(devicePath)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENXIO) || errors.Is(err, syscall.ENODEV) {
		return fmt.Errorf("%w: %v", ErrDeviceGone, err)
	}
	if err == nil {
		_ = f.Close()
	}
	if out, err := exec.CommandContext(ctx, "blockdev", "--flushbufs", devicePath).CombinedOutput(); err != nil {
		return fmt.Errorf("blockdev --flushbufs %s: %w (%s)", devicePath, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

func deterministicHostID(hostNQN string) string {
	sum := sha256.Sum256([]byte(hostNQN))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func (m *LinuxMounter) FormatAndMount(ctx context.Context, source, target, fsType string, mountOpts []string) error {
	if fsType == "" {
		fsType = "ext4"
	}
	if err := os.MkdirAll(target, 0750); err != nil {
		return err
	}
	mounted, err := m.IsMountPoint(target)
	if err != nil {
		return err
	}
	if mounted {
		return nil
	}

	// Check if filesystem already exists on device via blkid.
	existingFS, err := detectFilesystem(ctx, source)
	if err != nil {
		return err
	}
	if existingFS == "" {
		var mkfsArgs []string
		switch fsType {
		case "xfs":
			mkfsArgs = []string{"-f", source}
		default:
			fsType = "ext4"
			mkfsArgs = []string{"-F", source}
		}
		if out, err := exec.CommandContext(ctx, "mkfs."+fsType, mkfsArgs...).CombinedOutput(); err != nil {
			return fmt.Errorf("mkfs.%s %s: %w (%s)", fsType, source, err, strings.TrimSpace(string(out)))
		}
	} else {
		fsType = existingFS
	}

	args := []string{"-t", fsType}
	if len(mountOpts) > 0 {
		args = append(args, "-o", strings.Join(mountOpts, ","))
	}
	args = append(args, source, target)
	if out, err := exec.CommandContext(ctx, "mount", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("mount %s -> %s: %w (%s)", source, target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *LinuxMounter) BindMount(ctx context.Context, source, target string, mountOpts []string, isBlock bool) error {
	if isBlock {
		if err := os.MkdirAll(filepath.Dir(target), 0750); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_RDWR, 0660)
		if err != nil {
			return err
		}
		_ = f.Close()
	} else {
		if err := os.MkdirAll(target, 0750); err != nil {
			return err
		}
	}
	mounted, err := m.IsMountPoint(target)
	if err != nil {
		return err
	}
	if mounted {
		return nil
	}
	opts := append([]string{"bind"}, mountOpts...)
	args := []string{"-o", strings.Join(opts, ","), source, target}
	if out, err := exec.CommandContext(ctx, "mount", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("bind mount %s -> %s: %w (%s)", source, target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *LinuxMounter) Unmount(ctx context.Context, target string) error {
	mounted, err := m.IsMountPoint(target)
	if err != nil {
		return err
	}
	if !mounted {
		return nil
	}
	if out, err := exec.CommandContext(ctx, "umount", target).CombinedOutput(); err != nil {
		return fmt.Errorf("umount %s: %w (%s)", target, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *LinuxMounter) IsMountPoint(target string) (bool, error) {
	if _, err := os.Stat(target); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	err := exec.Command("mountpoint", "-q", target).Run()
	return err == nil, nil
}

func (m *LinuxMounter) ResizeFilesystem(ctx context.Context, devicePath, mountPath string) error {
	if devicePath == "" {
		return fmt.Errorf("device path of staged volume is unknown")
	}
	fsType, err := detectFilesystem(ctx, devicePath)
	if err != nil {
		return err
	}
	if fsType == "" {
		return nil // raw block volume: nothing to grow
	}
	switch fsType {
	case "xfs":
		if out, err := exec.CommandContext(ctx, "xfs_growfs", mountPath).CombinedOutput(); err != nil {
			return fmt.Errorf("xfs_growfs %s: %w (%s)", mountPath, err, strings.TrimSpace(string(out)))
		}
	default:
		if out, err := exec.CommandContext(ctx, "resize2fs", devicePath).CombinedOutput(); err != nil {
			return fmt.Errorf("resize2fs %s: %w (%s)", devicePath, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func (m *LinuxMounter) GetVolumeStats(path string) (VolumeStats, error) {
	info, err := os.Stat(path)
	if err != nil {
		return VolumeStats{}, err
	}
	if info.Mode()&os.ModeDevice != 0 {
		f, err := os.Open(path)
		if err != nil {
			return VolumeStats{}, err
		}
		defer func() { _ = f.Close() }()
		size, err := unix.IoctlGetInt(int(f.Fd()), unix.BLKGETSIZE64)
		if err != nil {
			return VolumeStats{}, err
		}
		return VolumeStats{
			TotalBytes: int64(size),
			IsBlock:    true,
		}, nil
	}

	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return VolumeStats{}, err
	}
	total := int64(st.Blocks) * int64(st.Bsize)
	avail := int64(st.Bavail) * int64(st.Bsize)
	used := (int64(st.Blocks) - int64(st.Bfree)) * int64(st.Bsize)
	return VolumeStats{
		AvailableBytes:  avail,
		TotalBytes:      total,
		UsedBytes:       used,
		AvailableInodes: int64(st.Ffree),
		TotalInodes:     int64(st.Files),
		UsedInodes:      int64(st.Files - st.Ffree),
	}, nil
}

func waitForDevice(ctx context.Context, devPath string) (string, error) {
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if resolved, err := filepath.EvalSymlinks(devPath); err == nil {
			if _, err := os.Stat(resolved); err == nil {
				return resolved, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return "", fmt.Errorf("timed out waiting for device %s", devPath)
}

func iscsiPortalAddr(ip, port string) string {
	if strings.Contains(ip, ":") && !strings.HasPrefix(ip, "[") {
		ip = "[" + ip + "]"
	}
	return ip + ":" + port
}

func (m *LinuxMounter) RescanTarget(ctx context.Context, publishCtx map[string]string) error {
	switch normalizeProtocol(publishCtx["protocol"]) {
	case "ISCSI":
		iqn := publishCtx["target_iqn"]
		if iqn == "" {
			return fmt.Errorf("missing target_iqn in publish_context")
		}
		if out, err := iscsiadm(ctx, "-m", "node", "-T", iqn, "-R").CombinedOutput(); err != nil {
			return fmt.Errorf("iscsiadm rescan %s: %w (%s)", iqn, err, strings.TrimSpace(string(out)))
		}
		// A multipath map takes the new size only once told to (after every path has it).
		sessions, err := listISCSISessions(ctx)
		if err != nil {
			return err
		}
		var mine []iscsiSession
		for _, s := range sessions {
			if s.Target == iqn {
				mine = append(mine, s)
			}
		}
		return m.resizeMultipathMaps(ctx, m.sessionDisks(mine))
	default:
		// NVMe namespaces report capacity changes via AEN; force a rescan of every controller
		// of the subsystem in case the AEN was missed.
		ctrls, _ := filepath.Glob(m.sys("class", "nvme", "nvme*"))
		for _, c := range ctrls {
			if readTrim(filepath.Join(c, "subsysnqn")) == publishCtx["target_nqn"] {
				_ = os.WriteFile(filepath.Join(c, "rescan_controller"), []byte("1"), 0o200)
			}
		}
	}
	return nil
}

// parseBlkid interprets `blkid -p -o export` output and exit status. blkid exits 2 only
// when it positively found no signature; any other failure is reported, never treated as
// "blank", because the caller formats blank devices.
func parseBlkid(out []byte, exitCode int) (string, error) {
	switch exitCode {
	case 0:
	case 2:
		return "", nil
	default:
		return "", fmt.Errorf("blkid failed with exit status %d: %s", exitCode, strings.TrimSpace(string(out)))
	}
	var fsType, ptType string
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "TYPE":
			fsType = v
		case "PTTYPE":
			ptType = v
		}
	}
	if fsType == "" && ptType != "" {
		return "", fmt.Errorf("device carries a %s partition table; refusing to format it", ptType)
	}
	if fsType == "" {
		return "", fmt.Errorf("blkid reported a signature without a filesystem type; refusing to format")
	}
	return fsType, nil
}

func detectFilesystem(ctx context.Context, devicePath string) (string, error) {
	out, err := exec.CommandContext(ctx, "blkid", "-p", "-o", "export", devicePath).CombinedOutput()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return "", fmt.Errorf("run blkid on %s: %w", devicePath, err)
		}
		code = ee.ExitCode()
	}
	fs, perr := parseBlkid(out, code)
	if perr != nil {
		return "", fmt.Errorf("%s: %w", devicePath, perr)
	}
	return fs, nil
}

func (m *LinuxMounter) waitForNVMeDevice(ctx context.Context, targetNQN, nsidStr, wantUUID string) (string, error) {
	deadline := time.Now().Add(15 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		dev, err := m.findNVMeNamespace(targetNQN, nsidStr, wantUUID)
		if err == nil && dev != "" {
			return dev, nil
		}
		if err != nil {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("timed out waiting for NVMe namespace %s of %s", nsidStr, targetNQN)
}

var nvmeNSRegex = regexp.MustCompile(`^nvme\d+n\d+$`)

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// findNVMeNamespace resolves the block device for namespace nsid of subsystem targetNQN
// purely from sysfs. With native multipath (the Fedora/RHEL default) block devices are
// named after the subsystem instance, not the controller, so "/dev/<ctrl>n<nsid>" can be an
// unrelated volume; we therefore match on subsysnqn + nsid and then verify the namespace
// UUID equals the Velocor volume UUID before the device is used.
func (m *LinuxMounter) findNVMeNamespace(targetNQN, nsidStr, wantUUID string) (string, error) {
	nsid := nsidStr
	if nsid == "" || nsid == "0" {
		nsid = "1"
	}
	var parents []string
	if subs, _ := filepath.Glob(m.sys("class", "nvme-subsystem", "*")); len(subs) > 0 {
		parents = append(parents, subs...)
	}
	if ctrls, _ := filepath.Glob(m.sys("class", "nvme", "nvme*")); len(ctrls) > 0 {
		parents = append(parents, ctrls...)
	}
	for _, parent := range parents {
		if readTrim(filepath.Join(parent, "subsysnqn")) != targetNQN {
			continue
		}
		entries, _ := os.ReadDir(parent)
		for _, e := range entries {
			name := e.Name()
			if !nvmeNSRegex.MatchString(name) {
				continue
			}
			blk := m.sys("class", "block", name)
			if readTrim(filepath.Join(blk, "nsid")) != nsid {
				continue
			}
			if wantUUID != "" {
				got := readTrim(filepath.Join(blk, "uuid"))
				if !strings.EqualFold(got, wantUUID) {
					return "", fmt.Errorf("NVMe namespace %s (nsid %s of %s) has UUID %q, expected volume UUID %q; refusing to use it",
						name, nsid, targetNQN, got, wantUUID)
				}
			}
			return "/dev/" + name, nil
		}
	}
	return "", nil
}
