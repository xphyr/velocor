package csi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/velocor/velocor/internal/chap"
	"github.com/velocor/velocor/internal/store"
)

func TestNodeCredentials(t *testing.T) {
	none, err := NodeCredentials("", "", "", "")
	if err != nil || !none.Empty() {
		t.Fatalf("CHAP off: %+v %v", none, err)
	}
	c, err := NodeCredentials("csi", "csi-secret-1234", "appliance", "appliance-secret-1")
	if err != nil {
		t.Fatal(err)
	}
	if chap.ValidateNVMeKey("k", c.NVMeKey) != nil || chap.ValidateNVMeKey("k", c.NVMeCtrlKey) != nil || c.NVMeKey == c.NVMeCtrlKey {
		t.Fatalf("derived keys: %+v", c)
	}
	// The controller and every node derive the same keys from the same Secret.
	if again, _ := NodeCredentials("csi", "csi-secret-1234", "appliance", "appliance-secret-1"); again != c {
		t.Fatal("derivation isn't stable")
	}
	if one, _ := NodeCredentials("csi", "csi-secret-1234", "", ""); one.NVMeCtrlKey != "" || one.MutualUser != "" {
		t.Fatalf("one-way: %+v", one)
	}
	if _, err := NodeCredentials("csi", "short", "", ""); err == nil {
		t.Fatal("a short secret was accepted")
	}
}

// The controller gives a node's group the driver's credentials, and only changes them while the
// node has no volume attached: an attached one would be cut off at its next reconnect.
func TestControllerGivesNodesCredentials(t *testing.T) {
	ctx := context.Background()
	cs, _ := sharedHarness(t)
	rwo := blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	creds, err := NodeCredentials("csi", "csi-secret-1234", "", "")
	if err != nil {
		t.Fatal(err)
	}
	group := func(node string) *store.InitiatorGroup {
		t.Helper()
		igs, err := cs.client.ListInitiatorGroups(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range igs {
			if g.Name == "csi-node-"+node {
				return g
			}
		}
		t.Fatalf("no group for %s", node)
		return nil
	}
	publish := func(name, node string) (string, error) {
		v := newVolume(t, cs, name, rwo)
		_, err := cs.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: v.GetVolumeId(), NodeId: node,
			VolumeCapability: rwo, VolumeContext: v.GetVolumeContext()})
		return v.GetVolumeId(), err
	}

	// Off by default: groups as ever.
	if _, err := publish("pvc-0", "node-0"); err != nil {
		t.Fatal(err)
	}
	if g := group("node-0"); g.CHAPUser != "" || g.NVMeAuth {
		t.Fatalf("CHAP off, yet %+v", g)
	}

	cs.SetCredentials(creds)
	v1, err := publish("pvc-1", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if g := group("node-a"); g.CHAPUser != "csi" || !g.NVMeAuth {
		t.Fatalf("new node's group: %+v", g)
	}

	// A new secret under the same user is noticed too (the tag), and refused likewise.
	rotated, _ := NodeCredentials("csi", "csi-secret-5678", "", "")
	cs.SetCredentials(rotated)
	if _, err := publish("pvc-r", "node-a"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("secret rotated under an attached volume: %v, want FailedPrecondition", err)
	}
	if g := group("node-a"); g.CredentialsTag != credentialsTag(creds) || g.CredentialsTag == credentialsTag(rotated) {
		t.Fatalf("tag: %q", g.CredentialsTag)
	}

	// Turned off while node-a has a volume attached: node-a is refused until it's drained; a
	// node without volumes takes the new settings at once.
	cs.SetCredentials(chap.Credentials{})
	if _, err := publish("pvc-2", "node-a"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("settings changed under an attached volume: %v, want FailedPrecondition", err)
	}
	if g := group("node-a"); g.CHAPUser != "csi" {
		t.Fatalf("node-a's group changed while a volume is attached: %+v", g)
	}
	if _, err := cs.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: v1, NodeId: "node-a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := publish("pvc-3", "node-a"); err != nil {
		t.Fatalf("drained node: %v", err)
	}
	if g := group("node-a"); g.CHAPUser != "" || g.NVMeAuth || g.CredentialsTag != "" {
		t.Fatalf("drained node kept its credentials: %+v", g)
	}
}

// The node record gets the CHAP settings before the login, and "None" without them, so a record
// from before CHAP was turned off doesn't keep it.
func TestISCSILoginSetsCHAP(t *testing.T) {
	dir := fakeISCSIAdmConfig(t)
	c, _ := NodeCredentials("csi", "csi-secret-1234", "appliance", "appliance-secret-1")
	if err := (&LinuxMounter{}).iscsiLogin(context.Background(), "10.0.0.1:3260", "iqn.t:vol-1", "velocor-x", c); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"node.session.auth.authmethod -v CHAP", "node.session.auth.username -v csi", "node.session.auth.password -v csi-secret-1234",
		"node.session.auth.username_in -v appliance", "node.session.auth.password_in -v appliance-secret-1"} {
		if fakeCalls(t, dir, want) != 1 {
			t.Errorf("no %q", want)
		}
	}
	if err := (&LinuxMounter{}).iscsiLogin(context.Background(), "10.0.0.1:3260", "iqn.t:vol-2", "velocor-x", chap.Credentials{}); err != nil {
		t.Fatal(err)
	}
	if fakeCalls(t, dir, "-T iqn.t:vol-2 -p 10.0.0.1:3260 -I velocor-x -o update -n node.session.auth.authmethod -v None") != 1 ||
		fakeCalls(t, dir, "-T iqn.t:vol-2 -p 10.0.0.1:3260 -I velocor-x -o update -n node.session.auth.username") != 0 {
		t.Error("without CHAP the record must say None, and nothing more")
	}
	// The login comes after the settings.
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if i, j := strings.Index(string(b), "iqn.t:vol-1 -p 10.0.0.1:3260 -I velocor-x -o update -n node.session.auth.authmethod"), strings.Index(string(b), "iqn.t:vol-1 -p 10.0.0.1:3260 -I velocor-x --login"); i < 0 || j < i {
		t.Errorf("login before the CHAP settings:\n%s", b)
	}
}
