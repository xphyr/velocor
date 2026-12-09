# Velocor TODO

Open work only, grouped by when it's needed and ordered within each group. Finished items are
archived in [docs/review-history.md](docs/review-history.md) (IDs stay the same; an item that is
partly done keeps its ID here with "(rest)"), how things are tested is in
[docs/testing.md](docs/testing.md), and the direction beyond this list is in
[docs/ROADMAP.md](docs/ROADMAP.md).

An item is done when it's fixed **and** covered by a test; then it moves to the archive with its
commit. Keep entries short: the problem, where it stands, the next step.

---

## Kernel data plane

The data plane is the kernel's (md, LVM thin, nvmet, LIO) since 2026-11-24; SPDK is gone. K-0 to
K-3 and what each found are in [docs/review-history.md](docs/review-history.md), the design in
[docs/design/kernel-dataplane.md](docs/design/kernel-dataplane.md).

- [ ] **K-3 (rest). Performance to look at on real hardware:**
  - iSCSI 4k random read 23.6k IOPS (SPDK 34.3k): LIO runs a connection in one receive thread,
    and the host opens one session. More sessions per volume (P1-13) would spread it.
  - NVMe/TCP 128k sequential read 425-485 MiB/s with CPUs and disks mostly idle (2.7 GB/s locally):
    one TCP flow with an inflated RTT. Re-measure on real NICs before digging further.
  - the gain of `init_on_alloc=0` isn't measured yet.
  - Lab: a multiqueue virtio-net for velocor-1's SAN NIC would make it behave like a real NIC.

## Before the first final release

The first final release waits for these. Hardware validation (below) is part of the gate but
doesn't block the rest.

- [ ] **Hardware validation:** everything under [Waiting on real hardware](#waiting-on-real-hardware).
- [ ] **B16 (rest).** The pre-review `latest` tags on ghcr.io (build 977d4ae, 2026-11-14) stay
  until the first final release replaces them; check they did.

## Next

- [ ] **P1-1 (rest).** Alert delivery to a real email / webhook receiver is untested;
  Slack / PagerDuty-native receivers (webhook covers them through relays).
- [ ] **T-1. Test gaps.** Killing velod in the middle of a multi-step API operation; the CSI driver
  against a real data plane outside a cluster.

## Later

- [ ] **L-7 (later). Reshaping an array or taking one out of a pool.** Adding disks adds an array;
  md can't turn a RAID1 into a RAID10 in place, and an array holding data can't leave its pool
  (`pvmove` first). Only if asked for.
- [ ] **P1-6 (feature). High availability.** Two appliances, ANA paths; after the release.
- [ ] **L-5. Delta OS upgrades.** Each `bootc upgrade` pulls most of the image (rolling base).
  Evaluate ostree static deltas, rechunking, zstd:chunked and OCI layer deltas; measure between
  two real builds; signing and a full-pull fallback.
- [ ] **L-2 (rest).** Retest CBT with a backup tool that uses the Kubernetes SnapshotMetadata API
  once one does (Kasten 9.0 doesn't; Velero, ...).
- [ ] **B24 (rest).** Move to Fedora 46 once it's released (not on request before); compare
  against the Fedora 45 baseline in [docs/performance.md](docs/performance.md).
- [ ] **T-2. Secure Boot** of the appliance image (BIOS and UEFI without it are tested).

## Waiting on real hardware

Blocked until suitable hardware is available; each entry is a ready test plan. The lab VM
covers the software paths (see [docs/testing.md](docs/testing.md)).

- [ ] **P0-1 (rest). Disk replacement on real drives.** Needs hot-swap bays. Pull a SATA/SAS SSD
  and an NVMe drive (surprise removal) under writes: pool DEGRADED, no host errors, replace,
  rebuild, reboot with the new member, the old drive stays detached.
- [ ] **P0-1 (rest). Consumer NVMe without NGUID/UUID.** Needs such a drive. Pool survives
  reboots.
- [ ] **P0-4 (rest). Power-pull test.** Needs a drive without power-loss protection and a way to
  cut power. Write with fsync under load, cut power, verify every acknowledged write, with the
  write-cache policy on and off.
- [ ] **P2-2 (rest). A drive that really fails.** Needs a drive with bad sectors. Scrub and
  rebuild against real read errors (the emulated test is done: docs/testing.md).
- [ ] **L-3 (rest). RAID5's parity log on real drives.** On the lab VM it cut 1 MiB writes from
  413 to 23–58 MB/s (docs/performance.md): measure on drives with and without power-loss
  protection; if the cost stays, offer RAID5 without the log (bitmap, a dirty degraded start
  needs force as for RAID6) or a journal device.
- [ ] **C5/C6 (rest). NVMe native multipath on hardware.** The boot-disk guard and CSI device
  resolution with multipathed NVMe devices.

## Parked

Decided not to do for now; kept with the reason.

- [ ] **P2-5. Slow test suites.** Auth / server tests take ~50–100 s under `-race` because every
  login runs 600k PBKDF2 iterations; a test-only override would fix it.
