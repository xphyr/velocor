package csi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		// file down-<portal> refuses, one with slow-<portal> takes 5 s.
		"iscsiadm": `#!/bin/bash
d="$(dirname "$0")"; echo "iscsiadm $*" >> "$d/calls"
case "$*" in
  "-m discovery "*) [ -f "$d/hang-$6" ] && sleep 5 ;;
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
		"multipath": `#!/bin/bash
d="$(dirname "$0")"; echo "multipath $*" >> "$d/calls"
case "$1" in
  -c) [ -f "$d/claims" ] ;;
esac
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
	probe := iscsiProbe
	iscsiProbe = func(_ context.Context, portal string) error {
		if _, err := os.Stat(filepath.Join(l.dir, "unreachable-"+portal)); err == nil {
			time.Sleep(300 * time.Millisecond) // the connect timeout
			return errors.New("connect: i/o timeout")
		}
		return nil
	}
	t.Cleanup(func() { iscsiProbe = probe })
	hostISCSIAdmOnce, hostISCSIAdm = sync.Once{}, false
	t.Cleanup(func() { hostISCSIAdmOnce, hostISCSIAdm = sync.Once{}, false })
	grace, wait, poll, disc := multipathPathGrace, multipathMapWait, multipathPoll, iscsiDiscoveryTimeout
	multipathPathGrace, multipathMapWait, multipathPoll = 300*time.Millisecond, 300*time.Millisecond, 20*time.Millisecond
	iscsiDiscoveryTimeout = 300 * time.Millisecond
	t.Cleanup(func() { multipathPathGrace, multipathMapWait, multipathPoll, iscsiDiscoveryTimeout = grace, wait, poll, disc })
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
