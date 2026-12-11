package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/velocor/velocor/internal/auth"
	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/reconciler"
	"github.com/velocor/velocor/internal/store"
)

// startCrashing sends a request straight to the server's handler (not through the test HTTP
// server, whose Close would wait for it) and waits until it either finishes or crashes in the
// data plane (CrashAfter). It reports whether it crashed, and the response if not.
func (h *harness) startCrashing(method, path string, body any) (crashed bool, code int) {
	h.t.Helper()
	var buf []byte
	if body != nil {
		buf, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(buf))
	req.Header.Set("Authorization", "Bearer "+h.admin)
	rec := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() {
		h.srv.Handler().ServeHTTP(rec, req)
		close(finished)
	}()
	select {
	case <-h.fake.Crashed():
		return true, 0
	case <-finished:
		return false, rec.Code
	case <-time.After(10 * time.Second):
		h.t.Fatalf("%s %s neither finished nor crashed", method, path)
	}
	return false, 0
}

// restart is velod starting again after it was killed: a new server and reconciler on the same
// database file and the same data plane (which kept everything done before the crash). The old
// server's request stays stuck where it crashed.
func (h *harness) restart() {
	h.t.Helper()
	dataplane.ForgetExportLocks()
	_ = h.st.Close()
	st, err := store.OpenBoltStore(h.dbPath)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = st.Close() })
	authMgr, err := auth.NewManager(st, "admin-pass-123")
	if err != nil {
		h.t.Fatal(err)
	}
	rec := reconciler.New(st, h.fake, nil, nil)
	rec.SetUnmanagedGrace(0)
	srv := New(st, h.fake, nil, authMgr, rec, nil)
	srv.os.reboot = func() { h.t.Log("reboot requested (fake)") }
	h.st, h.rec, h.srv = st, rec, srv
	h.ts = httptest.NewServer(srv.Handler())
	h.t.Cleanup(h.ts.Close)
	code, resp := h.do("POST", "/api/v1/auth/login", "", map[string]any{"username": "admin", "password": "admin-pass-123"})
	if code != http.StatusOK {
		h.t.Fatalf("login after restart: %d %v", code, resp)
	}
	h.admin = resp["access_token"].(string)
}

// unmanaged lists what the reconciler reports as unmanaged, as kind:name.
func (h *harness) unmanaged() []string {
	var out []string
	for _, o := range h.rec.State().Unmanaged {
		out = append(out, o.Kind+":"+o.Name)
	}
	sort.Strings(out)
	return out
}

// unhealthy lists pools, volumes and exports the API doesn't show as healthy.
func (h *harness) unhealthy() []string {
	var out []string
	for _, kind := range []string{"pools", "volumes", "exports"} {
		_, resp := h.do("GET", "/api/v1/"+kind, h.admin, nil)
		list, _ := resp[kind].([]any)
		for _, it := range list {
			m := it.(map[string]any)
			st := fmt.Sprint(m["health_status"])
			if st == "<nil>" {
				st = fmt.Sprint(m["status"])
			}
			if st != "ONLINE" && st != "<nil>" && st != "" {
				out = append(out, fmt.Sprintf("%s %v %s (%v)", kind, m["name"], st, m["status_message"]))
			}
		}
	}
	return out
}

type crashOp struct {
	name  string
	setup func(h *harness) (method, path string, body any)
	// done checks, after a retry, that the operation took effect once ("" when it did).
	done func(h *harness) string
}

// count is how many records a list endpoint returns under key.
func (h *harness) count(path, key string) int {
	_, resp := h.do("GET", path, h.admin, nil)
	list, _ := resp[key].([]any)
	return len(list)
}

// only is the one record a list endpoint (/api/v1/<kind>) returns.
func (h *harness) only(kind string) map[string]any {
	h.t.Helper()
	_, resp := h.do("GET", "/api/v1/"+kind, h.admin, nil)
	list, _ := resp[kind].([]any)
	if len(list) != 1 {
		h.t.Fatalf("%d %s, want 1", len(list), kind)
	}
	return list[0].(map[string]any)
}

// want returns "" when got is want, else what differs.
func want[T comparable](what string, got, want T) string {
	if got == want {
		return ""
	}
	return fmt.Sprintf("%s: %v, want %v", what, got, want)
}

// crashOps are the API operations that make more than one change to the data plane, or one
// change and a store write.
func crashOps() []crashOp {
	mirror := func(h *harness) string {
		h.addDisk("d1", "0000:01:00.0")
		h.addDisk("d2", "0000:02:00.0")
		id := h.pool("p", "RAID1", "d1", "d2")
		h.reconcile()
		return id
	}
	vol := func(h *harness) (string, string) {
		pid := mirror(h)
		return pid, h.volume(pid, "v", 1<<30)["id"].(string)
	}
	snap := func(h *harness) (string, string) {
		_, vid := vol(h)
		s := h.expect(h.do("POST", "/api/v1/volumes/"+vid+"/snapshots", h.admin, map[string]any{"name": "s"}))(http.StatusCreated)
		return vid, field(s, "snapshot", "id").(string)
	}
	export := func(h *harness) (string, map[string]any) {
		_, vid := vol(h)
		pt := h.expect(h.do("POST", "/api/v1/portals", h.admin, map[string]any{"name": "n", "protocol": "NVMEOF_TCP", "ip_address": "10.0.0.10"}))(http.StatusCreated)
		ig := h.expect(h.do("POST", "/api/v1/initiator-groups", h.admin, map[string]any{"name": "g", "host_nqns": []string{"nqn.2026-01.io.example:h"}}))(http.StatusCreated)
		return vid, map[string]any{"name": "e", "volume_id": vid, "protocol": "NVMEOF_TCP",
			"portal_ids":          []string{field(pt, "portal", "id").(string)},
			"initiator_group_ids": []string{field(ig, "initiator_group", "id").(string)}}
	}
	return []crashOp{
		{"claim disk", func(h *harness) (string, string, any) {
			h.addDisk("d1", "0000:01:00.0")
			return "POST", "/api/v1/disks/d1:claim", nil
		}, func(h *harness) string {
			return want("claimed", h.expect(h.do("GET", "/api/v1/disks/d1", h.admin, nil))(http.StatusOK)["disk"].(map[string]any)["claimed"], any(true))
		}},
		{"release disk", func(h *harness) (string, string, any) {
			h.addDisk("d1", "0000:01:00.0")
			h.expect(h.do("POST", "/api/v1/disks/d1:claim", h.admin, nil))(http.StatusOK)
			return "POST", "/api/v1/disks/d1:release", nil
		}, func(h *harness) string {
			return want("claimed", h.expect(h.do("GET", "/api/v1/disks/d1", h.admin, nil))(http.StatusOK)["disk"].(map[string]any)["claimed"], any(false))
		}},
		{"create pool", func(h *harness) (string, string, any) {
			h.addDisk("d1", "0000:01:00.0")
			h.addDisk("d2", "0000:02:00.0")
			for _, d := range []string{"d1", "d2"} {
				h.expect(h.do("POST", "/api/v1/disks/"+d+":claim", h.admin, nil))(http.StatusOK)
			}
			return "POST", "/api/v1/pools", map[string]any{"name": "p", "raid_level": "RAID1", "disk_ids": []string{"d1", "d2"}}
		}, func(h *harness) string { return want("pools", h.count("/api/v1/pools", "pools"), 1) }},
		{"delete pool", func(h *harness) (string, string, any) {
			return "DELETE", "/api/v1/pools/" + mirror(h), nil
		}, func(h *harness) string { return want("pools", h.count("/api/v1/pools", "pools"), 0) }},
		{"add array", func(h *harness) (string, string, any) {
			pid := mirror(h)
			h.addDisk("d3", "0000:03:00.0")
			h.addDisk("d4", "0000:04:00.0")
			for _, d := range []string{"d3", "d4"} {
				h.expect(h.do("POST", "/api/v1/disks/"+d+":claim", h.admin, nil))(http.StatusOK)
			}
			return "POST", "/api/v1/pools/" + pid + "/arrays", map[string]any{"disk_ids": []string{"d3", "d4"}}
		}, func(h *harness) string {
			return want("arrays", memberArrays(h.only("pools")), "d1@0/0 d2@0/1 d3@1/2 d4@1/3") + want("bytes", h.only("pools")["total_bytes"], any(float64(2<<40)))
		}},
		{"replace disk", func(h *harness) (string, string, any) {
			pid := mirror(h)
			h.fake.FailDisk("0000:01:00.0")
			h.reconcile()
			h.addDisk("d3", "0000:03:00.0")
			h.expect(h.do("POST", "/api/v1/disks/d3:claim", h.admin, nil))(http.StatusOK)
			return "POST", "/api/v1/pools/" + pid + "/replace", map[string]any{"new_disk_id": "d3"}
		}, func(h *harness) string {
			return want("disk in slot 0", member(h.only("pools"), 0)["disk_id"], any("d3"))
		}},
		{"grow pool", func(h *harness) (string, string, any) {
			pid := mirror(h)
			h.fake.SetGrowable(h.getPool(pid)["array_name"].(string), 8<<30)
			h.reconcile()
			return "POST", "/api/v1/pools/" + pid + "/grow", nil
		}, func(h *harness) string {
			return want("bytes", h.only("pools")["total_bytes"], any(float64(1<<40+8<<30)))
		}},
		{"create volume", func(h *harness) (string, string, any) {
			return "POST", "/api/v1/volumes", map[string]any{"name": "v", "pool_id": mirror(h), "size_bytes": 1 << 30}
		}, func(h *harness) string { return want("volumes", h.count("/api/v1/volumes", "volumes"), 1) }},
		{"resize volume", func(h *harness) (string, string, any) {
			_, vid := vol(h)
			return "POST", "/api/v1/volumes/" + vid + ":resize", map[string]any{"new_size_bytes": 2 << 30}
		}, func(h *harness) string { return want("size", h.only("volumes")["size_bytes"], any(float64(2<<30))) }},
		{"purge volume", func(h *harness) (string, string, any) {
			_, vid := vol(h)
			h.expect(h.do("DELETE", "/api/v1/volumes/"+vid, h.admin, nil))(http.StatusOK)
			return "DELETE", "/api/v1/deleted-volumes/" + vid, nil
		}, func(h *harness) string {
			return want("deleted volumes", h.count("/api/v1/deleted-volumes", "volumes"), 0)
		}},
		{"create snapshot", func(h *harness) (string, string, any) {
			_, vid := vol(h)
			return "POST", "/api/v1/volumes/" + vid + "/snapshots", map[string]any{"name": "s"}
		}, func(h *harness) string { return want("snapshots", h.count("/api/v1/snapshots", "snapshots"), 1) }},
		{"clone snapshot", func(h *harness) (string, string, any) {
			_, sid := snap(h)
			return "POST", "/api/v1/snapshots/" + sid + ":clone", map[string]any{"clone_name": "c"}
		}, func(h *harness) string { return want("volumes", h.count("/api/v1/volumes", "volumes"), 2) }},
		{"purge snapshot", func(h *harness) (string, string, any) {
			h.expect(h.do("PUT", "/api/v1/system/snapshot-retention", h.admin, map[string]any{"hours": 24}))(http.StatusOK)
			_, sid := snap(h)
			h.expect(h.do("DELETE", "/api/v1/snapshots/"+sid, h.admin, nil))(http.StatusOK)
			return "DELETE", "/api/v1/deleted-snapshots/" + sid, nil
		}, func(h *harness) string {
			return want("deleted snapshots", h.count("/api/v1/deleted-snapshots", "snapshots"), 0)
		}},
		{"group snapshot", func(h *harness) (string, string, any) {
			pid, vid := vol(h)
			v2 := h.volume(pid, "v2", 1<<30)["id"].(string)
			return "POST", "/api/v1/volume-group-snapshots", map[string]any{"name": "g", "volume_ids": []string{vid, v2}}
		}, func(h *harness) string {
			return want("groups", h.count("/api/v1/volume-group-snapshots", "volume_group_snapshots"), 1) + want("snapshots", h.count("/api/v1/snapshots", "snapshots"), 2)
		}},
		{"create export", func(h *harness) (string, string, any) {
			_, body := export(h)
			return "POST", "/api/v1/exports", body
		}, func(h *harness) string { return want("exports", h.count("/api/v1/exports", "exports"), 1) }},
		{"delete export", func(h *harness) (string, string, any) {
			_, body := export(h)
			e := h.expect(h.do("POST", "/api/v1/exports", h.admin, body))(http.StatusCreated)
			return "DELETE", "/api/v1/exports/" + field(e, "export", "id").(string), nil
		}, func(h *harness) string { return want("exports", h.count("/api/v1/exports", "exports"), 0) }},
	}
}

// docs/review-history.md T-1: velod killed in the middle of an operation, after each of its
// data-plane steps in turn. After a restart the reconciler finishes or undoes what was begun
// (store.Intent): nothing is left that no record accounts for, nothing is stuck, and the
// operation, sent again, takes effect once (or finds it done).
func TestCrashMidOperation(t *testing.T) {
	for _, op := range crashOps() {
		t.Run(strings.ReplaceAll(op.name, " ", "-"), func(t *testing.T) {
			for n := 1; ; n++ {
				h := newHarness(t)
				method, path, body := op.setup(h)
				before := len(h.fake.Calls())
				h.fake.CrashAfter(n)
				crashed, code := h.startCrashing(method, path, body)
				if !crashed {
					if n == 1 {
						t.Fatalf("no data-plane change at all (HTTP %d)", code)
					}
					break
				}
				calls := h.fake.Calls()[before:]
				h.restart()
				h.reconcile()
				if intents, _ := h.st.ListIntents(); len(intents) != 0 {
					t.Errorf("crash after %v: unresolved %+v", calls, intents[0])
				}
				if u := h.unmanaged(); len(u) != 0 {
					t.Errorf("crash after %v: left behind %v", calls, u)
				}
				// A replacement rebuilds; nothing else may stay unwell.
				if sick := h.unhealthy(); len(sick) != 0 && !strings.Contains(sick[0], "REBUILDING") {
					t.Errorf("crash after %v: %v", calls, sick)
				}
				rc, rresp := h.do(method, path, h.admin, body)
				h.reconcile()
				if rc >= 500 {
					t.Errorf("crash after %v: retry %d %v", calls, rc, rresp["error"])
				}
				if msg := op.done(h); msg != "" {
					t.Errorf("crash after %v, retried (%d %v): %s", calls, rc, rresp["error"], msg)
				}
				if u := h.unmanaged(); len(u) != 0 {
					t.Errorf("crash after %v, retried: left behind %v", calls, u)
				}
			}
		})
	}
}

// A change that finished, but whose intent outlived it (velod killed just before dropping it),
// is left as it is: the next run finds the records and only drops the intent.
func TestLeftoverIntentOfFinishedChange(t *testing.T) {
	h := newHarness(t)
	h.addDisk("d1", "0000:01:00.0")
	h.addDisk("d2", "0000:02:00.0")
	h.addDisk("d3", "0000:03:00.0")
	h.addDisk("d4", "0000:04:00.0")
	pid := h.pool("p", "RAID1", "d1", "d2")
	h.reconcile()
	for _, d := range []string{"d3", "d4"} {
		h.expect(h.do("POST", "/api/v1/disks/"+d+":claim", h.admin, nil))(http.StatusOK)
	}
	h.expect(h.do("POST", "/api/v1/pools/"+pid+"/arrays", h.admin, map[string]any{"disk_ids": []string{"d3", "d4"}}))(http.StatusCreated)
	pool := h.getPool(pid)
	thin := pool["thin_pool_name"].(string)
	vid := h.volume(pid, "v", 1<<30)["id"].(string)
	v2 := h.volume(pid, "v2", 1<<30)["id"].(string)
	sid := field(h.expect(h.do("POST", "/api/v1/volumes/"+vid+"/snapshots", h.admin, map[string]any{"name": "s"}))(http.StatusCreated), "snapshot", "id").(string)
	g := h.expect(h.do("POST", "/api/v1/volume-group-snapshots", h.admin, map[string]any{"name": "g", "volume_ids": []string{vid, v2}}))(http.StatusCreated)
	var groupSnaps []string
	for _, sn := range g["snapshots"].([]any) {
		groupSnaps = append(groupSnaps, sn.(map[string]any)["handle"].(string))
	}
	lvs := h.fake.VolumeCount()

	for _, in := range []store.Intent{
		{Kind: store.IntentCreatePool, PoolID: pid, ThinPool: thin, Arrays: []string{pool["array_name"].(string)}},
		{Kind: store.IntentAddArray, PoolID: pid, Arrays: []string{pool["array_name"].(string) + "_1"}},
		{Kind: store.IntentCreateVolumes, PoolID: pid, Names: []string{thin + "/" + vid, thin + "/" + sid}},
		{Kind: store.IntentCreateVolumes, Names: groupSnaps, Group: field(g, "volume_group_snapshot", "id").(string)},
	} {
		in.ID, in.Run = newResourceID("intent"), "an-earlier-run"
		if err := h.st.PutIntent(&in); err != nil {
			t.Fatal(err)
		}
	}
	h.restart()
	h.reconcile()
	if intents, _ := h.st.ListIntents(); len(intents) != 0 {
		t.Fatalf("intents left: %+v", intents)
	}
	if p := h.getPool(pid); p["health_status"] != "ONLINE" || memberArrays(p) != "d1@0/0 d2@0/1 d3@1/2 d4@1/3" {
		t.Fatalf("pool: %v %v", p["health_status"], memberArrays(p))
	}
	if n := h.fake.VolumeCount(); n != lvs {
		t.Fatalf("%d volumes and snapshots in the data plane, had %d", n, lvs)
	}
	if n := h.count("/api/v1/snapshots", "snapshots"); n != 3 {
		t.Fatalf("%d snapshots, want 3", n)
	}
	if u := h.unmanaged(); len(u) != 0 {
		t.Fatalf("unmanaged: %v", u)
	}
}

// An intent of this run is a change in progress: the reconciler leaves it alone.
func TestIntentInProgressLeftAlone(t *testing.T) {
	h := newHarness(t)
	h.addDisk("d1", "0000:01:00.0")
	pid := h.pool("p", "RAID0", "d1")
	h.reconcile()
	thin := h.getPool(pid)["thin_pool_name"].(string)
	// A volume made in the data plane, its record not yet written.
	if _, err := h.fake.CreateVolume(t.Context(), thin, "vol-inflight", 1<<30, true); err != nil {
		t.Fatal(err)
	}
	in := store.Intent{ID: "intent-x", Kind: store.IntentCreateVolumes, PoolID: pid, Names: []string{thin + "/vol-inflight"}, Run: h.rec.RunID()}
	if err := h.st.PutIntent(&in); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	if !h.fake.VolumeExists(thin+"/vol-inflight") || len(must(h.st.ListIntents())) != 1 {
		t.Fatal("an intent in progress was resolved")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
