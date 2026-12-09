# Velocor Architecture

**Velocor** is an open-source, API-first, all-flash SAN/NAS storage appliance distribution built on the Linux kernel's storage stack and **Fedora Image Mode (`bootc`)**, with a control plane written in Go. Why the kernel and not a user-space data plane: [design/kernel-dataplane.md](design/kernel-dataplane.md).

## 1. Key Architectural Decisions

1. **Data plane (the kernel) vs. control plane (`velocor-velod` container) on `fedora-bootc:45`:**
   - **Base OS (`quay.io/fedora/fedora-bootc:45`):** Thin, immutable host image: the kernel, the storage tools (mdadm, LVM, device-mapper, nvme-cli), kernel settings, and **Podman Quadlet** service definitions (`/usr/share/containers/systemd/*.container`). The host assembles no arrays and activates no volume groups on its own, and its LVM never looks inside the volumes (they hold clients' data, which can be LVM itself): velod decides what comes up.
   - **Data plane:** md RAID on the claimed disks, an LVM volume group with one thin pool per array (64 KiB chunks, new chunks zeroed, a full pool fails writes at once), a dm-linear wrapper per volume, and the kernel's NVMe/TCP target (nvmet) and iSCSI target (LIO), configured through configfs. NICs with fewer receive queues than CPUs spread their receive work (RPS/RFS), as nvmet does its work on the CPU that received the packets.
   - **Control plane (`velocor-velod` container):** Runs `velod`, owning hardware discovery, desired-state persistence (`/var/lib/velocor/velocor.db`), reconciliation, authentication, Prometheus metrics, and the REST/OpenAPI API. It runs the storage tools in the host's namespaces and is never in the I/O path: restarting or upgrading velod doesn't interrupt I/O. An OS upgrade needs a reboot, which does.

2. **Disks:**
   - **NVMe** and **SATA/SAS SSDs** (and, in a VM, virtio-blk and virtio-scsi disks) stay on their kernel drivers. velod knows a disk by a stable link (an NVMe drive's by-path link, else a by-id link, a WWN first); an SSD with neither a serial number nor a WWN can't be used.
   - **Boot Disk Safety Guard:** `velod` resolves the backing block devices and PCIe BDF addresses for `/`, `/boot`, `/boot/efi`, and `/sysroot` and marks them `is_boot_device = true` so the OS drive can never be claimed or formatted.

3. **Pool & volume hierarchy:**
   - **Disks** are grouped into a **Pool**: an md array (RAID 0, 1 or 10) named `raid_<pool>` with a 1.2 superblock and an internal write-intent bitmap, and on it a volume group with a thin pool, `lvs_<pool>`. The thin pool's data takes 90% of the group; the rest holds its metadata (which velod grows as it fills), LVM's spare copy of that, and a small LV with a copy of the pool's configuration (`velocor-meta`). Disks added later become further arrays of the same level (`raid_<pool>_1`, ...), each another PV of the group that the thin pool grows onto; the pool needs all of them, and velod leaves the group inactive until each is assembled.
   - **Volumes** are thin LVs named by their velod ID, with the namespace UUID in an LVM tag. The targets export the volume's wrapper, `/dev/mapper/velocor-<id>`: suspending the wrappers is how a group snapshot pauses hosts' I/O to all its volumes at once.
   - Every Volume maintains an exclusive `attachment_state` (`UNATTACHED`, `BLOCK_EXPORT`, `FILESYSTEM`) so that a volume exported over SAN protocols can't also be attached locally (Phase 2 NAS).
   - velod reaches all of this through one interface, `dataplane.Plane` (`internal/dataplane`); `kernelplane` implements it on `internal/kernel`, and `planetest` in memory for tests.

4. **Snapshots & Kubernetes CSI Readiness:**
   - Snapshots (read-only thin LVs, inactive until needed) record their parent lineage (`parent_snapshot_id`, `sequence_number`) in `bbolt`.
   - **Changed Block Tracking (CBT) is opt-in.** `velod`'s `blocks:allocated` / `blocks:changed` come from the thin pool's own mappings (`thin_dump`, `thin_delta`), read from a snapshot of its metadata. The CSI driver serves `SnapshotMetadata` (KEP-3314) only when enabled, with the `external-snapshot-metadata` sidecar.
   - Volume and Export creation endpoints are idempotent by name to satisfy Kubernetes CSI controller retry semantics.

5. **Single-Port API + Embedded Web UI + Unified Auth:**
   - `velod` serves REST/JSON (plain `net/http`), an OpenAPI v3 spec, Prometheus `/metrics` (READONLY token required unless `--metrics-public`), and the embedded Web UI (`go:embed`) on a single TLS port (`:8443`). The `.proto` files under `api/` describe the resource model but are not served; there is no gRPC API.
   - A single Auth Interceptor validates both human admin JWT sessions and scoped Personal/Service Access Tokens (`velo_pat_...`) with RBAC roles (`admin`, `csi-provisioner`, `readonly`).
   - Every change made through the API, every sign-in and every database download is recorded in an audit log, a bbolt file of its own beside the configuration database so that restoring the configuration doesn't roll it back.

## Scope: one appliance

Velocor is a single-node appliance. Each pool is one md array on one appliance's own disks:
- there is no second copy on another appliance;
- there is no failover;
- there are no multipath links between appliances. The ANA states in `api/proto` are a
  placeholder for that later feature, and nothing uses them.

Several portals on one appliance give hosts several network paths (NVMe/TCP native multipath,
iSCSI through dm-multipath on hosts that run it),
but they all end at the same box.

**What protects data:** RAID inside the appliance, scheduled scrubs, a copy of each pool's
configuration on the pool itself, and local database backups. Snapshots live on the same pool,
so they are not backups. Copies off the appliance come from a backup tool, through CSI snapshots
or changed-block tracking.

**What hosts see while the appliance is down.** Whenever the appliance is down, every volume on
it is unavailable. That includes a reboot, an OS upgrade (which needs a reboot), a crash and a
power cut.

- **Restarting or upgrading velod:** hosts see nothing. The data plane is the kernel, and velod
  is never in the I/O path.
- **Rebooting the appliance:**
  - At shutdown, once velod has stopped, `velocor-exports-stop.service` ends every host
    connection (it unlinks the NVMe/TCP subsystems from their ports and disables the iSCSI
    target portal groups), so no host write reaches the arrays while they and the disks are
    shut down, and the arrays come back clean. Hosts reconnect when the appliance is back.
  - The API refuses to reboot while hosts are connected, unless the request says `force`. Its
    refusal lists the connected hosts.
  - At boot, velod assembles the pools and puts the exports back; the kernel doesn't keep them
    across a reboot.
  - On the test appliance (a 4-vCPU VM), the API was back about 70 s after an upgrade reboot.
    Real servers add their firmware's start-up time, often minutes.
- **NVMe/TCP hosts connected by the CSI driver** (`--ctrl-loss-tmo=-1 --reconnect-delay=5`):
  - I/O waits, and applications block on it, for as long as the appliance is away;
  - the host retries every 5 s and never gives up the controller;
  - I/O resumes when the exports are back;
  - only the applications' own timeouts can fail it.
- **NVMe/TCP hosts connected by hand:** `nvme connect` gives up after its default
  `ctrl_loss_tmo` of 600 s, then fails I/O. Use `--ctrl-loss-tmo=-1` to wait like the CSI driver.
- **iSCSI hosts connected by the CSI driver:** the driver sets each session's
  `replacement_timeout` to -1, so I/O waits until the session is back, as with NVMe/TCP. With
  dm-multipath, multipathd lowers it to its `fast_io_fail_tmo` (5 s) on the paths it manages,
  and the multipath map queues instead (`no_path_retry queue`, see the README). Volumes attached
  by a driver older than this keep 120 s until their next attach.
- **iSCSI hosts connected by hand:** open-iscsi waits `replacement_timeout` (120 s by default),
  then fails I/O to the file system or application. An appliance that takes longer than that to
  come back, as bare metal can, fails their I/O: set `node.session.timeo.replacement_timeout`
  to -1 (wait) on the hosts if that matters.
- **Kubernetes:**
  - pods using the volumes stall as described above;
  - the CSI controller's calls (create, delete, snapshot, expand) fail and are retried by
    Kubernetes until the API is back;
  - nothing is lost or left half done (see the invariants below).

- **After a crash or a power cut**, md resyncs the regions of each RAID1/RAID10/RAID6 that were
  being written (its write-intent bitmap keeps them: about a second on the lab VM after a hard
  reset under writes). A RAID5 instead keeps a partial parity log, which md replays at the
  next start. The pool
  stays ONLINE and serves I/O meanwhile; its status message says it is resyncing, and scrubs
  wait for it.
- **A power cut while a parity array is missing a disk** is the RAID write hole: a stripe that
  was being written may have parity that doesn't match its data, and what md computes from it
  for the missing disk would be wrong. RAID5's partial parity log closes it, so such a RAID5
  starts degraded like a mirror. md refuses to start such a RAID6 (it has no log); the pool
  waits, UNAVAILABLE, until the disk is back or an operator starts it with `force`
  (docs/review-history.md L-3).

**Plan reboots** like any single-controller array: move or stop the workloads first, or accept
the stall.

## Data-Safety Invariants

These rules are enforced in code and covered by tests: against an in-memory data plane
(`internal/dataplane/planetest`), which models reboots, member loss, rebuilds and error
injection, and against the real kernel (see [testing.md](testing.md)).

1. **The reconciler never creates storage.** Pools are created by the API; after a reboot the reconciler assembles the arrays whose members are all there, or all those the array still had when it last ran, activates their volume groups, and puts wrappers and exports back. Only disks velod has claimed take part. A missing array, thin pool or volume is reported, never re-created, and an array missing a member it had waits for it (or for an operator to start it degraded): the missing copy may be the newer one.
2. **Data plane first, store second.** API handlers only persist a resource after the data plane succeeded and roll back partially created objects on failure. Deletes check store preconditions, delete in the data plane (missing objects are fine), then delete the record.
3. **Data-plane names come from resource IDs**, never user-supplied names. The names that do come from users (NQNs, IQNs) become configfs directories: they are validated where they are entered, and the data plane refuses any that isn't a single path component.
4. **Exports default to deny.** An export with no resolvable initiators is rejected unless `allow_any_host` is set explicitly. NVMe/TCP hosts are admitted by host NQN. LIO admits iSCSI initiators by IQN only: a host's IP address or a group's allowed CIDRs are not enforced for iSCSI, and an export whose ACL has addresses but no IQN is refused.
5. **Status writes are atomic and field-scoped.** The reconciler and handlers use `Mutate*` store calls that read-modify-write a single record inside one bbolt transaction, and only write when the observed status changed.
6. **Disks that are in use are never claimable.** The guard resolves every mount (via `major:minor`, through device-mapper/LVM/LUKS/md), swap device and holder down to physical disks and NVMe controllers (including native-multipath heads), refuses disks with partition tables or filesystem signatures unless `force=true`, and velod refuses to start if the guard cannot initialise.
7. **The CSI node verifies identity before formatting.** NVMe namespaces are resolved via sysfs (`subsysnqn` + `nsid`) and must carry the volume's UUID; `mkfs` only runs when `blkid -p` positively reports a blank device.
