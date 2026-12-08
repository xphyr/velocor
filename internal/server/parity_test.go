package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// parityPool makes a pool of level on n new disks d1..dn (PCI slots 01..n).
func parityPool(t *testing.T, h *harness, level string, n int) string {
	t.Helper()
	var ids []string
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("d%d", i)
		h.addDisk(id, fmt.Sprintf("0000:%02x:00.0", i))
		ids = append(ids, id)
	}
	id := h.pool("p", level, ids...)
	h.reconcile()
	return id
}

// docs/review-history.md L-3: RAID5 runs without one disk and no more; a disk is replaced and
// rebuilt as in a mirror.
func TestRaid5Pool(t *testing.T) {
	h := newHarness(t)
	for i, pci := range []string{"0000:0a:00.0", "0000:0b:00.0"} {
		h.addDisk(fmt.Sprintf("x%d", i), pci)
		h.expect(h.do("POST", fmt.Sprintf("/api/v1/disks/x%d:claim", i), h.admin, nil))(http.StatusOK)
	}
	h.expect(h.do("POST", "/api/v1/pools", h.admin, map[string]any{"name": "small", "raid_level": "RAID5", "disk_ids": []string{"x0", "x1"}}))(http.StatusBadRequest)

	id := parityPool(t, h, "RAID5", 3)
	if p := h.getPool(id); p["health_status"] != "ONLINE" || p["raid_level"] != "RAID5" {
		t.Fatalf("new pool: %v %v", p["health_status"], p["raid_level"])
	}
	h.volume(id, "v", 1<<30)
	// Scrubbed like a mirror.
	h.expect(h.do("POST", "/api/v1/pools/"+id+"/scrub", h.admin, nil))(http.StatusAccepted)
	h.expect(h.do("DELETE", "/api/v1/pools/"+id+"/scrub", h.admin, nil))(http.StatusAccepted)

	h.fake.FailDisk("0000:02:00.0")
	h.reconcile()
	p := h.getPool(id)
	if p["health_status"] != "DEGRADED" || member(p, 1)["state"] != "FAILED" {
		t.Fatalf("one disk lost: %v %v", p["health_status"], p["members"])
	}
	// A working disk can't be replaced while one is missing: that would be a second.
	h.addDisk("d4", "0000:04:00.0")
	h.expect(h.do("POST", "/api/v1/disks/d4:claim", h.admin, nil))(http.StatusOK)
	if body := h.expect(h.do("POST", "/api/v1/pools/"+id+"/replace", h.admin, map[string]any{"new_disk_id": "d4", "old_disk_id": "d1", "allow_degraded": true}))(http.StatusBadRequest); !strings.Contains(fmt.Sprint(body["error"]), "can't lose another") {
		t.Fatalf("replace a working disk of a degraded RAID5: %v", body)
	}
	p = h.expect(h.do("POST", "/api/v1/pools/"+id+"/replace", h.admin, map[string]any{"new_disk_id": "d4"}))(http.StatusAccepted)["pool"].(map[string]any)
	if member(p, 1)["disk_id"] != "d4" || member(p, 1)["state"] != "REBUILDING" {
		t.Fatalf("after replace: %v", p["members"])
	}
	h.fake.SetRebuildProgress(p["array_name"].(string), 100)
	h.reconcile()
	if p = h.getPool(id); p["health_status"] != "ONLINE" {
		t.Fatalf("after the rebuild: %v %v", p["health_status"], p["status_message"])
	}

	// Two disks lost: the array stops.
	h.fake.FailDisk("0000:01:00.0")
	h.fake.FailDisk("0000:03:00.0")
	h.reconcile()
	if p = h.getPool(id); p["health_status"] != "FAULTED" {
		t.Fatalf("two disks lost: %v %v", p["health_status"], p["status_message"])
	}
}

// A RAID6 missing a disk after an unclean stop starts only with force; a RAID5 has its partial
// parity log and starts without.
func TestParityStartAfterPowerLoss(t *testing.T) {
	for _, tc := range []struct {
		level     string
		needForce bool
	}{{"RAID6", true}, {"RAID5", false}} {
		t.Run(tc.level, func(t *testing.T) {
			h := newHarness(t)
			id := parityPool(t, h, tc.level, 4)
			array := h.getPool(id)["array_name"].(string)
			h.fake.Reboot()
			h.fake.SetDirty(array)
			h.fake.RemoveDisk("0000:04:00.0")
			h.reconcile()
			if p := h.getPool(id); p["health_status"] != "UNAVAILABLE" {
				t.Fatalf("missing a disk at boot: %v %v", p["health_status"], p["status_message"])
			}
			path := "/api/v1/pools/" + id + "/start-degraded"
			if tc.needForce {
				body := h.expect(h.do("POST", path, h.admin, map[string]any{"confirm": "p"}))(http.StatusBadRequest)
				if !strings.Contains(fmt.Sprint(body["error"]), "force=true") {
					t.Fatalf("refusal: %v", body)
				}
			}
			p := h.expect(h.do("POST", path, h.admin, map[string]any{"confirm": "p", "force": tc.needForce}))(http.StatusOK)["pool"].(map[string]any)
			if p["health_status"] != "DEGRADED" || member(p, 3)["state"] != "MISSING" {
				t.Fatalf("started: %v %v", p["health_status"], p["members"])
			}
		})
	}
}

// A RAID6 pool grows onto larger disks, and takes another array of four or more.
func TestRaid6GrowAndAddArray(t *testing.T) {
	h := newHarness(t)
	id := parityPool(t, h, "RAID6", 4)
	p := h.getPool(id)
	h.fake.SetGrowable(p["array_name"].(string), 8<<30)
	h.reconcile()
	resp := h.expect(h.do("POST", "/api/v1/pools/"+id+"/grow", h.admin, nil))(http.StatusOK)
	if resp["added_bytes"] != float64(8<<30) {
		t.Fatalf("grow: %v", resp)
	}

	for i := 5; i <= 8; i++ {
		d := fmt.Sprintf("d%d", i)
		h.addDisk(d, fmt.Sprintf("0000:%02x:00.0", i))
		h.expect(h.do("POST", "/api/v1/disks/"+d+":claim", h.admin, nil))(http.StatusOK)
	}
	path := "/api/v1/pools/" + id + "/arrays"
	h.expect(h.do("POST", path, h.admin, map[string]any{"disk_ids": []string{"d5", "d6", "d7"}}))(http.StatusBadRequest)
	h.expect(h.do("POST", path, h.admin, map[string]any{"disk_ids": []string{"d5", "d6", "d7", "d8"}}))(http.StatusCreated)
	h.reconcile()
	if p = h.getPool(id); p["health_status"] != "ONLINE" || memberArrays(p) != "d1@0/0 d2@0/1 d3@0/2 d4@0/3 d5@1/4 d6@1/5 d7@1/6 d8@1/7" {
		t.Fatalf("RAID60: %v %v", p["health_status"], memberArrays(p))
	}
}
