# SPDK in Velocor: what we found, and why we left it

**Status:** archive. Velocor ran its data plane on SPDK from the start of the project until
2026-11-24, when the kernel data plane (md, LVM thin, nvmet, LIO) replaced it. This document
keeps what we learned about SPDK in one place, so it isn't lost with the code:
- the bugs and gaps we found, with their causes;
- the five patches we carried;
- the performance findings;
- the operational lessons;
- the decision to move away.

It replaces the two upstream write-ups that were in `docs/upstream/`. Nothing was ever sent
upstream (see [section 7](#7-upstream-what-was-never-sent)).

- **SPDK version:** v26.09, commit `0bbb7fe4dccfb31e8d446da8822360704949d1e9`.
- **Last Velocor tree with SPDK:** commit `e3a081b`, the parent of `b054fce`. The patches,
  `Containerfile.spdk`, the SPDK client (`internal/spdk`), its stateful fake and the real-SPDK
  integration tests are all there. For example:
  `git show e3a081b:deploy/containers/spdk-patches/0004-raid-scrub.patch`.
- **The decision**, with the alternatives and the measurements:
  [design/kernel-dataplane.md](../design/kernel-dataplane.md).
- **Item IDs** (P0-7, L-2, …) are the ones used in [review-history.md](../review-history.md) and
  [TODO.md](../../TODO.md).

---

## 1. How Velocor used SPDK

Everything below the API was SPDK, in one `spdk_tgt` process that velod drove over JSON-RPC
(`/run/velocor/spdk.sock`):

| Layer | SPDK component |
|---|---|
| Drives | Userspace NVMe driver through vfio (IOMMU required); SATA/SAS SSDs through `bdev_uring`, or `bdev_aio` as the fallback |
| Redundancy | `bdev_raid`: RAID0 and RAID1, with superblocks |
| Volumes | lvol/blobstore: thin and thick lvols, snapshots, clones, QoS; 1 MiB clusters |
| Exports | NVMe-oF/TCP target and iSCSI target |
| Pool metadata copy | An 8 MiB `velocor-meta` lvol, written through ublk by a helper process (P0-3) |

It ran on one reactor (`-m 0x1`) with 1 GiB of hugepages, in its own container image
(`velocor-spdk`), embedded in the OS image by digest.

The attraction was a single, fast, userspace data path with no kernel block layer in it, and one
process to drive.

## 2. Why we left

Two code reviews (2026-11-15/16) and about a week of lab work produced a working appliance. They
also produced a steady stream of problems that were SPDK's, not ours. By 2026-11-20 we carried five
SPDK patches, and six more roadmap items each needed another one (the full table is in
[the design note, section 1](../design/kernel-dataplane.md#1-where-we-were)).

**The trigger was P0-7** ([section 3.7](#37-p0-7-one-unreadable-sector-took-a-mirror-offline)).
One unreadable sector on the last good copy took a mirror pool offline, and the automatic
rebuild then repeated it. That is a data-loss class failure, in a common case on large drives,
that we would have had to design and patch ourselves. SPDK's RAID module is good engineering
with a short history, and we had become its maintainers.

**The options considered** (details in the design note, section 2):
- **A. Stay on SPDK** and keep patching `bdev_raid`: bad-block handling, a resync bitmap, grow,
  RAID10, parity RAID with a write-hole journal.
- **B. Hybrid:** kernel md and LVM underneath, SPDK's targets on top through `bdev_uring` or
  `bdev_aio`. Rejected after measuring: the hybrids were the slowest, had the worst tail latency,
  and `bdev_uring` passes no FLUSH or discard (`bdev_aio` passes FLUSH but no discard).
- **B'. md under SPDK lvol.** The worst of both.
- **C. Kernel end to end:** md, LVM thin, nvmet, LIO. **Chosen.**
- **D. Port md and LVM into SPDK.** Rejected. It would be a GPL fork that can never go upstream,
  a rewrite rather than a port, and it would lose md's twenty years of fixes.

**What it cost** (the three-way benchmark, 2026-11-20, in
[performance.md](../performance.md#2026-11-20-spdk-against-the-kernel-data-path-three-ways)):
- Latency at queue depth 1: identical on every stack.
- Deep reads: about even.
- Deep random writes on a mirror: about 28% lower on the kernel (20k against 29.5k IOPS). The
  cause is md's mirror write path.
- CPU: SPDK did about 30% more IOPS per CPU spent at depth, but kept a whole vCPU polling while
  idle.
- Later, with RPS/RFS on the single-queue NIC (K-3), kernel 4k random reads beat SPDK (47.1k
  against 45.6k IOPS) and random writes were 17% behind.
- Real NVMe, where SPDK's userspace driver should win, was never measured.

**Revisit** if peak mirror write IOPS on real NVMe ever becomes the metric Velocor must win.
The benchmark method is in the repository.

**Timeline:**
- 2026-11-20: decided.
- 2026-11-23: kernel data plane implemented (K-1, K-2).
- 2026-11-24: validated on both clusters (K-3), and SPDK removed from code, images, CI and the
  appliance (K-4).

## 3. Bugs and gaps we found

Each entry gives what we saw, the cause, and what we did. They are ordered roughly by how much
they hurt.

### 3.1 P1-10: iSCSI WRITE SAME deadlocked the target on thin volumes

**Symptom.** Running `mkfs.ext4` twice on an iSCSI LUN of a thin lvol hung the LUN for ever.
The second run discards the whole device, then zeroes it with WRITE SAME.
- Nothing was logged, and the iSCSI poll group spun at about 85% CPU.
- ABORT TASK isn't supported, and LUN RESET didn't clear it.
- `spdk_tgt` couldn't shut down and needed SIGKILL after 120 s.

**Cause** (`lib/scsi/scsi_bdev.c`, unchanged on SPDK master as of 2026-11-17):
1. **Unbounded fan-out.** SPDK ran a WRITE SAME as one single-block bdev write per block, and
   `bdev_scsi_split()` kept submitting children until the bdev_io pool returned `-ENOMEM`.
   - The Block Limits VPD advertises MAXIMUM WRITE SAME LENGTH = 4 MiB, which is 8192 blocks at
     512 B. So one command became 8192 bdev I/Os.
   - Linux zeroing (BLKZEROOUT, mkfs) sends up to the queue depth (32) of these commands.
2. **Starvation.** After a whole-device UNMAP, every one of those writes needs a cluster
   allocation.
   - The allocation's metadata write runs on the blobstore md thread.
   - The flood emptied the global bdev_io pool (65535), so the md thread's request went to its
     own `io_wait_queue`.
   - That queue is only woken by a bdev_io freed on the same thread (`spdk_bdev_free_io()`), and
     the md thread had nothing in flight. It never woke.
3. **Lost completions.** The return values of `bdev_scsi_split()` (from the `-ENOMEM`
   resubmission and the child-completion path) and of `bdev_scsi_process_block_resubmit()` were
   ignored. A split that ended there with an error never completed its SCSI task.

**Evidence** (thin 3 GiB lvol on raid1 of two `bdev_uring` disks, 512 B blocks, 1 MiB clusters):
after `blkdiscard`, N parallel `sg_write_same --10 --num=8192` commands, each to its own 4 MiB
range.

| N | Unpatched | Patched |
|---|---|---|
| 12 | 0.8 s | |
| 16 | 1.0 s | 0.2 s |
| 24 | **hang** | 0.3 s |
| 32 | | 0.3 s |
| 64 | | 0.6 s |

On already-allocated clusters, unpatched SPDK finished N=32 in 2.0 s, which isolates the
problem to the cluster-allocation path.

While the LUN was hung:
- `bdev_get_iostat`: the lvol, raid and base write counts were frozen, with about 71k of 196k
  child writes completed.
- At the next I/O channel creation SPDK logged `You need to increase bdev_io_pool_size`.

**Reproducer**, run on the initiator (everything on the LUN is destroyed):

```sh
D=/dev/sdX
for N in 16 24 32; do
  blkdiscard "$D"
  for i in $(seq 0 $((N-1))); do
    timeout 60 sg_write_same --10 --lba=$((i*8192)) --num=8192 "$D" &
  done
  fails=0; for j in $(jobs -p); do wait "$j" || fails=$((fails+1)); done
  echo "N=$N failed=$fails"; [ "$fails" -gt 0 ] && break
done
```

**Recovering from a hang:** log the initiator out first. Otherwise it resends the same commands
to the restarted target and wedges it again, which looks like persistent damage but isn't. Then
kill `spdk_tgt`. The volume reads back fine.

**What we did:** patch 0001 ([section 4](#4-the-patches)), commit 559ea38 (2026-11-17).

**Still open upstream:** the bdev-layer behaviour remains. A thread can wait for ever when the
global pool is drained by I/O that depends on that thread. Possible fixes:
- let a waiter on a thread with no outstanding I/O be woken by frees on other threads, or retry
  periodically;
- reserve a small per-thread pool for metadata I/O;
- implement ABORT TASK, or make LUN RESET fail stuck tasks.

### 3.2 P0-6: a failed io_uring setup crashed `spdk_tgt`

**Symptom.** Creating a `bdev_uring` crashed the whole target (exit 139, segmentation fault),
taking every other bdev and export with it. It ran in a rootless Podman container on Fedora with
SELinux enforcing (`container_t`). With `--security-opt label=disable` (`spc_t`) the same command
worked.

```
bdev_uring.c: 837:bdev_uring_group_create_cb: *ERROR*: uring I/O context setup failure
thread.c:2449:spdk_get_io_channel: *ERROR*: could not create io_channel for io_device uring_module (0x79a140): Operation not permitted (rc=-1)
```

**Cause.** `bdev_uring_create_cb()`, the per-bdev channel constructor, used the module's group
channel without checking it:

```c
ch->group_ch = spdk_io_channel_get_ctx(spdk_get_io_channel(&uring_if));
return 0;
```

When `io_uring_queue_init()` fails, `spdk_get_io_channel()` returns NULL. The constructor then
reports success with a pointer just past address 0, and the first use of `group_ch` crashes.

**Proposed fix (never sent).** Check for NULL, log `Could not get the uring group channel` and
return `-ENOMEM`. The bdev layer then fails the channel request, and `bdev_uring_create` returns
an error.

**What we did:** velod probed io_uring before every SSD attach and fell back to AIO
(`--ssd-bdev auto`, the default; `internal/hardware/iouring.go`). Commit 15c252b (2026-11-19).

### 3.3 P0-4: flushes never reached the drives

**Symptom.** SPDK v26.09 passed no FLUSH through lvols, and RAID reported no volatile write cache.
So hosts were told their writes were durable while the drives still held them in cache.

**Measured side effect:** the `dsync` and `fsync` fio variants ran exactly as fast as plain
writes. The client sent no flushes because the volumes advertised no cache.

**What we did** (interim, 2026-11-16 to 2026-11-18):
- detected each drive's write cache;
- added a per-disk policy that turns the cache off and keeps it off;
- let operators declare power-loss protection;
- rated each pool's durability DURABLE / AT_RISK / UNKNOWN.

The real fix (L-1) would have been another patch. On the kernel stack, flushes and FUA pass
through dm and md, so in December 2026 the rating became information (VOLATILE_CACHE) instead of
a warning.

### 3.4 P1-8: a RAID1 missing a member at startup was never served

**Symptom.** A raid bdev with a superblock waits in the configuring state until every member its
superblock records has appeared. So a disk that died while the appliance was off made the whole
mirror unavailable, even though the other copy could serve it. There was no way to start it
degraded.

**What we did:** patch 0002 (`bdev_raid_start_degraded`, the equivalent of `mdadm --run`) and
`POST /pools/{id}/start-degraded`, as an explicit operator decision, never automatic.

### 3.5 P1-15: no consistent group snapshot of volumes in use

**Symptom.** `bdev_lvol_snapshot` is consistent for one lvol only. Snapshots taken by separate
RPCs each capture a different moment. The NVMe-oF subsystem pause and the bdev quiesce functions
that could order them exist in the C API but have no RPC. And pausing through separate RPCs
would leave I/O stalled if the caller died between them.

**What we did:** patch 0003, `bdev_lvol_snapshot_group`. In one call it quiesces every member,
snapshots them all, and resumes, with a 5 s quiesce timeout.

### 3.6 P2-2: no scrub, and no resync after an unclean stop

**Symptom.** A raid bdev's copies are only read when a host reads them, and then only one of
them. A latent sector error on the other member therefore surfaced during a rebuild, when it
turned a degraded array into a lost one. RAID1 also had no resync after an unclean shutdown: the
copies could differ where writes were in flight, and a read then returned either version.

**What we did:** patch 0004, a rate-limited, resumable scrub.
- RAID1: windows are quiesced, read from every member and compared; mismatches and unreadable
  copies are rewritten.
- RAID0: a read scan.

Its first rate limiter overflowed after about 7 GB, because a 64-bit product wrapped (fixed in
8311b3a).

### 3.7 P0-7: one unreadable sector took a mirror offline

**Found** 2026-11-20 with emulated disk errors (QEMU `blkdebug`).

**Symptom.** A read error on the last good copy of a RAID1 failed that member, which took the
whole pool offline. The automatically restarted rebuild then hit the same sector and repeated
it.

**Why it mattered:** a bad sector during a rebuild is common on large drives. Fixing it would
have needed a new patch (0006), and our scrub only lowered the odds.

**On md**, the read fails with EIO and the array stays up. Rewriting the block heals it
(verified in the K-1 spike), and velod reports which volumes lost what.

### 3.8 L-2: no changed-block tracking

**Symptom.** SPDK v26.09 had no RPC reporting which clusters an lvol owns, so CBT returned 501
(R4).

**What we did:** patch 0005, `bdev_lvol_get_fragmap`. It has the same name, parameters and
result as the RPC in Longhorn's SPDK fork (commit `3e764f556`), but reads the blob's cluster
table directly. velod walked SPDK's snapshot chain to answer the Kubernetes SnapshotMetadata
API.

### 3.9 Smaller findings

- **R1. SSD pools went offline after every `spdk_tgt` restart.** SSD bdevs got a random UUID on
  each creation, so the RAID superblocks no longer matched. Fixed with deterministic per-disk bdev
  UUIDs. NVMe namespaces without an NGUID or UUID had the same problem (`generate_uuids=true`).
- **R2. A deleted RAID came back.** Its superblocks re-assembled it. Fixed with
  `bdev_raid_delete` and `clear_sb`.
- **R3 / L-3. No usable parity RAID.** `raid5f` handles full stripes only and can't hold a volume
  store, so RAID5F was refused.
- **Never available on SPDK:**
  - L-4: RAID10;
  - L-7: growing a pool;
  - L-6: a full thin pool gave hosts EIO instead of ENOSPC.
- **Lvstore recovery after an unclean stop took 16 minutes with 64 KiB clusters,** and hosts'
  I/O failed meanwhile. Fixed by moving to 1 MiB clusters, and CSI connecting with
  `--ctrl-loss-tmo=-1`.
- **P0-5. Podman killed SPDK 10 s into every shutdown.** Fixed with `StopTimeout=120`.
- **One process held every export.** Restarting `spdk_tgt` dropped all of them: a 72 s I/O stall
  measured under Kubernetes load.
- **P1-5. Objects SPDK held that velod didn't know about were invisible.** They are now reported,
  never deleted.
- **The pool's metadata copy needed ublk,** plus a helper process and its own crash recovery
  (P0-3).

## 4. The patches

Each patch applied to v26.09 in order, came with unit tests in SPDK's own suite (run in CI as the
"SPDK patch unit tests" job), and failed the image build if it stopped applying. Their commit
messages are complete descriptions; read them with `git show e3a081b:<path>`.

| # | File (under `deploy/containers/spdk-patches/`) | What it adds | Unit tests | Velocor commit |
|---|---|---|---|---|
| 0001 | `0001-scsi-bound-WRITE-SAME-fan-out.patch` | All-zero WRITE SAME without LBDATA/PBDATA becomes one `spdk_bdev_write_zeroes_blocks()`; split commands keep ≤ 16 children in flight; synchronous split/resubmit completions complete the task | `write_same_zero_test`, `write_same_split_cap_test`, `write_same_split_error_test` | 559ea38 |
| 0002 | `0002-raid-start-degraded.patch` | `bdev_raid_start_degraded`: absent members marked MISSING in the superblock, the raid configured with a new sequence number; a returning member is rebuilt, never trusted | `test_raid_start_degraded` | ccbd342 |
| 0003 | `0003-lvol-snapshot-group.patch` | `bdev_lvol_snapshot_group`: quiesce all, snapshot all, unquiesce; timeout unquiesces at once and fails with ETIMEDOUT; a failed snapshot names the ones taken | `ut_lvol_snapshot_group` | 01e8a55 |
| 0004 | `0004-raid-scrub.patch` | `bdev_raid_scrub_start` / `_stop`, reported by `bdev_raid_get_bdevs`; rate limit, resume offset, stops for removal, rebuild and destruct | `test_raid_scrub`, `test_raid_scrub_stops_for_rebuild`, `test_raid_scrub_due_tsc` | 170adab, 8311b3a |
| 0005 | `0005-lvol-get-fragmap.patch` | `bdev_lvol_get_fragmap` (Longhorn-compatible), read from the blob's cluster table without I/O | `ut_lvol_get_fragmap` | 3705715 |

## 5. Performance findings

All on the test appliance: a 4-vCPU KVM VM on a NAS, 10 GbE SAN, one SPDK reactor. The full
tables are in [performance.md](../performance.md).

- **NVMe/TCP reads at queue depth 1 took about 50 ms each (20 IOPS)** until 7ec49c5.
  - SPDK's NVMe/TCP target sends a read's response capsule only after the data send completes.
    With zero-copy sends, that happens only when the host ACKs, and Linux ACKs a lone segment late
    (delayed ACK).
  - Zero-copy off left about 1 ms, which was TCP autocorking holding the small response.
  - With both off: 1,652 IOPS. SPDK's defaults are tuned for a different network.
- **A second reactor never helped** on this VM (`-m 0x3`, tried on emulated SATA and on
  virtio-scsi). Random writes even fell (27.9k to 22.2k IOPS). Likely cause, not verified: each
  polling reactor spins a vCPU at 100% on the same host CPU that serves the virtual disks. One
  core stayed the default (P2-4).
- **With virtio-scsi disks, the single reactor was the limit:** 80–95% busy at depth, with the
  NVMe/TCP poll group and the app thread sharing the core. Deep random reads reached 45.6k IOPS
  and sequential reads 984 MB/s.
- **iSCSI trailed NVMe/TCP by 20–25% at depth.** An iSCSI volume is one connection on one poll
  group.
- **P2-14. SPDK's iSCSI target wrote each 128K request as two 64K disk writes.** On emulated SATA
  that made iSCSI sequential writes about 40% slower than NVMe/TCP's. On virtio-scsi most of the
  gap closed.
- **Polling costs a vCPU when idle,** a quarter of this appliance. The kernel stack idles at a
  few percent.

## 6. Operational lessons

- **Hugepages, vfio and an IOMMU are part of the install.** Fedora leaves the Intel IOMMU off,
  so the OS image's `kargs.d` turned it on. Discovery had to avoid taking drives a running SPDK
  had bound to vfio (found again during K-2).
- **SPDK ships no `rpc.py` in a minimal image.** We used a small Python JSON-RPC client on the
  socket. The most useful calls while something hung were `thread_get_stats`,
  `thread_get_pollers`, `bdev_get_iostat` and `iobuf_get_stats`.
- **A hung target doesn't stop.** Shutdown waits for in-flight I/O, so plan for SIGKILL, and log
  initiators out before restarting it.
- **SELinux and io_uring:** `container_t` may not use io_uring. Either probe and fall back
  (as velod did), or run the container as `spc_t`.
- **Long RPCs need long timeouts.** Lvstore and RAID operations can take minutes. velod gave
  them 30 minutes and detached API changes from the client connection, so a dropped client didn't
  abort them halfway and leave orphans.
- **`perf` in this VM was unsafe** (later, on the kernel stack too): `perf record -a` killed Go
  processes with SIGTRAP. Profile on a lab VM, not the appliance.

## 7. Upstream: what was never sent

Two items were written up for SPDK and never submitted: the WRITE SAME fix (3.1) and the
io_uring channel crash (3.2). After the move, upstreaming became optional goodwill (U-1). If
someone picks it up:

- **Where:** SPDK takes changes through Gerrit at <https://review.spdk.io>, not GitHub pull
  requests. Commits need a DCO sign-off and a `component: description` subject; the Gerrit hook
  adds the `Change-Id`. Run `./scripts/check_format.sh` (astyle, 100 columns) and
  `./test/unit/unittest.sh`. Bugs go to <https://github.com/spdk/spdk/issues>.
- **The WRITE SAME patch** should be split into three changes, each with its own test:
  1. `scsi: complete tasks whose split or resubmission finishes synchronously`;
  2. `scsi: limit outstanding child I/Os of split commands`;
  3. `scsi: issue zero-filled WRITE SAME as WRITE ZEROES`.
- **File the bdev starvation separately** as a GitHub issue, using the evidence in 3.1. Expect
  discussion on the cap value (16), on WRITE SAME(16) with NDOB, and on fixing it in the bdev
  layer instead.
- **The io_uring fix** is the ten-line change in 3.2.
- **Patches 0002–0005** are features. They would need SPDK's maintainers' interest first. Patch
  0005 matches Longhorn's RPC, which may help.

The patches target v26.09, so port them to current master first.
