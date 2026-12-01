package store

import (
	"path/filepath"
	"testing"
)

// The scan owns Unsupported: it sets and clears it, except while an NVMe drive has no kernel
// device (on a userspace driver), when its namespaces can't be seen and the last reason stays.
func TestScanOwnsUnsupported(t *testing.T) {
	st, err := OpenBoltStore(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	scan := func(devPath, why string) string {
		t.Helper()
		if err := st.SyncDiscoveredDisk(&Disk{ID: "nv", Type: DiskTypeNVMe, PCIAddress: "0000:01:00.0", DevicePath: devPath, Unsupported: why}); err != nil {
			t.Fatal(err)
		}
		d, err := st.GetDisk("nv")
		if err != nil {
			t.Fatal(err)
		}
		return d.Unsupported
	}
	if got := scan("/dev/nvme0n1", "2 namespaces"); got != "2 namespaces" {
		t.Fatalf("set: %q", got)
	}
	if got := scan("", ""); got != "2 namespaces" {
		t.Fatalf("no kernel device: %q, want the last reason kept", got)
	}
	if got := scan("/dev/nvme0n1", ""); got != "" {
		t.Fatalf("one namespace again: %q, want it cleared", got)
	}
}
