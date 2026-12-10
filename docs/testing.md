# Testing

How Velocor is tested, what the lab has covered, and pitfalls met on the way. Open test gaps are
tracked in [TODO.md](../TODO.md); finished review items in [review-history.md](review-history.md).

## Unit tests

`go test ./...` runs the API, reconciler, CSI driver and CLI against `internal/dataplane/planetest`,
an in-memory data plane that models reboots, member loss, waiting and degraded arrays, rebuilds,
scrubs, snapshot chains, thin allocation and error injection. `internal/kernel` and `kernelplane`
are tested on captured tool output and scripted commands. A fake can share a wrong idea with the
code, which is why the tests on the real kernel exist. `TestCrashMidOperation` stops every
multi-step API operation after each data-plane step (as if velod were killed there) and checks
a new velod on the same database and data plane finishes or undoes it.

## Tests on a real kernel

`internal/kernel`, `internal/dataplane/kernelplane` and `internal/csi` have integration tests (build tag
`kernelintegration`) against real md, LVM thin, device-mapper, nvmet and LIO on loop devices, with
hosts connecting over NVMe/TCP and iSCSI and data read back. They need root:
`make test-kernel` runs them on this machine, `make test-kernel-vm` in a throwaway Fedora VM
under KVM (no root needed; CI runs this and publishes no images unless it passes).

| Covered | |
|---|---|
| Volumes | lifecycle, resize, snapshots, clones, exact allocated/changed blocks, a full pool's ENOSPC |
| Group snapshots | one point in time under dependent writes to two volumes; a reconciler pass in between |
| Exports | allowed and refused hosts, open and closed again, several per volume, several at once, connections listed, a portal taken away ends its connections |
| Arrays | rebuild onto a replacement, scrub, RAID10, RAID5/6 (rebuild, growth with the partial parity log, a power loss with a disk missing, lost data from a bad block), a reboot (complete, degraded, a member missing), pool import, a pool grown onto larger disks, a pool of two arrays (one missing at boot) |
| Bad sectors | an unreadable last copy fails that read only; what it held is named |
| Metadata | the thin pool's grown; a metadata snapshot left by a crash recovered |
| Crashes | LVs left suspended by a killed LVM command (one with a new table loaded) resumed before anything reads them |
| CSI driver | csi-sanity, and the driver's node code with velod on this data plane: write, snapshot, restore, online expansion, raw block, over NVMe/TCP and iSCSI |

## Lab coverage so far

- **Appliance image:** boots with BIOS and UEFI (Secure Boot off); first boot without network;
  only `velocor-admin` key logins; `bootc switch` / rollback keep the database; upgrades through
  the API with pre-upgrade backups; what an upgrade downloads (only the changed layers: 38 MB
  between two builds on the same Fedora base).
- **Disks (QEMU lab VM):** AHCI SATA, virtio-SCSI and NVMe members; hot-unplug
  under writes, replace, rebuild, reboots, start-degraded, pool import, write-cache control;
  disks moved to another controller or PCIe slot (relinked), also with another drive in the
  slot an NVMe drive left; disks added to a pool as a second array (data beyond the first, a
  scrub over both, a boot without the new array's disks); RAID5 and RAID6 through a power cut
  under writes and a boot with a disk missing (every acknowledged write verified), a rebuild
  and a scrub of RAID5.
- **CSI on OpenShift (x86 and Arm clusters):** provision, mount, cross-node re-attach, online
  expansion, snapshots and restore, clones, raw block, RWX block and KubeVirt live migration,
  group snapshots, CBT with upstream's verifier, NVMe/TCP and iSCSI.
- **Multipath (k3s node VM and the appliance VM, two SAN links):** iSCSI with dm-multipath and
  NVMe/TCP native multipath; one path cut, then the other, under writes; every path down for
  90 s and 3 minutes; online resize; raw block; four volumes at once; a node restart with one
  path down; a node without multipathd; a path down at attach added when it comes back; a
  portal taken away from an export; a single iSCSI session through a 150 s outage; planned
  reboots and hard resets of the appliance (exports ended at shutdown, arrays clean or resynced). The links are QEMU UDP socket netdevs between the two
  VMs (no privileges needed), and QMP `set_link` cuts one.
- **velod killed (SIGKILL) in the middle of changes (lab VM):** snapshot, volume and pool
  creates at delays spread over each; after the restart nothing suspended, unmanaged or stuck.
- **Performance:** [performance.md](performance.md).

## Emulated disk errors

QEMU's `blkdebug` driver fails chosen I/O on a lab VM disk, which is how scrub, RAID1 read-error
handling and rebuilds were tested in an appliance. Give the disk a raw file
and a rules file, and attach it as
`-drive if=none,id=D,cache=none,rerror=report,werror=report,driver=raw,file.driver=blkdebug,file.config=D.dbg,file.image.driver=file,file.image.filename=D.raw`
with a `scsi-hd` device. A rule fails reads (or writes) touching one sector, every time:

```
[inject-error]
event = "read_aio"
iotype = "read"
sector = "2097152"
errno = "5"
```

Always set `iotype`: without it, a rule armed by any read also fails writes at its offset
until another error rule fires, which looks like a failed repair write. Check rules with
`qemu-io -c "read 1G 4k" "json:{...}"` before booting a VM with them. The errors persist (a real
drive remaps a sector once it's rewritten), so a rewritten bad sector is still bad the next
time it's read.

An error that happens once (`once = "on"`) never reaches md through `scsi-hd`: the guest's
SCSI layer retries the failed command (QEMU reports it as an aborted command) and the retry
succeeds, as with a transient error on a real disk. To test a read error md repairs, fail every
read of a sector and let its writes succeed; to test a failed repair, fail both.

What md does, seen on the lab VM (2026-12-03): a block one RAID1 member can't read is rewritten
from the other copy in a check as well as a repair, and counted in `mismatch_cnt` (md doesn't
count read errors apart). If that write fails too, md records the block in the member's
bad-block log and keeps the member (flagged `write_error,want_replacement`); it fails the
member only when the log is full. Later scrubs skip a logged block.

## Pitfalls

- **busybox `dd oflag=direct` isn't always direct.** On a device whose DMA alignment its buffer
  misses (an iSCSI disk wanting 64 bytes) busybox quietly drops `O_DIRECT` and writes through the
  page cache, so "completed" writes reach the target later. Use GNU dd (e.g. a UBI image) for
  ordering or durability tests.
- **external-snapshot-metadata v1.1.0's lister** pins an old client library (v1alpha1) and gets a
  404 against the v1beta1 CRD; build it with `replace` directives to the tag's tree. The verifier
  is fine.
- **Kasten 9.0 doesn't use the CSI SnapshotMetadata API** for generic CSI drivers (its CBT paths
  are Azure Disk, AWS EBS, vSphere and KubeVirt's VM-level CBT), so it can't test Velocor's CBT.
- **`helm upgrade --reuse-values`** keeps only the old release's values; prefer
  `--reset-then-reuse-values`.
