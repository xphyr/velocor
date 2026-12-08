package server

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/velocor/velocor/internal/dataplane/planetest"
	"github.com/velocor/velocor/internal/meta"
	"github.com/velocor/velocor/internal/store"
)

// twoArrayPool makes a RAID1 pool of d1+d2 and adds d3+d4 to it as a second array.
func twoArrayPool(t *testing.T, h *harness) (id, first, second string) {
	t.Helper()
	for i, pci := range []string{"0000:01:00.0", "0000:02:00.0", "0000:03:00.0", "0000:04:00.0"} {
		h.addDisk("d"+string(rune('1'+i)), pci)
	}
	id = h.pool("p", "RAID1", "d1", "d2")
	h.reconcile()
	for _, d := range []string{"d3", "d4"} {
		h.expect(h.do("POST", "/api/v1/disks/"+d+":claim", h.admin, nil))(http.StatusOK)
	}
	resp := h.expect(h.do("POST", "/api/v1/pools/"+id+"/arrays", h.admin, map[string]any{"disk_ids": []string{"d3", "d4"}}))(http.StatusCreated)
	if resp["added_bytes"] != float64(planetest.ArrayBytes) {
		t.Fatalf("added: %v", resp)
	}
	second = resp["array"].(string)
	first = h.getPool(id)["array_name"].(string)
	if second != first+"_1" {
		t.Fatalf("second array %q of %q", second, first)
	}
	h.reconcile()
	return id, first, second
}

func memberArrays(p map[string]any) string {
	var out []string
	for _, m := range p["members"].([]any) {
		m := m.(map[string]any)
		a, _ := m["array"].(float64)
		out = append(out, m["disk_id"].(string)+"@"+string(rune('0'+int(a)))+"/"+string(rune('0'+int(m["slot"].(float64)))))
	}
	return strings.Join(out, " ")
}

// docs/review-history.md L-7: disks added to a pool become another array of its level, and the
// thin pool grows onto it.
func TestAddArrayToPool(t *testing.T) {
	h := newHarness(t)
	h.addDisk("d1", "0000:01:00.0")
	h.addDisk("d2", "0000:02:00.0")
	h.addDisk("d3", "0000:03:00.0")
	h.addDisk("d4", "0000:04:00.0")
	h.addDisk("d5", "0000:05:00.0")
	id := h.pool("p", "RAID1", "d1", "d2")
	h.reconcile()
	before := h.getPool(id)["total_bytes"].(float64)
	path := "/api/v1/pools/" + id + "/arrays"

	h.expect(h.do("POST", path, h.admin, map[string]any{"disk_ids": []string{"d3", "d4"}}))(http.StatusBadRequest) // unclaimed
	for _, d := range []string{"d3", "d4", "d5"} {
		h.expect(h.do("POST", "/api/v1/disks/"+d+":claim", h.admin, nil))(http.StatusOK)
	}
	h.expect(h.do("POST", path, h.admin, map[string]any{"disk_ids": []string{"d3"}}))(http.StatusBadRequest)     // a RAID1 of one
	h.expect(h.do("POST", path, h.admin, map[string]any{"disk_ids": []string{"d3", "d1"}}))(http.StatusConflict) // d1 is in the pool
	h.expect(h.do("POST", "/api/v1/pools/nope/arrays", h.admin, map[string]any{"disk_ids": []string{"d3", "d4"}}))(http.StatusNotFound)

	resp := h.expect(h.do("POST", path, h.admin, map[string]any{"disk_ids": []string{"d3", "d4"}}))(http.StatusCreated)
	array := resp["array"].(string)
	h.reconcile()
	p := h.getPool(id)
	if p["health_status"] != "ONLINE" || memberArrays(p) != "d1@0/0 d2@0/1 d3@1/2 d4@1/3" {
		t.Fatalf("after adding: %v %v", p["health_status"], memberArrays(p))
	}
	if more := p["more_arrays"].([]any); len(more) != 1 || more[0] != array {
		t.Fatalf("more_arrays: %v", p["more_arrays"])
	}
	if got := p["total_bytes"].(float64); got != before+float64(planetest.ArrayBytes) {
		t.Fatalf("total %v, want %v + %v", got, before, planetest.ArrayBytes)
	}
	for _, d := range []string{"d3", "d4"} {
		if disk, _ := h.st.GetDisk(d); disk.PoolID != id {
			t.Fatalf("%s not bound to the pool: %+v", d, disk)
		}
	}

	// A disk of the new array fails and is replaced in its own array.
	h.fake.FailDisk("0000:04:00.0")
	h.reconcile()
	if p = h.getPool(id); p["health_status"] != "DEGRADED" || member(p, 3)["state"] != "FAILED" || member(p, 0)["state"] != "ACTIVE" {
		t.Fatalf("after a failure in the second array: %v %v", p["health_status"], p["members"])
	}
	// No more arrays while one is degraded.
	h.addDisk("d6", "0000:06:00.0")
	h.addDisk("d7", "0000:07:00.0")
	for _, d := range []string{"d6", "d7"} {
		h.expect(h.do("POST", "/api/v1/disks/"+d+":claim", h.admin, nil))(http.StatusOK)
	}
	h.expect(h.do("POST", path, h.admin, map[string]any{"disk_ids": []string{"d6", "d7"}}))(http.StatusBadRequest)

	p = h.expect(h.do("POST", "/api/v1/pools/"+id+"/replace", h.admin, map[string]any{"new_disk_id": "d5"}))(http.StatusAccepted)["pool"].(map[string]any)
	if member(p, 3)["disk_id"] != "d5" || member(p, 3)["state"] != "REBUILDING" || memberArrays(p) != "d1@0/0 d2@0/1 d3@1/2 d5@1/3" {
		t.Fatalf("after replace: %v", p["members"])
	}
	h.fake.SetRebuildProgress(array, 100)
	h.reconcile()
	if p = h.getPool(id); p["health_status"] != "ONLINE" || member(p, 3)["state"] != "ACTIVE" {
		t.Fatalf("after the rebuild: %v %v", p["health_status"], p["members"])
	}

	// Deleting the pool deletes both arrays and frees all its disks.
	h.expect(h.do("DELETE", "/api/v1/pools/"+id, h.admin, nil))(http.StatusOK)
	for _, d := range []string{"d1", "d2", "d3", "d5"} {
		if disk, _ := h.st.GetDisk(d); disk.PoolID != "" {
			t.Fatalf("%s still in a pool after the delete", d)
		}
	}
	h.expect(h.do("POST", "/api/v1/pools", h.admin, map[string]any{"name": "again", "raid_level": "RAID1", "disk_ids": []string{"d3", "d5"}}))(http.StatusCreated)
}

// A pool needs every one of its arrays: without one it waits, UNAVAILABLE, and comes back
// when the disks do.
func TestPoolWithAnArrayMissing(t *testing.T) {
	h := newHarness(t)
	id, _, second := twoArrayPool(t, h)
	h.fake.Reboot()
	h.fake.RemoveDisk("0000:03:00.0")
	h.fake.RemoveDisk("0000:04:00.0")
	h.reconcile()
	h.reconcile()
	p := h.getPool(id)
	if p["health_status"] != "UNAVAILABLE" || !strings.Contains(p["status_message"].(string), second) {
		t.Fatalf("second array gone: %v %v", p["health_status"], p["status_message"])
	}
	h.fake.AddDisk("0000:03:00.0")
	h.fake.AddDisk("0000:04:00.0")
	h.reconcile()
	h.reconcile()
	if p = h.getPool(id); p["health_status"] != "ONLINE" || memberArrays(p) != "d1@0/0 d2@0/1 d3@1/2 d4@1/3" {
		t.Fatalf("disks back: %v %v %v", p["health_status"], p["status_message"], memberArrays(p))
	}
}

// One scrub run checks the pool's arrays one after the other.
func TestScrubGoesThroughEveryArray(t *testing.T) {
	h := newHarness(t)
	id, first, second := twoArrayPool(t, h)
	h.fake.SetScrubStep(1 << 30) // each array in one step
	h.expect(h.do("POST", "/api/v1/pools/"+id+"/scrub", h.admin, map[string]any{"repair": true}))(http.StatusAccepted)
	h.fake.SetScrubFindings(first, 1, 0, 0)
	now := time.Now()
	for i := 0; i < 8 && h.scrubRecord(id).State != store.ScrubCompleted; i++ {
		h.tick(now)
		if r := h.scrubRecord(id); r.Array == 1 && len(h.fake.ScrubStarts(second)) == 1 {
			h.fake.SetScrubFindings(second, 2, 0, 0)
		}
	}
	rec := h.scrubRecord(id)
	if rec.State != store.ScrubCompleted || rec.LastCompleted == nil || rec.LastCompleted.RepairedBlocks != 3 {
		t.Fatalf("run: %+v", rec)
	}
	if a, b := h.fake.ScrubStarts(first), h.fake.ScrubStarts(second); !slices.Equal(a, []uint64{0}) || !slices.Equal(b, []uint64{0}) {
		t.Fatalf("scrub starts: %s %v, %s %v", first, a, second, b)
	}
	// A new run starts at the first array again.
	h.expect(h.do("POST", "/api/v1/pools/"+id+"/scrub", h.admin, nil))(http.StatusAccepted)
	if n := len(h.fake.ScrubStarts(first)); n != 2 {
		t.Fatalf("second run started %d scrubs of %s", n, first)
	}
}

// A pool of two arrays is imported whole on another appliance.
func TestImportPoolOfTwoArrays(t *testing.T) {
	f := planetest.New(t)
	dev := &meta.MemDevice{}
	old := appliance(t, f, dev)
	poolID, _, _ := twoArrayPool(t, old)
	old.volume(poolID, "db", 1<<30)
	old.reconcile()

	f.Reboot()
	h := appliance(t, f, dev)
	h.discover(map[string]string{"d1": "0000:01:00.0", "d2": "0000:02:00.0", "d3": "0000:03:00.0", "d4": "0000:04:00.0"})
	list := h.expect(h.do("GET", "/api/v1/pool-imports", h.admin, nil))(http.StatusOK)["candidates"].([]any)
	if len(list) != 1 {
		t.Fatalf("candidates: %v", list)
	}
	c := list[0].(map[string]any)
	if c["pool_id"] != poolID || c["complete"] != true || c["importable"] != true || len(c["arrays"].([]any)) != 2 || c["present"] != float64(4) {
		t.Fatalf("candidate: %v", c)
	}
	h.expect(h.do("POST", "/api/v1/pool-imports", h.admin, map[string]any{"pool_id": poolID}))(http.StatusCreated)
	h.reconcile()
	p := h.getPool(poolID)
	if p["health_status"] != "ONLINE" || memberArrays(p) != "d1@0/0 d2@0/1 d3@1/2 d4@1/3" || len(p["more_arrays"].([]any)) != 1 {
		t.Fatalf("imported: %v %v %v", p["health_status"], p["status_message"], memberArrays(p))
	}
	f.Reboot()
	h.reconcile()
	h.reconcile()
	if p := h.getPool(poolID); p["health_status"] != "ONLINE" {
		t.Fatalf("after a reboot: %v %v", p["health_status"], p["status_message"])
	}
}
