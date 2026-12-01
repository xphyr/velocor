package csi

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/velocor/velocor/internal/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The controller serializes calls per volume, name and node, not globally. These run what the
// CSI sidecars do at once (they call in parallel) against the real API, and check that the races
// the old global lock kept away stay away.

const concurrency = 8

// together runs f(i) for i in [0, n) at once and returns the errors.
func together(n int, f func(i int) error) []error {
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() { <-start; errs[i] = f(i) })
	}
	close(start)
	wg.Wait()
	return errs
}

func newVolume(t *testing.T, cs *ControllerServer, name string, cap *csi.VolumeCapability) *csi.Volume {
	t.Helper()
	r, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{Name: name, VolumeCapabilities: []*csi.VolumeCapability{cap},
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30}, Parameters: map[string]string{"protocol": "NVMEOF_TCP"}})
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return r.GetVolume()
}

// A provisioner retrying a CreateVolume that is still running gets the same volume, not a second.
func TestConcurrentCreatesOfOneNameMakeOneVolume(t *testing.T) {
	cs, _ := sharedHarness(t)
	rwo := blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	ids := make([]string, concurrency)
	for i, err := range together(concurrency, func(i int) error {
		r, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{Name: "pvc-same", VolumeCapabilities: []*csi.VolumeCapability{rwo},
			CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30}, Parameters: map[string]string{"protocol": "NVMEOF_TCP"}})
		if err == nil {
			ids[i] = r.GetVolume().GetVolumeId()
		}
		return err
	}) {
		if err != nil || ids[i] != ids[0] {
			t.Fatalf("create %d: %q, %v (first %q)", i, ids[i], err, ids[0])
		}
	}
	vols, _ := cs.client.ListVolumes(context.Background())
	if len(vols) != 1 {
		t.Fatalf("%d volumes, want 1", len(vols))
	}
	// Snapshots likewise.
	snaps := make([]string, concurrency)
	for i, err := range together(concurrency, func(i int) error {
		r, err := cs.CreateSnapshot(context.Background(), &csi.CreateSnapshotRequest{Name: "snap-same", SourceVolumeId: ids[0]})
		if err == nil {
			snaps[i] = r.GetSnapshot().GetSnapshotId()
		}
		return err
	}) {
		if err != nil || snaps[i] != snaps[0] {
			t.Fatalf("snapshot %d: %q, %v (first %q)", i, snaps[i], err, snaps[0])
		}
	}
	if all, _ := cs.client.ListSnapshots(context.Background()); len(all) != 1 {
		t.Fatalf("%d snapshots, want 1", len(all))
	}
}

// A single-node volume published to several nodes at once goes to exactly one.
func TestConcurrentPublishesOfOneVolume(t *testing.T) {
	cs, _ := sharedHarness(t)
	rwo := blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	vol := newVolume(t, cs, "pvc-rwo", rwo)
	ok := 0
	for i, err := range together(concurrency, func(i int) error {
		_, err := cs.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{VolumeId: vol.GetVolumeId(),
			NodeId: fmt.Sprintf("node-%d", i), VolumeCapability: rwo, VolumeContext: vol.GetVolumeContext()})
		return err
	}) {
		switch status.Code(err) {
		case codes.OK:
			ok++
		case codes.FailedPrecondition:
		default:
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	exps, _ := cs.client.ListVolumeExports(context.Background(), vol.GetVolumeId())
	if ok != 1 || len(exps) != 1 {
		t.Fatalf("%d publishes succeeded, %d exports; want 1 and 1", ok, len(exps))
	}
}

// Nodes joining and leaving a shared volume at once all end up in (and out of) its one export.
func TestConcurrentSharedPublishes(t *testing.T) {
	cs, _ := sharedHarness(t)
	rwx := blockCap(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER)
	vol := newVolume(t, cs, "pvc-rwx", rwx)
	node := func(i int) string { return fmt.Sprintf("node-%d", i) }
	for i, err := range together(concurrency, func(i int) error {
		_, err := cs.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{VolumeId: vol.GetVolumeId(),
			NodeId: node(i), VolumeCapability: rwx, VolumeContext: vol.GetVolumeContext()})
		return err
	}) {
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	exps, _ := cs.client.ListVolumeExports(context.Background(), vol.GetVolumeId())
	if len(exps) != 1 || len(exps[0].NodeIDs) != concurrency || len(exps[0].InitiatorGroupIDs) != concurrency {
		t.Fatalf("exports %+v; want one with %d nodes and groups", exps, concurrency)
	}
	for i, err := range together(concurrency, func(i int) error {
		_, err := cs.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{VolumeId: vol.GetVolumeId(), NodeId: node(i)})
		return err
	}) {
		if err != nil {
			t.Fatalf("unpublish %d: %v", i, err)
		}
	}
	if exps, _ = cs.client.ListVolumeExports(context.Background(), vol.GetVolumeId()); len(exps) != 0 {
		t.Fatalf("export left after every node left: %+v", exps[0])
	}
}

// Volumes published at once to a node seen for the first time make one host and one initiator
// group for it.
func TestConcurrentPublishesToANewNode(t *testing.T) {
	cs, _ := sharedHarness(t)
	rwo := blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	vols := make([]*csi.Volume, concurrency)
	for i := range vols {
		vols[i] = newVolume(t, cs, fmt.Sprintf("pvc-%d", i), rwo)
	}
	for i, err := range together(concurrency, func(i int) error {
		_, err := cs.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{VolumeId: vols[i].GetVolumeId(),
			NodeId: "node-new", VolumeCapability: rwo, VolumeContext: vols[i].GetVolumeContext()})
		return err
	}) {
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	hosts, _ := cs.client.ListHosts(context.Background())
	igs, _ := cs.client.ListInitiatorGroups(context.Background())
	if len(hosts) != 1 || len(igs) != 1 {
		t.Fatalf("%d hosts and %d initiator groups for one node, want 1 and 1", len(hosts), len(igs))
	}
}

// slowClient makes volume creates and export creates take a while and counts how many run at
// once.
type slowClient struct {
	VelocorClient
	running, most atomic.Int32
}

func (c *slowClient) slow() func() {
	n := c.running.Add(1)
	for m := c.most.Load(); n > m && !c.most.CompareAndSwap(m, n); m = c.most.Load() {
	}
	time.Sleep(100 * time.Millisecond)
	return func() { c.running.Add(-1) }
}

func (c *slowClient) CreateVolume(ctx context.Context, req CreateVolumeRequest) (*store.Volume, error) {
	defer c.slow()()
	return c.VelocorClient.CreateVolume(ctx, req)
}

func (c *slowClient) CreateExport(ctx context.Context, req CreateExportRequest) (*store.Export, error) {
	defer c.slow()()
	return c.VelocorClient.CreateExport(ctx, req)
}

// Calls for different volumes don't wait for each other (a burst of KubeVirt clones or a node's
// pods starting used to go through one at a time).
func TestControllerCallsForDifferentVolumesOverlap(t *testing.T) {
	cs, _ := sharedHarness(t)
	slow := &slowClient{VelocorClient: cs.client}
	cs.client = slow
	rwo := blockCap(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)
	vols := make([]*csi.Volume, concurrency)
	for i, err := range together(concurrency, func(i int) error {
		r, err := cs.CreateVolume(context.Background(), &csi.CreateVolumeRequest{Name: fmt.Sprintf("pvc-%d", i), VolumeCapabilities: []*csi.VolumeCapability{rwo},
			CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30}, Parameters: map[string]string{"protocol": "NVMEOF_TCP"}})
		if err == nil {
			vols[i] = r.GetVolume()
		}
		return err
	}) {
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if m := slow.most.Swap(0); m < 2 {
		t.Fatalf("at most %d creates ran at once", m)
	}
	for i, err := range together(concurrency, func(i int) error {
		_, err := cs.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{VolumeId: vols[i].GetVolumeId(),
			NodeId: fmt.Sprintf("node-%d", i%2), VolumeCapability: rwo, VolumeContext: vols[i].GetVolumeContext()})
		return err
	}) {
		if err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	if m := slow.most.Load(); m < 2 {
		t.Fatalf("at most %d publishes ran at once", m)
	}
}

// A call waiting for a busy volume gives up when its caller does.
func TestControllerLockWaitEndsWithTheCall(t *testing.T) {
	var l keyLocks
	unlock, err := l.lock(context.Background(), "vol:a")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := l.lock(ctx, "vol:a"); status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("waiting on a held key: %v, want DeadlineExceeded", err)
	}
	other, err := l.lock(ctx, "vol:b")
	if err != nil {
		t.Fatalf("another key: %v", err)
	}
	other()
	unlock()
	again, err := l.lock(context.Background(), "vol:a")
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	again()
}
