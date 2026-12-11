//go:build kernelintegration

// The CSI driver against a real data plane, outside a cluster (docs/review-history.md T-1):
// velod's API on the kernel data plane (md, LVM thin, nvmet and LIO on loop devices), and the
// driver in both roles with the real node code, which connects to this host's own targets
// over NVMe/TCP and iSCSI, makes file systems and mounts them. Needs root, the kernel modules and
// the tools (hack/kernel-tests-vm.sh); the node side's nvme-cli and iscsiadm act on this host.
//
//	go test -c -tags kernelintegration -o csi.test ./internal/csi && sudo ./csi.test -test.v
package csi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	"github.com/velocor/velocor/internal/auth"
	"github.com/velocor/velocor/internal/dataplane/kernelplane"
	"github.com/velocor/velocor/internal/kernel"
	"github.com/velocor/velocor/internal/server"
	"github.com/velocor/velocor/internal/store"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const (
	kitNVMePort = 14431
	kitISCSI    = "127.0.0.1" // port 3260: SELinux lets iscsid connect only to iSCSI ports
)

// kit is a velod on the kernel data plane with one RAID1 pool on two loop devices and an
// NVMe/TCP and an iSCSI portal on 127.0.0.1.
type kit struct {
	t     *testing.T
	ctx   context.Context
	k     *kernel.Plane
	dp    *kernelplane.Plane
	st    *store.BoltStore
	url   string
	admin string
	csi   string // a CSI_PROVISIONER token
	pool  *store.Pool
}

func newKit(t *testing.T) *kit {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	ctx := context.Background()
	k := kernel.New(kernel.Exec{})
	_, _ = k.Run.Run(ctx, "modprobe", "-a", "nvme_tcp", "iscsi_tcp")
	_, _ = k.Run.Run(ctx, "systemctl", "start", "iscsid")
	dp := kernelplane.New(k, nil)
	dp.StateDir = t.TempDir()
	st, err := store.OpenBoltStore(filepath.Join(t.TempDir(), "velod.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	authMgr, err := auth.NewManager(st, "kit-admin-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	_, admin, err := authMgr.CreateApiToken("kit-admin", store.RoleAdmin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, csiTok, err := authMgr.CreateApiToken("kit-csi", store.RoleCSIProvisioner, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.New(st, dp, nil, authMgr, nil, nil).Handler())
	t.Cleanup(ts.Close)
	kt := &kit{t: t, ctx: ctx, k: k, dp: dp, st: st, url: ts.URL, admin: admin, csi: csiTok}

	// Two claimed disks on loop devices, then a pool through the API.
	var ids []string
	for i := range 2 {
		f := filepath.Join("/var/tmp", fmt.Sprintf("velocor-csikit-%06d-%d.img", rand.IntN(1e6), i))
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(f, 2<<30); err != nil {
			t.Fatal(err)
		}
		dev := kt.run("losetup", "--find", "--show", f)
		t.Cleanup(func() {
			_, _ = k.Run.Run(ctx, "losetup", "-d", dev)
			_ = os.Remove(f)
		})
		d := &store.Disk{ID: "kit-" + filepath.Base(dev), Name: filepath.Base(dev), Type: store.DiskTypeSSD, DevicePath: dev, SizeBytes: 2 << 30}
		h, _, err := dp.AttachDisk(ctx, d)
		if err != nil {
			t.Fatalf("attach %s: %v", dev, err)
		}
		d.Claimed, d.Handle = true, h
		if err := st.UpsertDisk(d); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	resp := kt.api("POST", "/api/v1/pools", map[string]any{"name": "kit", "raid_level": "RAID1", "disk_ids": ids}, http.StatusCreated)
	pid := resp["pool"].(map[string]any)["id"].(string)
	if kt.pool, err = st.GetPool(pid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kt.teardown)
	kt.api("POST", "/api/v1/portals", map[string]any{"name": "kit-nvme", "protocol": "NVMEOF_TCP", "ip_address": "127.0.0.1", "port": kitNVMePort}, http.StatusCreated)
	kt.api("POST", "/api/v1/portals", map[string]any{"name": "kit-iscsi", "protocol": "ISCSI", "ip_address": kitISCSI, "port": 3260}, http.StatusCreated)
	return kt
}

func (kt *kit) run(name string, args ...string) string {
	kt.t.Helper()
	out, err := kt.k.Run.Run(kt.ctx, name, args...)
	if err != nil {
		kt.t.Fatalf("%v", err)
	}
	return strings.TrimSpace(string(out))
}

func (kt *kit) api(method, path string, body any, want int) map[string]any {
	kt.t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, _ := http.NewRequestWithContext(kt.ctx, method, kt.url+path, rdr)
	req.Header.Set("Authorization", "Bearer "+kt.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		kt.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != want {
		kt.t.Fatalf("%s %s: HTTP %d, want %d: %v", method, path, resp.StatusCode, want, out)
	}
	return out
}

// teardown removes whatever a failed test left: connections to this velod's targets first
// (only those: the host may have others), then the targets, volumes, thin pool and array.
func (kt *kit) teardown() {
	ctx := context.WithoutCancel(kt.ctx)
	exps, _ := kt.st.ListExports("", "")
	for _, e := range exps {
		if e.SubsystemNQN != "" {
			_, _ = kt.k.Run.Run(ctx, "nvme", "disconnect", "-n", e.SubsystemNQN)
		}
		if e.TargetIQN != "" {
			_, _ = kt.k.Run.Run(ctx, "iscsiadm", "-m", "node", "-T", e.TargetIQN, "-u")
			_, _ = kt.k.Run.Run(ctx, "iscsiadm", "-m", "node", "-T", e.TargetIQN, "-o", "delete")
		}
		_ = kt.dp.RemoveTarget(ctx, e)
	}
	vg := kt.pool.ThinPoolName
	if lvs, err := kt.k.ListVolumes(ctx, vg); err == nil {
		for _, lv := range lvs {
			_, _ = kt.k.Run.Run(ctx, "dmsetup", "remove", "--retry", kernel.WrapperName(lv.Name))
		}
	}
	_, _ = kt.k.Run.Run(ctx, "lvm", "vgremove", "--config", `devices { use_devicesfile = 0 filter = [ "a|^/dev/md|", "r|.*|" ] }`, "-q", "-f", vg)
	_ = kt.dp.DeleteArray(ctx, kt.pool.ArrayName)
}

// driver starts the CSI driver (controller and node) with the real node code.
func (kt *kit) driver() string {
	kt.t.Helper()
	sock := filepath.Join(kt.t.TempDir(), "csi.sock")
	drv, err := NewDriver(DriverConfig{
		Endpoint: "unix://" + sock,
		NodeID:   "kit-node",
		Mode:     ModeAll,
		Client:   NewHTTPClient(kt.url, kt.csi, true),
		Mounter:  NewLinuxMounter(),
	})
	if err != nil {
		kt.t.Fatal(err)
	}
	go func() { _ = drv.Run() }()
	kt.t.Cleanup(drv.Stop)
	for range 100 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return "unix://" + sock
}

// The CSI sanity suite, every node call made for real over NVMe/TCP.
func init() { kernelIntegration = true }

func TestCSISanityOnKernel(t *testing.T) {
	kt := newKit(t)
	cfg := sanity.NewTestConfig()
	cfg.Address = kt.driver()
	dir := t.TempDir()
	cfg.TargetPath = filepath.Join(dir, "target")
	cfg.StagingPath = filepath.Join(dir, "staging")
	cfg.TestVolumeSize = 64 << 20
	cfg.TestVolumeExpandSize = 128 << 20
	cfg.TestVolumeParameters = map[string]string{"protocol": "NVMEOF_TCP"}
	sanity.Test(t, cfg)
	kt.empty()
}

// empty checks that what the CSI calls made is gone again: no volumes or exports in velod, no
// sessions to its targets.
func (kt *kit) empty() {
	kt.t.Helper()
	if n := len(asList(kt.api("GET", "/api/v1/exports", nil, http.StatusOK)["exports"])); n != 0 {
		kt.t.Errorf("%d exports left", n)
	}
	if n := len(asList(kt.api("GET", "/api/v1/volumes", nil, http.StatusOK)["volumes"])); n != 0 {
		kt.t.Errorf("%d volumes left", n)
	}
	out, _ := kt.k.Run.Run(kt.ctx, "nvme", "list-subsys")
	if strings.Contains(string(out), "io.velocor") {
		kt.t.Errorf("NVMe sessions left:\n%s", out)
	}
	if out, _ := kt.k.Run.Run(kt.ctx, "iscsiadm", "-m", "session"); strings.Contains(string(out), "io.velocor") {
		kt.t.Errorf("iSCSI sessions left:\n%s", out)
	}
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// Data through the driver over each protocol: a file system written on one volume, a snapshot of
// it restored to a new volume, which is grown while mounted, and the file read back there.
func TestCSIDataRoundTripOnKernel(t *testing.T) {
	kt := newKit(t)
	conn, err := grpc.NewClient(kt.driver(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctrl, node := csi.NewControllerClient(conn), csi.NewNodeClient(conn)
	ctx := kt.ctx
	mount := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
	block := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
	for _, proto := range []string{"NVMEOF_TCP", "ISCSI"} {
		t.Run(proto, func(t *testing.T) {
			params := map[string]string{"protocol": proto}
			dir := t.TempDir()

			// attach stages and publishes a volume, returning the published path and a detach.
			attach := func(id string, cap *csi.VolumeCapability, name string, vc map[string]string) (string, func()) {
				t.Helper()
				pub, err := ctrl.ControllerPublishVolume(ctx, &csi.ControllerPublishVolumeRequest{VolumeId: id, NodeId: "kit-node", VolumeCapability: cap, VolumeContext: vc})
				if err != nil {
					t.Fatalf("ControllerPublishVolume %s: %v", id, err)
				}
				staging, target := filepath.Join(dir, name+"-staging"), filepath.Join(dir, name+"-target")
				if err := os.MkdirAll(staging, 0o750); err != nil {
					t.Fatal(err)
				}
				if _, err := node.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{VolumeId: id, StagingTargetPath: staging,
					VolumeCapability: cap, PublishContext: pub.PublishContext, VolumeContext: vc}); err != nil {
					t.Fatalf("NodeStageVolume %s: %v", id, err)
				}
				if _, err := node.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{VolumeId: id, StagingTargetPath: staging, TargetPath: target,
					VolumeCapability: cap, PublishContext: pub.PublishContext, VolumeContext: vc}); err != nil {
					t.Fatalf("NodePublishVolume %s: %v", id, err)
				}
				return target, func() {
					t.Helper()
					if _, err := node.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: id, TargetPath: target}); err != nil {
						t.Fatalf("NodeUnpublishVolume %s: %v", id, err)
					}
					if _, err := node.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: id, StagingTargetPath: staging}); err != nil {
						t.Fatalf("NodeUnstageVolume %s: %v", id, err)
					}
					if _, err := ctrl.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: id, NodeId: "kit-node"}); err != nil {
						t.Fatalf("ControllerUnpublishVolume %s: %v", id, err)
					}
				}
			}

			src, err := ctrl.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "src-" + proto, Parameters: params,
				CapacityRange: &csi.CapacityRange{RequiredBytes: 128 << 20}, VolumeCapabilities: []*csi.VolumeCapability{mount}})
			if err != nil {
				t.Fatalf("CreateVolume: %v", err)
			}
			srcID := src.Volume.VolumeId
			data := bytes.Repeat([]byte("velocor T-1 "+proto+"\n"), 4096)
			target, detach := attach(srcID, mount, "src", src.Volume.VolumeContext)
			f := filepath.Join(target, "data")
			if err := os.WriteFile(f, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("sync", "-f", f).CombinedOutput(); err != nil {
				t.Fatalf("sync: %v %s", err, out)
			}
			detach() // unmounted: the snapshot below sees the file system clean

			snap, err := ctrl.CreateSnapshot(ctx, &csi.CreateSnapshotRequest{SourceVolumeId: srcID, Name: "snap-" + proto})
			if err != nil {
				t.Fatalf("CreateSnapshot: %v", err)
			}
			restored, err := ctrl.CreateVolume(ctx, &csi.CreateVolumeRequest{Name: "restored-" + proto, Parameters: params,
				CapacityRange:       &csi.CapacityRange{RequiredBytes: 128 << 20},
				VolumeCapabilities:  []*csi.VolumeCapability{mount},
				VolumeContentSource: &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: snap.Snapshot.SnapshotId}}},
			})
			if err != nil {
				t.Fatalf("CreateVolume from the snapshot: %v", err)
			}
			rID := restored.Volume.VolumeId
			target, detach = attach(rID, mount, "restored", restored.Volume.VolumeContext)
			if got, err := os.ReadFile(filepath.Join(target, "data")); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("the restored file: %d bytes, %v", len(got), err)
			}

			// Grown while mounted: the volume, then its file system.
			if _, err := ctrl.ControllerExpandVolume(ctx, &csi.ControllerExpandVolumeRequest{VolumeId: rID,
				CapacityRange: &csi.CapacityRange{RequiredBytes: 512 << 20}, VolumeCapability: mount}); err != nil {
				t.Fatalf("ControllerExpandVolume: %v", err)
			}
			if _, err := node.NodeExpandVolume(ctx, &csi.NodeExpandVolumeRequest{VolumeId: rID, VolumePath: target,
				StagingTargetPath: filepath.Join(dir, "restored-staging"), CapacityRange: &csi.CapacityRange{RequiredBytes: 512 << 20}, VolumeCapability: mount}); err != nil {
				t.Fatalf("NodeExpandVolume: %v", err)
			}
			stats, err := node.NodeGetVolumeStats(ctx, &csi.NodeGetVolumeStatsRequest{VolumeId: rID, VolumePath: target})
			if err != nil {
				t.Fatalf("NodeGetVolumeStats: %v", err)
			}
			var total int64
			for _, u := range stats.Usage {
				if u.Unit == csi.VolumeUsage_BYTES {
					total = u.Total
				}
			}
			if total < 400<<20 {
				t.Fatalf("file system after growing to 512 MiB: %d bytes", total)
			}
			if got, err := os.ReadFile(filepath.Join(target, "data")); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("the file after growing: %d bytes, %v", len(got), err)
			}
			detach()

			// The source as a raw block device: the file system's first block is there.
			blockTarget, detach := attach(srcID, block, "block", src.Volume.VolumeContext)
			sb := make([]byte, 2048)
			bf, err := os.Open(blockTarget)
			if err != nil {
				t.Fatal(err)
			}
			_, err = bf.ReadAt(sb, 0)
			_ = bf.Close()
			if err != nil || sb[1080] != 0x53 || sb[1081] != 0xef { // ext4's magic at 1024+56
				t.Fatalf("raw block read: %v, magic %x%x", err, sb[1081], sb[1080])
			}
			detach()

			for _, id := range []string{rID, srcID} {
				if _, err := ctrl.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id}); err != nil {
					t.Fatalf("DeleteVolume %s: %v", id, err)
				}
			}
			if _, err := ctrl.DeleteSnapshot(ctx, &csi.DeleteSnapshotRequest{SnapshotId: snap.Snapshot.SnapshotId}); err != nil {
				t.Fatalf("DeleteSnapshot: %v", err)
			}
		})
	}
	kt.empty()
}
