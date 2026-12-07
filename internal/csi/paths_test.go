package csi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func TestVolumeIDFromTarget(t *testing.T) {
	for pc, want := range map[[2]string]string{
		{"iqn.2026-11.io.velocor:csi-vol-1f203a4deb9e-f0a11de3073d", ""}: "vol-1f203a4deb9e",
		{"", "nqn.2026-11.io.velocor:csi-vol-1f203a4deb9e-shared"}:       "vol-1f203a4deb9e",
		{"iqn.2026-11.io.velocor:iscsi-lab", ""}:                         "",
		{"iqn.2026-11.io.velocor:csi-novolume", ""}:                      "",
		{"", ""}: "",
	} {
		if got := volumeIDFromTarget(map[string]string{"target_iqn": pc[0], "target_nqn": pc[1]}); got != want {
			t.Errorf("%v: %q, want %q", pc, got, want)
		}
	}
}

// writeStage writes stage metadata where the kubelet's staging path for it would be.
func writeStage(t *testing.T, path string, meta stageMetadata) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(path, stageMetaFilename), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The repair finds the volumes staged on the node in the kubelet's staging paths (filesystem,
// raw block, and metadata from before volume_id), and skips a volume busy with another operation.
func TestPathRepairFindsStagedVolumes(t *testing.T) {
	kubelet := t.TempDir()
	csiDir := filepath.Join(kubelet, "plugins", "kubernetes.io", "csi")
	writeStage(t, filepath.Join(csiDir, "csi.velocor.io", "abc123", "globalmount"), stageMetadata{VolumeID: "vol-fs",
		DevicePath: "/dev/dm-3", PublishContext: map[string]string{"target_iqn": "iqn.2026-11.io.velocor:csi-vol-fs-aaaa"}})
	writeStage(t, filepath.Join(csiDir, "volumeDevices", "staging", "pvc-1"), stageMetadata{VolumeID: "vol-blk",
		DevicePath: "/dev/nvme1n1", PublishContext: map[string]string{"target_nqn": "nqn.2026-11.io.velocor:csi-vol-blk-bbbb"}, IsBlock: true})
	writeStage(t, filepath.Join(csiDir, "pv", "pvc-2", "globalmount"), stageMetadata{ // older plugin: no volume_id
		DevicePath: "/dev/dm-4", PublishContext: map[string]string{"target_iqn": "iqn.2026-11.io.velocor:csi-vol-old-cccc"}})
	writeStage(t, filepath.Join(csiDir, "other.driver", "x", "globalmount"), stageMetadata{}) // names no volume: skipped
	_ = os.MkdirAll(filepath.Join(csiDir, "csi.velocor.io", "def456", "globalmount"), 0o755)  // unstaged

	m := newFakeMounter()
	ns := NewNodeServer("node-1", m)
	ns.SetKubeletDir(kubelet)
	unlock, err := ns.lockVolume("vol-blk") // an unstage in progress, say
	if err != nil {
		t.Fatal(err)
	}
	ns.repairPaths(context.Background())
	unlock()
	slices.Sort(m.repaired)
	want := []string{"/dev/dm-3 iqn.2026-11.io.velocor:csi-vol-fs-aaaa", "/dev/dm-4 iqn.2026-11.io.velocor:csi-vol-old-cccc"}
	if !slices.Equal(m.repaired, want) {
		t.Fatalf("repaired %q, want %q", m.repaired, want)
	}
	ns.repairPaths(context.Background())
	if len(m.repaired) != 5 {
		t.Fatalf("second round: %q, want the block volume too", m.repaired)
	}

	// An error is kept (logged once) until a round goes through.
	m.repairErr = errors.New("portal down")
	ns.repairPaths(context.Background())
	if ns.pathErrs["vol-fs"] != "portal down" {
		t.Fatalf("errors kept: %v", ns.pathErrs)
	}
	m.repairErr = nil
	ns.repairPaths(context.Background())
	if len(ns.pathErrs) != 0 {
		t.Fatalf("errors left after a clean round: %v", ns.pathErrs)
	}
	// No kubelet directory: no repair.
	off := NewNodeServer("node-1", m)
	off.RunPathRepair(context.Background()) // returns at once
}

// NodeStage records the volume ID with the stage metadata (for the path repair).
func TestStageRecordsVolumeID(t *testing.T) {
	ns := NewNodeServer("node-1", newFakeMounter())
	staging := t.TempDir()
	_, err := ns.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
		VolumeId: "vol-1", StagingTargetPath: staging, PublishContext: map[string]string{"export_id": "e1"},
		VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER}},
	})
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := readStageMeta(filepath.Join(staging, stageMetaFilename))
	if !ok || meta.VolumeID != "vol-1" {
		t.Fatalf("stage metadata %+v", meta)
	}
}
