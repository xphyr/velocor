package csi

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
)

// Outside a host-PID pod (as in unit tests) the bundled iscsiadm is used; beside a host the
// host's own, through nsenter. VELOCOR_ISCSIADM=container forces the bundled one.
func TestISCSIAdmSelection(t *testing.T) {
	reset := func() { hostISCSIAdmOnce = sync.Once{}; hostISCSIAdm = false }
	t.Cleanup(reset)

	reset()
	t.Setenv("VELOCOR_ISCSIADM", "container")
	if c := iscsiadm(context.Background(), "-m", "session"); !strings.HasSuffix(c.Path, "iscsiadm") && c.Args[0] != "iscsiadm" {
		t.Fatalf("forced container mode ran %v", c.Args)
	}

	reset()
	t.Setenv("VELOCOR_ISCSIADM", "")
	host, _ := os.Readlink(hostMountNS)
	self, _ := os.Readlink("/proc/self/ns/mnt")
	c := iscsiadm(context.Background(), "-m", "session")
	got := strings.Join(c.Args, " ")
	if host != "" && self != "" && host != self {
		if c.Args[0] != "nsenter" || !strings.HasSuffix(got, "iscsiadm -m session") {
			t.Fatalf("beside a host: %q, want nsenter ... iscsiadm -m session", got)
		}
	} else if c.Args[0] != "iscsiadm" {
		t.Fatalf("same mount namespace as PID 1: %q, want the bundled iscsiadm", got)
	}
}

// Beside a host, the multipath tools also run in the host's IPC namespace (device-mapper's udev
// semaphores); iscsiadm only in its mount namespace.
func TestHostToolNamespaces(t *testing.T) {
	t.Cleanup(func() { hostISCSIAdmOnce = sync.Once{}; hostISCSIAdm = false })
	hostISCSIAdmOnce = sync.Once{}
	hostISCSIAdmOnce.Do(func() {})
	hostISCSIAdm = true
	for name, wantIPC := range map[string]bool{"iscsiadm": false, "multipath": true, "multipathd": true} {
		got := strings.Join(hostTool(context.Background(), name, "-x").Args, " ")
		if !strings.HasPrefix(got, "nsenter --mount="+hostMountNS) || !strings.HasSuffix(got, " "+name+" -x") ||
			strings.Contains(got, "--ipc="+hostIPCNS) != wantIPC {
			t.Errorf("%s: %q", name, got)
		}
	}
}
