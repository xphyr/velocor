package csi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/velocor/velocor/internal/store"
)

const (
	realNQN = "nqn.2014-08.org.nvmexpress:uuid:3b0a0642-8310-42bf-6899-71043591c56e"
	realID  = "3b0a0642-8310-42bf-6899-71043591c56e"
	realIQN = "iqn.1994-05.com.redhat:bb72d19870e9"
)

func writeIdentity(t *testing.T, nqn, id, iqnFile string) string {
	t.Helper()
	root := t.TempDir()
	for rel, body := range map[string]string{"etc/nvme/hostnqn": nqn, "etc/nvme/hostid": id, "etc/iscsi/initiatorname.iscsi": iqnFile} {
		if body == "" {
			continue
		}
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestReadHostIdentity(t *testing.T) {
	root := writeIdentity(t, realNQN+"\n", strings.ToUpper(realID)+"\n", "## comment\nInitiatorName="+realIQN+"\n")
	got, notes := ReadHostIdentity(root)
	if got != (HostIdentity{HostNQN: realNQN, HostID: realID, InitiatorIQN: realIQN}) || len(notes) != 0 {
		t.Fatalf("%+v %v", got, notes)
	}
	// An NQN is only usable with its host ID (Linux pairs them).
	got, notes = ReadHostIdentity(writeIdentity(t, realNQN, "", "InitiatorName="+realIQN))
	if got.HostNQN != "" || got.HostID != "" || got.InitiatorIQN != realIQN || len(notes) != 2 {
		t.Fatalf("no host ID: %+v %v", got, notes)
	}
	// Names the appliance would refuse aren't reported.
	got, _ = ReadHostIdentity(writeIdentity(t, "not-an-nqn", realID, "InitiatorName=iqn.bad name"))
	if got != (HostIdentity{}) {
		t.Fatalf("bad names: %+v", got)
	}
	if got, notes := ReadHostIdentity(t.TempDir()); got != (HostIdentity{}) || len(notes) != 3 {
		t.Fatalf("no files: %+v %v", got, notes)
	}
}

func TestKubeName(t *testing.T) {
	if got := kubeName(identityPrefix, "Worker_1.Example"); got != "velocor-node-worker-1.example" {
		t.Fatal(got)
	}
	a, b := kubeName(identityPrefix, strings.Repeat("a", 260)+"x"), kubeName(identityPrefix, strings.Repeat("a", 260)+"y")
	if len(a) > 253 || a == b {
		t.Fatalf("long names: %d %q %q", len(a), a, b)
	}
}

// fakeKube serves nodes and configmaps the way the API server does, enough for the driver.
type fakeKube struct {
	mu     sync.Mutex
	cms    map[string]configMap
	tokens []string // bearer tokens seen
	events []map[string]any
}

func (f *fakeKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	const cms = "/api/v1/namespaces/velocor-csi/configmaps"
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/nodes/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/"), "uid": "uid-1"}})
	case r.Method == http.MethodGet && r.URL.Path == cms:
		if r.URL.Query().Get("labelSelector") != identityLabel {
			http.Error(w, "selector", http.StatusBadRequest)
			return
		}
		var items []configMap
		for _, c := range f.cms {
			items = append(items, c)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, cms+"/"):
		c, ok := f.cms[strings.TrimPrefix(r.URL.Path, cms+"/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(c)
	case (r.Method == http.MethodPost && r.URL.Path == cms) || (r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, cms+"/")):
		var c configMap
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &c); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		old, exists := f.cms[c.Metadata.Name]
		if r.Method == http.MethodPost && exists {
			http.Error(w, "exists", http.StatusConflict)
			return
		}
		if r.Method == http.MethodPut && (!exists || old.Metadata.ResourceVersion != c.Metadata.ResourceVersion) {
			http.Error(w, "conflict", http.StatusConflict)
			return
		}
		c.Metadata.ResourceVersion += "1"
		f.cms[c.Metadata.Name] = c
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		_ = json.NewEncoder(w).Encode(c)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/velocor-csi/events":
		var ev map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ev)
		f.events = append(f.events, ev)
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.String(), http.StatusBadRequest)
	}
}

func fakeKubeClient(t *testing.T) (*fakeKube, *kubeClient, string) {
	t.Helper()
	f := &fakeKube{cms: map[string]configMap{}}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("tok-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f, &kubeClient{base: ts.URL, tokenFile: tokenFile, http: ts.Client()}, tokenFile
}

// The node writes its record (created, then updated), owned by its Node; the controller reads
// every node's; the service account token is re-read as the kubelet rotates it.
func TestNodeIdentityRecord(t *testing.T) {
	ctx := context.Background()
	f, k, tokenFile := fakeKubeClient(t)
	id := HostIdentity{HostNQN: realNQN, HostID: realID, InitiatorIQN: realIQN}
	if err := publishNodeIdentity(ctx, k, "velocor-csi", "worker-1", id); err != nil {
		t.Fatal(err)
	}
	cm := f.cms["velocor-node-worker-1"]
	if cm.Metadata.Labels[identityLabel] != "true" || len(cm.Metadata.OwnerReferences) != 1 ||
		cm.Metadata.OwnerReferences[0].Kind != "Node" || cm.Metadata.OwnerReferences[0].UID != "uid-1" || cm.Data["node"] != "worker-1" {
		t.Fatalf("record: %+v", cm)
	}
	if err := os.WriteFile(tokenFile, []byte("tok-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	id.InitiatorIQN = "iqn.1994-05.com.redhat:other"
	if err := publishNodeIdentity(ctx, k, "velocor-csi", "worker-1", id); err != nil {
		t.Fatalf("update: %v", err)
	}
	if f.tokens[len(f.tokens)-1] != "tok-2" || f.tokens[0] != "tok-1" {
		t.Fatalf("tokens: %v", f.tokens)
	}
	// A record whose name doesn't match its node isn't ours; junk names aren't used.
	f.cms["velocor-node-x"] = configMap{Metadata: objectMeta{Name: "velocor-node-x"}, Data: map[string]string{"node": "y", "host_nqn": realNQN, "host_id": realID}}
	f.cms["velocor-node-z"] = configMap{Metadata: objectMeta{Name: "velocor-node-z"}, Data: map[string]string{"node": "z", "host_nqn": realNQN, "host_id": "nope"}}
	all, err := (&KubeNodeIdentities{k: k, namespace: "velocor-csi"}).Reported(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all["worker-1"] != id || all["z"] != (HostIdentity{}) {
		t.Fatalf("reported: %+v", all)
	}
	(&KubeNodeIdentities{k: k, namespace: "velocor-csi"}).Warn(ctx, "worker-1", "DuplicateHostIdentity", "msg")
	if len(f.events) != 1 {
		t.Fatalf("events: %+v", f.events)
	}
	if obj, _ := f.events[0]["involvedObject"].(map[string]any); f.events[0]["type"] != "Warning" ||
		obj["kind"] != "ConfigMap" || obj["name"] != "velocor-node-worker-1" || obj["namespace"] != "velocor-csi" {
		t.Fatalf("events: %+v", f.events)
	}
}

// fakeIdentities is NodeIdentities from a map.
type fakeIdentities struct {
	mu       sync.Mutex
	reported map[string]HostIdentity
	warnings []string
}

func (f *fakeIdentities) Reported(context.Context) (map[string]HostIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]HostIdentity{}
	for k, v := range f.reported {
		out[k] = v
	}
	return out, nil
}

func (f *fakeIdentities) Warn(_ context.Context, node, reason, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.warnings = append(f.warnings, node+" "+reason+": "+msg)
}

func (f *fakeIdentities) set(node string, id HostIdentity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reported[node] = id
}

func TestControllerRegistersHostIdentities(t *testing.T) {
	ctx := context.Background()
	cs, _ := sharedHarness(t)
	ids := &fakeIdentities{reported: map[string]HostIdentity{}}
	cs.SetNodeIdentities(ids)
	rwo := blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	publish := func(name, node string) (string, map[string]string, error) {
		v := newVolume(t, cs, name, rwo)
		r, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: v.GetVolumeId(), NodeId: node,
			VolumeCapability: rwo, VolumeContext: v.GetVolumeContext()})
		return v.GetVolumeId(), r.GetPublishContext(), err
	}
	host := func(node string) *store.Host {
		t.Helper()
		hosts, err := cs.client.ListHosts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hosts {
			if h.Name == "csi-node-"+node {
				return h
			}
		}
		t.Fatalf("no host for %s", node)
		return nil
	}

	// Not reported (yet): the derived names, as ever.
	_, pc, err := publish("pvc-0", "node-0")
	if err != nil {
		t.Fatal(err)
	}
	if h := host("node-0"); h.HostNQN != nodeHostNQN("node-0") || pc[pcHostNQN] != h.HostNQN || pc[pcInitiatorIQN] != nodeInitiatorIQN("node-0") {
		t.Fatalf("unreported: %+v %v", h, pc)
	}

	// Reported: registered and handed to the node.
	ids.set("node-a", HostIdentity{HostNQN: realNQN, HostID: realID, InitiatorIQN: realIQN})
	va, pc, err := publish("pvc-a", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if h := host("node-a"); h.HostNQN != realNQN || h.InitiatorIQN != realIQN || pc[pcHostNQN] != realNQN || pc[pcInitiatorIQN] != realIQN {
		t.Fatalf("reported: %+v %v", h, pc)
	}
	// A repeated publish carries them too.
	if r, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: va, NodeId: "node-a", VolumeCapability: rwo}); err != nil || r.GetPublishContext()[pcHostNQN] != realNQN {
		t.Fatalf("repeat: %v %v", r.GetPublishContext(), err)
	}

	// node-0 reports now, with a volume attached: it keeps its names (nothing refused) until
	// drained, then moves.
	node0 := HostIdentity{HostNQN: "nqn.2014-08.org.nvmexpress:uuid:00000000-0000-4000-8000-000000000000", HostID: "00000000-0000-4000-8000-000000000000", InitiatorIQN: "iqn.1994-05.com.redhat:node0"}
	ids.set("node-0", node0)
	if _, pc, err = publish("pvc-1", "node-0"); err != nil || pc[pcHostNQN] != nodeHostNQN("node-0") {
		t.Fatalf("with a volume attached: %v %v", pc, err)
	}
	exports, _ := cs.client.ListExports(ctx)
	for _, e := range exports {
		if e.NodeID == "node-0" {
			if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: e.VolumeID, NodeId: "node-0"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, pc, err = publish("pvc-2", "node-0"); err != nil || pc[pcHostNQN] != node0.HostNQN || host("node-0").InitiatorIQN != node0.InitiatorIQN {
		t.Fatalf("drained: %v %v", pc, err)
	}

	// A clone of node-a: its NQN is taken, so that protocol stays derived, with a warning; its
	// own IQN is used.
	ids.set("node-b", HostIdentity{HostNQN: realNQN, HostID: realID, InitiatorIQN: "iqn.1994-05.com.redhat:nodeb"})
	if _, pc, err = publish("pvc-b", "node-b"); err != nil || pc[pcHostNQN] != nodeHostNQN("node-b") || pc[pcInitiatorIQN] != "iqn.1994-05.com.redhat:nodeb" {
		t.Fatalf("duplicate: %v %v", pc, err)
	}
	if len(ids.warnings) != 1 || !strings.Contains(ids.warnings[0], "node-b DuplicateHostIdentity") || !strings.Contains(ids.warnings[0], "node-a") {
		t.Fatalf("warnings: %v", ids.warnings)
	}

	// A name an administrator registered by hand isn't taken over.
	if _, err := cs.client.CreateHost(ctx, "db-server", "", "iqn.1994-05.com.redhat:handmade", ""); err != nil {
		t.Fatal(err)
	}
	ids.set("node-c", HostIdentity{InitiatorIQN: "iqn.1994-05.com.redhat:handmade"})
	if _, _, err := publish("pvc-c", "node-c"); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "db-server") {
		t.Fatalf("foreign host: %v, want FailedPrecondition naming db-server", err)
	}
}

// The node connects with the names the controller registered, which must be its derived or
// its own ones.
func TestNodeConnectsAsRegistered(t *testing.T) {
	ns := NewNodeServer("node-a", &fakeMounter{})
	ns.SetHostIdentity(HostIdentity{HostNQN: realNQN, HostID: realID, InitiatorIQN: realIQN})
	d := derivedIdentity("node-a")
	for name, tc := range map[string]struct {
		pc   map[string]string
		want HostIdentity
		bad  bool
	}{
		"older controller": {pc: map[string]string{}, want: d},
		"derived":          {pc: map[string]string{pcHostNQN: d.HostNQN, pcInitiatorIQN: d.InitiatorIQN}, want: d},
		"own":              {pc: map[string]string{pcHostNQN: realNQN, pcInitiatorIQN: realIQN}, want: HostIdentity{HostNQN: realNQN, HostID: realID, InitiatorIQN: realIQN}},
		"mixed":            {pc: map[string]string{pcHostNQN: d.HostNQN, pcInitiatorIQN: realIQN}, want: HostIdentity{HostNQN: d.HostNQN, HostID: d.HostID, InitiatorIQN: realIQN}},
		"someone else's":   {pc: map[string]string{pcHostNQN: "nqn.2014-08.org.nvmexpress:uuid:00000000-0000-4000-8000-000000000000"}, bad: true},
	} {
		got, err := ns.connectAs(tc.pc)
		if tc.bad != (err != nil) || (!tc.bad && got != tc.want) {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	// Without the host's own names (derived mode, or no files), only the derived ones go.
	if _, err := NewNodeServer("node-a", &fakeMounter{}).connectAs(map[string]string{pcHostNQN: realNQN}); err == nil {
		t.Error("a node without its own names took one")
	}
}

// The host's own initiator name logs in through its default iface; no second iface with the same
// name is made for other iSCSI users on the node to pick up.
func TestOwnIQNUsesDefaultIface(t *testing.T) {
	dir := fakeISCSIAdmConfig(t)
	m := &LinuxMounter{HostIQN: realIQN}
	if iface, err := m.ifaceFor(context.Background(), realIQN); err != nil || iface != "default" {
		t.Fatalf("own IQN: %q %v", iface, err)
	}
	if fakeCalls(t, dir, "-m iface") != 0 {
		t.Fatal("an iface was made for the host's own name")
	}
	if iface, err := m.ifaceFor(context.Background(), nodeInitiatorIQN("node-a")); err != nil || !strings.HasPrefix(iface, "velocor-") {
		t.Fatalf("derived IQN: %q %v", iface, err)
	}
}
