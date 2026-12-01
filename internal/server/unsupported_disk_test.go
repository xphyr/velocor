package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/velocor/velocor/internal/store"
)

// A disk the hardware scan marked unsupported (an NVMe drive with several namespaces) is listed
// but can't be claimed, so it can't go into a pool or replace a member; it isn't offered as
// unclaimed.
func TestUnsupportedDiskCannotBeClaimed(t *testing.T) {
	h := newHarness(t)
	h.addDisk("d1", "0000:01:00.0")
	h.addDisk("d2", "0000:02:00.0")
	const why = "the drive has 2 namespaces; Velocor supports NVMe drives with one namespace"
	if _, err := h.st.MutateDisk("d1", func(d *store.Disk) error { d.Unsupported = why; return nil }); err != nil {
		t.Fatal(err)
	}
	resp := h.expect(h.do("POST", "/api/v1/disks/d1:claim", h.admin, nil))(http.StatusBadRequest)
	if msg, _ := resp["error"].(string); !strings.Contains(msg, why) {
		t.Fatalf("refusal doesn't say why: %v", resp)
	}
	if d, _ := h.st.GetDisk("d1"); d.Claimed || d.Handle != "" {
		t.Fatalf("refused disk was claimed: %+v", d)
	}
	list := h.expect(h.do("GET", "/api/v1/disks?unclaimed_only=true", h.admin, nil))(http.StatusOK)["disks"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["id"] != "d2" {
		t.Fatalf("unclaimed disks: %v, want only d2", list)
	}
	all := h.expect(h.do("GET", "/api/v1/disks", h.admin, nil))(http.StatusOK)["disks"].([]any)
	for _, d := range all {
		if d := d.(map[string]any); d["id"] == "d1" && d["unsupported"] != why {
			t.Fatalf("listing doesn't carry the reason: %v", d)
		}
	}
	h.expect(h.do("POST", "/api/v1/disks/d2:claim", h.admin, nil))(http.StatusOK)
}
