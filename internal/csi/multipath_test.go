package csi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	mpIQN   = "iqn.2026-11.io.velocor:csi-vol-aaa-ede24dfd845f"
	mpWWID  = "36001405aaaaaaaaaaaaaaaaaaaaaaaa"
	portalA = "192.0.2.10:3260"
	portalB = "198.51.100.10:3260"
)

// mpLab is a node for the multipath tests: fake iscsiadm, multipath and multipathd on PATH (each
// call logged in "calls" as "<tool> <args>"), and a /dev and /sys under root.
type mpLab struct {
	t    *testing.T
	dir  string // the fakes and their state
	root string // dev/ and sys/
	m    *LinuxMounter
}

func newMPLab(t *testing.T) *mpLab {
	t.Helper()
	l := &mpLab{t: t, dir: t.TempDir(), root: t.TempDir()}
	l.m = &LinuxMounter{SysRoot: filepath.Join(l.root, "sys"), DevRoot: filepath.Join(l.root, "dev")}
	scripts := map[string]string{
		// Logins make the portal's by-path link to its disk (file disk-<portal>); a portal with a
		// file down-<portal> refuses, one with slow-<portal> takes 5 s. Node records are lines
		// "<portal>,1 <target>" in file records: a discovery adds one for each target in
		// offers-<portal>.
		"iscsiadm": `#!/bin/bash
d="$(dirname "$0")"; echo "iscsiadm $*" >> "$d/calls"
case "$*" in
  "-m discovery "*) [ -f "$d/hang-$6" ] && sleep 5
    [ -f "$d/offers-$6" ] && while read -r t; do grep -qxF "$6,1 $t" "$d/records" 2>/dev/null || echo "$6,1 $t" >> "$d/records"; done < "$d/offers-$6" ;;
  "-m node") [ -s "$d/records" ] || { echo "iscsiadm: No records found"; exit 21; }; cat "$d/records" ;;
  "-m node -T "*" -p "*" -o delete") grep -vxF "$6,1 $4" "$d/records" > "$d/r.new"; mv "$d/r.new" "$d/records" ;;
  "-m session") [ -s "$d/sessions" ] || { echo "iscsiadm: No active sessions."; exit 21; }; cat "$d/sessions" ;;
  "-m session -r "*" -u") grep -v "^tcp: \[$4\] " "$d/sessions" > "$d/s.new"; mv "$d/s.new" "$d/sessions" ;;
  "-m node -T "*" -p "*" --login")
    [ -f "$d/down-$6" ] && { echo "iscsiadm: connection login retries reached"; exit 8; }
    [ -f "$d/slow-$6" ] && sleep 5
    mkdir -p "$ROOT/dev/disk/by-path"
    ln -s "$ROOT/dev/$(cat "$d/disk-$6")" "$ROOT/dev/disk/by-path/ip-$6-iscsi-$4-lun-0" ;;
esac
exit 0
`,
		"multipathd": `#!/bin/bash
d="$(dirname "$0")"; echo "multipathd $*" >> "$d/calls"
case "$*" in
  "show daemon") [ -f "$d/running" ] || { echo "ux_socket_connect: Connection refused"; exit 1; }; echo "pid 42 idle" ;;
  "resize map "*) echo ok ;;
esac
`,
		// multipath <disk> sets up map dm-9 over the disk when there's a file "creates".
		"multipath": `#!/bin/bash
d="$(dirname "$0")"; echo "multipath $*" >> "$d/calls"
case "$1" in
  -c) [ -f "$d/claims" ] ;;
  "$ROOT"/dev/sd*) [ -f "$d/creates" ] && { sd=$(basename "$1")
    mkdir -p "$ROOT/sys/block/dm-9/dm" "$ROOT/sys/block/$sd/holders/dm-9"
    echo "mpath-` + mpWWID + `" > "$ROOT/sys/block/dm-9/dm/uuid"; touch "$ROOT/dev/dm-9"; } ;;
esac
`,
		// nvme connect is logged only.
		"nvme": `#!/bin/bash
d="$(dirname "$0")"; echo "nvme $*" >> "$d/calls"
`,
	}
	for name, s := range scripts {
		if err := os.WriteFile(filepath.Join(l.dir, name), []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", l.dir+":"+os.Getenv("PATH"))
	t.Setenv("ROOT", l.root)
	t.Setenv("VELOCOR_ISCSIADM", "container")
	// The probe finds a portal down when it has a file unreachable-<portal>.
	probe := portalProbe
	portalProbe = func(_ context.Context, portal string) error {
		if _, err := os.Stat(filepath.Join(l.dir, "unreachable-"+portal)); err == nil {
			time.Sleep(300 * time.Millisecond) // the connect timeout
			return errors.New("connect: i/o timeout")
		}
		return nil
	}
	t.Cleanup(func() { portalProbe = probe })
	hostISCSIAdmOnce, hostISCSIAdm = sync.Once{}, false
	t.Cleanup(func() { hostISCSIAdmOnce, hostISCSIAdm = sync.Once{}, false })
	grace, wait, poll, disc := multipathPathGrace, multipathMapWait, multipathPoll, iscsiDiscoveryTimeout
	multipathPathGrace, multipathMapWait, multipathPoll = 300*time.Millisecond, 300*time.Millisecond, 20*time.Millisecond
	iscsiDiscoveryTimeout = 300 * time.Millisecond
	t.Cleanup(func() {
		multipathPathGrace, multipathMapWait, multipathPoll, iscsiDiscoveryTimeout = grace, wait, poll, disc
	})
	return l
}

func (l *mpLab) file(name, content string) {
	l.t.Helper()
	p := filepath.Join(l.dir, name)
	if strings.Contains(name, "/") {
		p = filepath.Join(l.root, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		l.t.Fatal(err)
	}
}

// disk adds SCSI disk sd reached through portal, as LUN 0 of session sid.
func (l *mpLab) disk(sd, portal, sid string) {
	l.file("disk-"+portal, sd)
	l.file("dev/"+sd, "")
	_ = os.MkdirAll(filepath.Join(l.root, "sys/block", sd, "holders"), 0o755)
	_ = os.MkdirAll(filepath.Join(l.root, "sys/class/iscsi_session/session"+sid+"/device/target"+sid+":0:0", sid+":0:0:0/block", sd), 0o755)
}

// mapOver puts multipath map dm over the disks.
func (l *mpLab) mapOver(dm string, disks ...string) {
	l.file("sys/block/"+dm+"/dm/uuid", "mpath-"+mpWWID+"\n")
	l.file("sys/block/"+dm+"/dm/name", mpWWID+"\n")
	l.file("dev/"+dm, "")
	for _, d := range disks {
		_ = os.MkdirAll(filepath.Join(l.root, "sys/block", d, "holders", dm), 0o755)
	}
}

func (l *mpLab) calls(substr string) int {
	l.t.Helper()
	return fakeCalls(l.t, l.dir, substr)
}

func (l *mpLab) connect() (string, error) {
	return l.m.ConnectTarget(context.Background(), map[string]string{"protocol": "ISCSI", "target_iqn": mpIQN,
		"portals": portalA + "," + portalB}, HostIdentity{})
}

// With multipathd on the host, the node logs in on every portal and stages the multipath map.
func TestISCSIMultipathStage(t *testing.T) {
	l := newMPLab(t)
	l.file("running", "")
	l.disk("sdb", portalA, "2")
	l.disk("sdc", portalB, "3")
	l.mapOver("dm-3", "sdb", "sdc")
	dev, err := l.connect()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(l.root, "dev/dm-3"); dev != want {
		t.Fatalf("staged %s, want the map %s", dev, want)
	}
	for _, p := range []string{portalA, portalB} {
		if l.calls("-p "+p+" -I default --login") != 1 {
			t.Errorf("portal %s: no login", p)
		}
	}
}

// Without multipathd: one session, on the first portal, as before.
func TestISCSIWithoutMultipathd(t *testing.T) {
	l := newMPLab(t)
	l.disk("sdb", portalA, "2")
	l.disk("sdc", portalB, "3")
	dev, err := l.connect()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(l.root, "dev/sdb"); dev != want {
		t.Fatalf("staged %s, want %s", dev, want)
	}
	if l.calls("--login") != 1 || l.calls("multipath ") != 0 {
		t.Fatal("without multipathd: one login, no multipath")
	}
}

// A portal that doesn't answer in time is left out: the volume is staged on the path it has,
// as the single disk when multipath won't take one path (find_multipaths), else as the map.
func TestISCSIMultipathPortalDown(t *testing.T) {
	for _, claims := range []bool{false, true} {
		l := newMPLab(t)
		l.file("running", "")
		l.file("slow-"+portalB, "")
		l.disk("sdb", portalA, "2")
		l.disk("sdc", portalB, "3")
		want := filepath.Join(l.root, "dev/sdb")
		if claims {
			l.file("claims", "")
			l.mapOver("dm-3", "sdb")
			want = filepath.Join(l.root, "dev/dm-3")
		}
		start := time.Now()
		dev, err := l.connect()
		if err != nil {
			t.Fatal(err)
		}
		if dev != want {
			t.Errorf("claims %v: staged %s, want %s", claims, dev, want)
		}
		if d := time.Since(start); d > 4*time.Second {
			t.Errorf("claims %v: waited %v for the slow portal", claims, d)
		}
	}
	l := newMPLab(t)
	l.file("running", "")
	l.file("down-"+portalA, "")
	l.file("down-"+portalB, "")
	if _, err := l.connect(); err == nil || !strings.Contains(err.Error(), portalB) {
		t.Fatalf("no portal answered: %v", err)
	}
}

// Two paths and multipathd sets up no map (blacklisted): it's asked once, then the stage fails
// rather than using one of two disks of the same volume.
func TestISCSIMultipathNoMap(t *testing.T) {
	l := newMPLab(t)
	l.file("running", "")
	l.disk("sdb", portalA, "2")
	l.disk("sdc", portalB, "3")
	if _, err := l.connect(); err == nil || !strings.Contains(err.Error(), "no map") {
		t.Fatalf("got %v, want an error about the missing map", err)
	}
	if l.calls("multipath "+filepath.Join(l.root, "dev/sd")) != 1 { // either path's disk
		b, _ := os.ReadFile(filepath.Join(l.dir, "calls"))
		t.Errorf("multipath wasn't asked to set up the map:\n%s", b)
	}
	// Held by something else than a multipath map: refused at once.
	l.file("sys/block/dm-7/dm/uuid", "LVM-xyz\n")
	_ = os.MkdirAll(filepath.Join(l.root, "sys/block/sdb/holders/dm-7"), 0o755)
	if _, err := l.connect(); err == nil || !strings.Contains(err.Error(), "isn't a multipath map") {
		t.Fatalf("got %v", err)
	}
}

// Unstage removes the map before logging out of its paths; a resize resizes it after the rescan.
func TestISCSIMultipathUnstageAndResize(t *testing.T) {
	l := newMPLab(t)
	l.disk("sdb", portalA, "2")
	l.disk("sdc", portalB, "3")
	l.mapOver("dm-3", "sdb", "sdc")
	l.file("sessions", "tcp: [2] "+portalA+",1 "+mpIQN+" (non-flash)\ntcp: [3] "+portalB+",1 "+mpIQN+" (non-flash)\n")
	pc := map[string]string{"protocol": "ISCSI", "target_iqn": mpIQN}
	if err := l.m.RescanTarget(context.Background(), pc); err != nil {
		t.Fatal(err)
	}
	if l.calls("multipathd resize map "+mpWWID) != 1 {
		t.Error("map not resized")
	}
	if err := l.m.DisconnectTarget(context.Background(), pc); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(l.dir, "calls"))
	flush, logout := strings.Index(string(b), "multipath -f "+mpWWID), strings.Index(string(b), "-m session -r 2 -u")
	if flush < 0 || logout < flush || l.calls("-m session -r 3 -u") != 1 {
		t.Fatalf("want the map removed, then both sessions logged out:\n%s", b)
	}
}

// A portal that doesn't answer discovery gives up after iscsiDiscoveryTimeout (iscsiadm alone
// takes 83 s): without multipath the next portal is tried, with it the other path is used.
func TestISCSIDiscoveryBounded(t *testing.T) {
	for _, multipath := range []bool{false, true} {
		l := newMPLab(t)
		if multipath {
			l.file("running", "")
		}
		l.file("hang-"+portalA, "")
		l.disk("sdb", portalA, "2")
		l.disk("sdc", portalB, "3")
		start := time.Now()
		dev, err := l.connect()
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(l.root, "dev/sdc"); dev != want {
			t.Errorf("multipath %v: staged %s, want %s", multipath, dev, want)
		}
		if d := time.Since(start); d > 4*time.Second {
			t.Errorf("multipath %v: waited %v on the portal that doesn't answer", multipath, d)
		}
	}
}

// A portal that refuses connections is skipped at once, before waiting for the portal's lock or
// the node's turn to discover: volumes staged together don't queue behind it.
func TestISCSIUnreachablePortalSkipped(t *testing.T) {
	l := newMPLab(t)
	l.file("running", "")
	l.file("unreachable-"+portalA, "")
	l.file("hang-"+portalA, "") // would hold the discovery lock, if it got that far
	l.disk("sdb", portalA, "2")
	l.disk("sdc", portalB, "3")
	start := time.Now()
	var wg sync.WaitGroup
	devs, errs := make([]string, 4), make([]error, 4)
	for i := range devs {
		wg.Go(func() {
			devs[i], errs[i] = l.m.ConnectTarget(context.Background(), map[string]string{"protocol": "ISCSI",
				"target_iqn": fmt.Sprintf("%s-%d", mpIQN, i), "portals": portalA + "," + portalB}, HostIdentity{})
		})
	}
	wg.Wait()
	for i := range devs {
		if want := filepath.Join(l.root, "dev/sdc"); errs[i] != nil || devs[i] != want {
			t.Errorf("volume %d: staged %q (%v), want %s", i, devs[i], errs[i], want)
		}
	}
	// One probe's timeout (300 ms), not four in turn.
	if d := time.Since(start); d > 900*time.Millisecond || l.calls("-m discovery -t sendtargets -p "+portalA) != 0 {
		t.Errorf("took %v, %d discoveries of the unreachable portal", d, l.calls("-m discovery -t sendtargets -p "+portalA))
	}
}

// One portal answers and multipath won't take one path by itself: a volume with more portals
// still goes on a map (multipath <disk>), so the others can join it later; if no map comes, the
// disk by itself.
func TestISCSIOnePathStillMapped(t *testing.T) {
	for _, creates := range []bool{true, false} {
		l := newMPLab(t)
		l.file("running", "")
		l.file("down-"+portalB, "")
		l.disk("sdb", portalA, "2")
		want := filepath.Join(l.root, "dev/sdb")
		if creates {
			l.file("creates", "")
			want = filepath.Join(l.root, "dev/dm-9")
		}
		dev, err := l.connect()
		if err != nil {
			t.Fatal(err)
		}
		if dev != want {
			t.Errorf("creates %v: staged %s, want %s", creates, dev, want)
		}
		if l.calls("multipath "+filepath.Join(l.root, "dev/sdb")) != 1 {
			t.Errorf("creates %v: multipath wasn't asked for a map", creates)
		}
	}
	// One portal only: the disk as multipath leaves it, as before.
	l := newMPLab(t)
	l.file("running", "")
	l.file("creates", "")
	l.disk("sdb", portalA, "2")
	dev, err := l.m.ConnectTarget(context.Background(), map[string]string{"protocol": "ISCSI", "target_iqn": mpIQN,
		"portals": portalA}, HostIdentity{})
	if err != nil || dev != filepath.Join(l.root, "dev/sdb") || l.calls("multipath "+filepath.Join(l.root, "dev")) != 0 {
		t.Fatalf("one portal: staged %s (%v)", dev, err)
	}
}

// Sessions queue I/O while they're down (replacement_timeout -1, as NVMe/TCP's ctrl-loss-tmo):
// set in the node record before the login.
func TestISCSIReplacementTimeout(t *testing.T) {
	l := newMPLab(t)
	l.disk("sdb", portalA, "2")
	if _, err := l.connect(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(l.dir, "calls"))
	set := strings.Index(string(b), "-p "+portalA+" -I default -o update -n node.session.timeo.replacement_timeout -v -1")
	login := strings.Index(string(b), "-p "+portalA+" -I default --login")
	if set < 0 || login < set {
		t.Fatalf("want the replacement timeout set before the login:\n%s", b)
	}
}

// The path repair logs in to the portals a volume on a multipath map has no session through;
// not for a volume on a disk by itself, nor without multipathd.
func TestISCSIRepairPaths(t *testing.T) {
	pc := map[string]string{"protocol": "ISCSI", "target_iqn": mpIQN, "portals": portalA + "," + portalB}
	l := newMPLab(t)
	l.file("running", "")
	l.disk("sdb", portalA, "2")
	l.mapOver("dm-3", "sdb")
	l.file("down-"+portalB, "")
	if err := os.MkdirAll(filepath.Join(l.root, "dev/disk/by-path"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(l.root, "dev/sdb"), l.m.iscsiByPath(targetAddr{"192.0.2.10", "3260"}, mpIQN, "0")); err != nil {
		t.Fatal(err)
	}
	dm := filepath.Join(l.root, "dev/dm-3")
	added, err := l.m.RepairPaths(context.Background(), pc, dm, HostIdentity{})
	if len(added) != 0 || err == nil || !strings.Contains(err.Error(), portalB) {
		t.Fatalf("portal still down: added %v, err %v", added, err)
	}
	_ = os.Remove(filepath.Join(l.dir, "down-"+portalB))
	l.disk("sdc", portalB, "3")
	added, err = l.m.RepairPaths(context.Background(), pc, dm, HostIdentity{})
	if err != nil || len(added) != 1 || added[0] != portalB {
		t.Fatalf("portal back: added %v, err %v", added, err)
	}
	if l.calls("--login") != 2 || l.calls("-p "+portalA+" -I default --login") != 0 {
		t.Fatal("want logins on the missing portal only")
	}
	// Both paths there: nothing to do.
	if added, err := l.m.RepairPaths(context.Background(), pc, dm, HostIdentity{}); err != nil || len(added) != 0 || l.calls("--login") != 2 {
		t.Fatalf("all paths there: added %v, err %v", added, err)
	}
	// A disk staged by itself, or no multipathd: left alone.
	l2 := newMPLab(t)
	l2.file("running", "")
	l2.disk("sdc", portalB, "3")
	if added, err := l2.m.RepairPaths(context.Background(), pc, filepath.Join(l2.root, "dev/sdb"), HostIdentity{}); err != nil || len(added) != 0 {
		t.Fatalf("disk by itself: added %v, err %v", added, err)
	}
	_ = os.Remove(filepath.Join(l2.dir, "running"))
	if added, err := l2.m.RepairPaths(context.Background(), pc, filepath.Join(l2.root, "dev/dm-3"), HostIdentity{}); err != nil || len(added) != 0 {
		t.Fatalf("no multipathd: added %v, err %v", added, err)
	}
	if l2.calls("--login") != 0 {
		t.Fatal("logged in where it shouldn't")
	}
}

// NVMe/TCP with native multipath: the repair connects the portals the subsystem has no
// controller at (one that's reconnecting counts as there); a portal that doesn't answer is
// skipped before nvme connect. Without native multipath, nothing.
func TestNVMeRepairPaths(t *testing.T) {
	const nqn = "nqn.2026-11.io.velocor:csi-vol-aaa-ede24dfd845f"
	pc := map[string]string{"protocol": "NVMEOF_TCP", "target_nqn": nqn, "portals": "192.0.2.10:4420,198.51.100.10:4420"}
	l := newMPLab(t)
	l.file("sys/module/nvme_core/parameters/multipath", "Y\n")
	l.file("sys/class/nvme/nvme0/subsysnqn", nqn+"\n")
	l.file("sys/class/nvme/nvme0/address", "traddr=192.0.2.10,trsvcid=4420,src_addr=192.0.2.99\n")
	l.file("sys/class/nvme/nvme1/subsysnqn", "nqn.2026-11.io.velocor:csi-vol-other-1\n")
	l.file("sys/class/nvme/nvme1/address", "traddr=198.51.100.10,trsvcid=4420\n")
	l.file("unreachable-198.51.100.10:4420", "")
	added, err := l.m.RepairPaths(context.Background(), pc, "/dev/nvme0n1", HostIdentity{})
	if len(added) != 0 || err == nil || l.calls("nvme connect") != 0 {
		t.Fatalf("portal down: added %v, err %v, %d connects", added, err, l.calls("nvme connect"))
	}
	_ = os.Remove(filepath.Join(l.dir, "unreachable-198.51.100.10:4420"))
	added, err = l.m.RepairPaths(context.Background(), pc, "/dev/nvme0n1", HostIdentity{})
	if err != nil || len(added) != 1 || added[0] != "198.51.100.10:4420" ||
		l.calls("nvme connect -t tcp -a 198.51.100.10 -s 4420 -n "+nqn+" --ctrl-loss-tmo=-1") != 1 || l.calls("nvme connect") != 1 {
		t.Fatalf("added %v, err %v", added, err)
	}
	l.file("sys/module/nvme_core/parameters/multipath", "N\n")
	if added, err := l.m.RepairPaths(context.Background(), pc, "/dev/nvme0n1", HostIdentity{}); err != nil || len(added) != 0 || l.calls("nvme connect") != 1 {
		t.Fatalf("without native multipath: added %v, err %v", added, err)
	}
}

func (l *mpLab) records() []string {
	l.t.Helper()
	b, _ := os.ReadFile(filepath.Join(l.dir, "records"))
	return strings.Fields(strings.ReplaceAll(string(b), ",1 ", ",1|"))
}

// A discovery lists every target the portal offers, other hosts' volumes too: the records it
// made for other targets are deleted again; the volume's own, and any that were there before
// (another volume's, between its discovery and its login), stay.
func TestDiscoveryKeepsOnlyItsRecords(t *testing.T) {
	l := newMPLab(t)
	l.disk("sdb", portalA, "2")
	other, before := "iqn.2026-11.io.velocor:csi-vol-bbb-0123456789ab", "iqn.2026-11.io.velocor:csi-vol-ccc-0123456789ab"
	l.file("offers-"+portalA, mpIQN+"\n"+other+"\n"+before+"\n")
	l.file("records", portalA+",1 "+before+"\n")
	dev, err := l.m.ConnectTarget(context.Background(), map[string]string{"protocol": "ISCSI", "target_iqn": mpIQN,
		"portals": portalA}, HostIdentity{})
	if err != nil || dev != filepath.Join(l.root, "dev/sdb") {
		t.Fatalf("staged %q: %v", dev, err)
	}
	got := l.records()
	slices.Sort(got)
	if want := []string{portalA + ",1|" + mpIQN, portalA + ",1|" + before}; !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
}

// When the node plugin starts, records of Velocor CSI targets without a session go; those with
// one, and other targets' records, stay.
func TestPruneISCSIRecords(t *testing.T) {
	l := newMPLab(t)
	used, stale := "iqn.2026-11.io.velocor:csi-vol-aaa-0123456789ab", "iqn.2026-11.io.velocor:csi-vol-bbb-0123456789ab"
	foreign := "iqn.2000-01.com.synology:syno2500.pvc-1"
	l.file("records", portalA+",1 "+used+"\n"+portalB+",1 "+used+"\n"+portalA+",1 "+stale+"\n"+portalB+",1 "+stale+"\n"+
		"203.0.113.5:3260,1 "+foreign+"\n")
	l.file("sessions", "tcp: [4] "+portalA+",1 "+used+" (non-flash)\n")
	l.m.PruneISCSIRecords(context.Background())
	got := l.records()
	slices.Sort(got)
	want := []string{"203.0.113.5:3260,1|" + foreign, portalA + ",1|" + used, portalB + ",1|" + used}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("records %q, want %q", got, want)
	}
}
