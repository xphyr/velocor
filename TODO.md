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

- [ ] **L-7 (rest). Pools can't take more disks.** A RAID1 grows onto larger replacement disks
  (L-7 (b), done); adding disks isn't possible: a second array as another PV of the group, or a
  reshape (RAID1 to RAID10).
- [ ] **P1-13 (rest). Multipath.** iSCSI uses dm-multipath when the node runs multipathd (lab
  and NVW tested; MachineConfigs in deploy/openshift/multipath): test on snoarm (arm64). A path
  that was down when a volume was attached isn't added when it comes back (both protocols), only
  at the next attach.
- [ ] **E-1. Removing a portal from an export keeps its sessions.** PATCH portal_ids stops new
  logins on the portal, but hosts already logged in through it stay connected (seen on NVW
  2026-12-07): close them, or say that they stay.
- [ ] **P1-14 (rest). NVMe drives moved to another PCIe slot** aren't relinked (their ID is the PCI
  address); relinking should also raise an event, not just a log line.
- [ ] **P2-10 (rest). Recovery after an unclean stop** on the kernel stack: measure (md resyncs dirty
  regions by its bitmap). iSCSI hosts give up after `replacement_timeout` (120 s) where NVMe/TCP
  hosts wait, so raise it from the CSI node.
- [ ] **P1-4 (rest).** A `deletionProtection` StorageClass parameter (clones from snapshots take
  another API path, so both need it); a retention period for snapshots without clones.
- [ ] **P1-3 (rest).** A pending network change is forgotten if velod restarts during its window
  (NetworkManager still rolls it back, but it can't be confirmed any more).
- [ ] **P1-7 (rest).** Exports aren't stopped before a reboot.
- [ ] **P1-1 (rest).** Alert delivery to a real email / webhook receiver is untested;
  Slack / PagerDuty-native receivers (webhook covers them through relays).
- [ ] **A-1. API audit log.** Who changed what and when (logins, creates, deletes, access and
  network changes), kept on the appliance and visible to administrators; listed as hardening
  in [docs/ROADMAP.md](docs/ROADMAP.md) and never done.
- [ ] **T-1. Test gaps.** Killing velod in the middle of a multi-step API operation; the CSI driver
  against a real data plane outside a cluster.

## Later

- [ ] **L-3. Parity RAID (RAID5/6).** md has both; needs a decision on the write hole (journal or
  PPL), then power-loss and rebuild tests.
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
- [ ] **C5/C6 (rest). NVMe native multipath on hardware.** The boot-disk guard and CSI device
  resolution with multipathed NVMe devices.

## Parked

Decided not to do for now; kept with the reason.

- [ ] **P2-5. Slow test suites.** Auth / server tests take ~50–100 s under `-race` because every
  login runs 600k PBKDF2 iterations; a test-only override would fix it.
