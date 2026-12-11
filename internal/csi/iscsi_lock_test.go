package csi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/velocor/velocor/internal/chap"
)

// fakeISCSIAdmConfig installs an iscsiadm that keeps the iface in a file and notes, in
// "overlap", every call that touched the iface or a portal's discovery data while another call
// was still on it (each such call takes 50 ms).
func fakeISCSIAdmConfig(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/bin/bash
d="$(dirname "$0")"; echo "$*" >> "$d/calls"
busy() { mkdir "$d/busy-$1" 2>/dev/null || { echo "$1" >> "$d/overlap"; return; }; sleep 0.05; rmdir "$d/busy-$1"; }
case "$*" in
  "-m iface -I "*" -o new") busy iface; echo "iface.initiatorname = <empty>" > "$d/iface" ;;
  "-m iface -I "*" -o update "*) busy iface; echo "iface.initiatorname = ${*: -1}" > "$d/iface" ;;
  "-m iface -I "*) busy iface; [ -f "$d/iface" ] || exit 21; echo "iface.iscsi_ifacename = $4"; cat "$d/iface" ;;
  "-m discovery "*) busy "portal-$6"; busy discovery ;;
  "-m node -T "*" -o update "*) busy "portal-$6" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "iscsiadm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("VELOCOR_ISCSIADM", "container")
	hostISCSIAdmOnce, hostISCSIAdm = sync.Once{}, false
	t.Cleanup(func() { hostISCSIAdmOnce, hostISCSIAdm = sync.Once{}, false })
	noProbe(t)
	return dir
}

// noProbe makes every portal answer the connection probe (the tests' portals are
// documentation addresses).
func noProbe(t *testing.T) {
	probe := portalProbe
	portalProbe = func(context.Context, string) error { return nil }
	t.Cleanup(func() { portalProbe = probe })
}

func fakeCalls(t *testing.T, dir, substr string) int {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	n := 0
	for line := range strings.Lines(string(b)) {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

func noOverlap(t *testing.T, dir string) {
	t.Helper()
	if b, err := os.ReadFile(filepath.Join(dir, "overlap")); err == nil {
		t.Fatalf("concurrent iscsiadm calls on the same configuration: %q", b)
	}
}

// Volumes staged at once on one node share the iface: it is set up once, by one call at a
// time, and an iface already set up is not rewritten (a rewrite raced with other volumes'
// iscsiadm calls reading it: "not a valid iSCSI interface configuration file", exit 7).
func TestISCSIIfaceConcurrentStages(t *testing.T) {
	dir := fakeISCSIAdmConfig(t)
	const iqn = "iqn.2026-11.io.velocor:node-1"
	var wg sync.WaitGroup
	names := make([]string, 8)
	errs := make([]error, 8)
	for i := range names {
		wg.Go(func() { names[i], errs[i] = iscsiIface(context.Background(), iqn) })
	}
	wg.Wait()
	for i := range names {
		if errs[i] != nil || names[i] != names[0] || !strings.HasPrefix(names[0], "velocor-") {
			t.Fatalf("call %d: %q, %v (first %q)", i, names[i], errs[i], names[0])
		}
	}
	noOverlap(t, dir)
	if n, u := fakeCalls(t, dir, "-o new"), fakeCalls(t, dir, "-o update"); n != 1 || u != 1 {
		t.Fatalf("iface created %d and updated %d times, want once each", n, u)
	}
	if _, err := iscsiIface(context.Background(), iqn); err != nil || fakeCalls(t, dir, "-o update") != 1 {
		t.Fatalf("set-up iface was rewritten (err %v)", err)
	}
	// A different initiator name in the file (edited by hand) is put right.
	_ = os.WriteFile(filepath.Join(dir, "iface"), []byte("iface.initiatorname = iqn.other\n"), 0o644)
	if _, err := iscsiIface(context.Background(), iqn); err != nil || fakeCalls(t, dir, "-o update") != 2 {
		t.Fatalf("wrong initiator name not updated (err %v)", err)
	}
}

func TestIfaceInitiatorName(t *testing.T) {
	out := "# BEGIN RECORD 6.2.1.11\niface.iscsi_ifacename = velocor-1a2b3c4d\niface.net_ifacename = <empty>\n" +
		"iface.initiatorname = iqn.2026-11.io.velocor:node-1\niface.transport_name = tcp\n# END RECORD\n"
	if got := ifaceInitiatorName(out); got != "iqn.2026-11.io.velocor:node-1" {
		t.Fatalf("got %q", got)
	}
	if got := ifaceInitiatorName("iface.initiatorname = <empty>\n"); got != "<empty>" {
		t.Fatalf("unset: got %q", got)
	}
}

// Discovery on one portal (which rewrites its send_targets entry and creates node records) runs
// one at a time, only adds records (-o new: the default rewrites other volumes' records), and
// never runs while another portal's discovery does (open-iscsi fails discoveries run at once).
func TestISCSIDiscoveryConcurrentStages(t *testing.T) {
	dir := fakeISCSIAdmConfig(t)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		portal := []string{"192.0.2.10:3260", "198.51.100.10:3260"}[i%2]
		wg.Go(func() {
			errs[i] = (&LinuxMounter{}).iscsiLogin(context.Background(), portal, fmt.Sprintf("iqn.t:vol-%d", i), "velocor-x", chap.Credentials{})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("login %d: %v", i, err)
		}
	}
	noOverlap(t, dir)
	if d, n := fakeCalls(t, dir, "-m discovery"), fakeCalls(t, dir, "-m discovery -t sendtargets -p 192.0.2.10:3260 -I velocor-x -o new"); d != 8 || n != 4 {
		t.Fatalf("%d discoveries, %d with -o new on the first portal; want 8 and 4", d, n)
	}
}
