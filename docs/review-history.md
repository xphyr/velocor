# Review history

Finished work from the code reviews of 2026-11-15 and 2026-11-16 and what followed, archived out
of [TODO.md](../TODO.md) on 2026-11-20. Item IDs are stable: code comments cite them
("docs/review-history.md P1-14"), and anything still open about an item is in TODO.md under the
same ID. Each entry says what was wrong, what changed and how it was checked; the commits have
the details. "Lab" means the test appliance (a KVM VM), the QEMU lab VM used for disk tests, or
the two OpenShift test clusters (x86 and Arm).

Design notes: [P0-1](design/p0-1-disk-replacement.md), [P0-2](design/p0-2-capacity.md),
[P0-3](design/p0-3-metadata-recovery.md). What we learned about SPDK, our patches and the
unsent upstream write-ups: [archive/spdk.md](archive/spdk.md).
How things are tested: [testing.md](testing.md).

## Data loss (P0)

- **P0-1. Disks could never be replaced.** A mirror that lost a disk stayed degraded until the
  next failure destroyed it. Now: pool members with slot states (ACTIVE / REBUILDING / FAILED /
  MISSING) and rebuild progress, `POST /pools/{id}/replace` (claims and wipes a new disk;
  `allow_degraded` for proactive replacement), rebuild speed setting, release of detached disks,
  CLI and UI. A disk that left its pool is never re-attached on its own (SPDK would re-add it and
  trust stale data). Found on the way: a degraded mirror showed ONLINE; NVMe drives weren't
  re-bound after a reboot; NVMe namespaces without NGUID/UUID got a new bdev UUID at every start
  (`generate_uuids=true`); Fedora leaves the Intel IOMMU off (kargs.d now turns it on).
  Real-SPDK tests `TestReplaceFailedMemberAndRebuild`, `TestMissingAtBootStartDegradedAndReplace`,
  `TestInterruptedRebuildRestarts`; lab on SATA, virtio-SCSI and NVMe (vfio) members: hot-unplug
  under writes, replace, rebuild, reboot. Commits ccbd342, 3aaccf9, 7309a18, fe45c4d (2026-11-17).
  Open: real-hardware hot-swap (TODO.md, waiting on hardware).
- **P1-8. A RAID1 missing a member at startup wasn't served.** SPDK keeps such an array
  configuring. SPDK patch 0002 (`bdev_raid_start_degraded`) and `POST /pools/{id}/start-degraded`
  (confirmed by pool name) start it degraded on an operator's decision. Done with P0-1.
- **P0-2. Thin pools could be overcommitted without limit.** A full pool failed writes in every
  thin volume at once. Now: per-pool space policy (max overcommit 1.0, 5% reserve, warning 80%,
  critical 90%), admission control on every growth path (create, clone, expand, snapshot, group
  snapshot) with per-object reservations, space states OK / WARNING / CRITICAL / FULL separate
  from RAID health, allocated bytes per volume and snapshot, metrics, CSI pool choice by
  available bytes (507 -> RESOURCE_EXHAUSTED). `TestPoolSpaceLifecycle`; lab fill to FULL and
  recovery. b083815 (2026-11-17). Open: L-6 (ENOSPC instead of EIO).
- **P0-3. The metadata database was a single point of failure.** Now: an A/B-slot manifest of
  each pool's configuration on the pool itself (8 MiB `velocor-meta` lvol written through ublk
  by a helper process; no accounts or secrets), local database backups (hourly x24, daily x7,
  before upgrade and restore) with download and restore, and pool import from the manifest or,
  failing that, from SPDK's own objects (`GET|POST /pool-imports`). Lab: database deleted and
  everything imported back with data intact; disks moved to a fresh install. 87c2c85, 497a397,
  085d5ed (2026-11-17).
- **P0-4 (interim). Hosts are told writes are durable while drives cache them.** SPDK v26.09
  passes no FLUSH through lvols and RAID reports no write cache. Decision 2026-11-16: no SPDK
  patch yet (that is L-1); instead each disk's volatile write cache is detected (kernel, or NVMe
  Identify/Get Features through SPDK), operators can declare power-loss protection, and a
  per-disk policy switches the cache off (SCSI mode select; NVMe Set Features, saved when
  supported) and keeps it off. Disks and pools carry `durability` (DURABLE / AT_RISK / UNKNOWN;
  AT_RISK is VOLATILE_CACHE and information since flushes reach the drives, see K-4);
  a drive refusing the change is recorded once, not retried every pass. 2b564cb (2026-11-16),
  d9cdd95, dfa39a5, 6ef4016, 981f6b3 (2026-11-18). Open: power-pull test (waiting on hardware),
  L-1.
- **P0-5. SPDK was killed 10 s into every shutdown** (podman's default): `StopTimeout=120`.
- **P0-6. A failed io_uring setup crashed `spdk_tgt`.** Cause: SELinux (`container_t` may not use
  io_uring) plus a missing NULL check in SPDK's uring module
  ([archive](archive/spdk.md#32-p0-6-a-failed-io_uring-setup-crashed-spdk_tgt)). `--ssd-bdev auto` (default) probes before
  every SSD attach and falls back to AIO when unsure. 15c252b (2026-11-19). Not sent upstream.

## Outages, lock-outs, things operators couldn't see (P1)

- **P1-1. Nothing alerted anyone.** Health metrics for disks, pools, volumes, exports, SMART,
  rebuilds, durability, metadata copies, backups, data plane and reconciler; Prometheus rules
  with promtool tests ([monitoring.md](monitoring.md)); an optional built-in Prometheus and
  Alertmanager (off by default, loopback only, off SPDK's cores); receivers (email, webhook,
  heartbeat), per-rule settings, silences, Alerts page and history graphs. 653167e, 7ffea94,
  86258fe, 99eece0 (2026-11-19). Open: delivery to a real receiver untested (TODO.md).
- **P1-2. A failed resume after a group snapshot left I/O paused.** Superseded by P1-15 (no
  pause/resume any more).
- **P1-3. Network changes could lock the appliance out.** Changes apply under a NetworkManager
  checkpoint and roll back unless confirmed within 120 s (NetworkManager restores it even if
  velod is gone); interfaces carrying portals need `force`. Lab: wrong address rolled back by
  itself. 5a3608e (2026-11-19).
- **P1-4. Deletion was immediate and irreversible.** Deleted volumes are kept (default 24 h,
  restorable, purged by the reconciler) and per-volume deletion protection refuses deletes.
  Snapshots with clones are hidden at once and deleted when nothing depends on them. 15c252b
  (2026-11-19).
- **P1-5. Orphaned SPDK objects were invisible.** The reconciler reports lvstores, lvols, RAIDs,
  bdevs, subsystems and targets the store doesn't know (status, System page, metric), never
  deleting them. 15c252b (2026-11-19).
- **P1-7. OS lifecycle.** Upgrades are background jobs with live output; velod records what it
  staged and warns after a reboot that booted something else; reboot names connected hosts and
  needs `force`; image references are validated. Also fixed: upgrades silently failed on UEFI
  appliances (systemd's gpt-auto automount shadowed `/boot`; `systemd.gpt_auto=0`). 0992bd0
  (2026-11-16), d9b5c6b (2026-11-19).
- **P1-9. The CSI driver advertised CBT that couldn't work.** Removed 2026-11-16 (353aa94);
  CBT came back properly with L-2.
- **P1-10. iSCSI WRITE SAME on freshly discarded thin space deadlocked SPDK.** SPDK ran each
  WRITE SAME as one bdev write per block; the flood emptied the bdev_io pool and starved the
  blobstore metadata thread's cluster allocations. SPDK patch 0001 bounds the fan-out (all-zero
  WRITE SAME becomes one write-zeroes). Lab: `mkfs.ext4` over existing data in under a second.
  559ea38 (2026-11-17); [archive](archive/spdk.md#31-p1-10-iscsi-write-same-deadlocked-the-target-on-thin-volumes). Not sent upstream.
- **P1-11. One stuck volume blocked a whole CSI node.** Per-volume locks; block devices flushed
  before disconnect; detach failures returned. fbf9748 (2026-11-16).
- **P1-12. KubeVirt live migration.** Raw block volumes can be ReadWriteMany (one shared export,
  nodes added and removed live). Lab: a VM migrated three times under writes, no errors.
  064d85e (2026-11-16).
- **P1-13. The CSI driver picked a volume's portal by chance.** StorageClass parameter `portals`
  and chart `defaultPortals`; several portals and no choice is refused; exports get every listed
  portal; NVMe/TCP nodes connect every path (native multipath). 7c26f5c, 4a38ddd (2026-11-19).
- **P1-13 (iSCSI). iSCSI used one portal.** With multipathd on the node, the node plugin logs
  in to every portal at once (30 s for the rest once one path is up) and stages the multipath
  map; with one path, the map only if multipath takes the disk. Unstage removes the map before
  logging out; a resize resizes it. Without multipathd, one session as before. Found in the lab:
  open-iscsi fails discoveries run at once (now one at a time per node, bounded at 20 s, after a
  3 s connection probe, so a dead portal doesn't hold the others up), and the host's multipath
  must run in the host's IPC namespace (`multipath -f` hung on device-mapper's udev semaphore).
  Lab (k3s node VM, two SAN links): failover both ways under writes (iSCSI 15-16 s stall,
  NVMe/TCP up to 8 s, no errors), a 3-minute outage with `no_path_retry queue` (without it the
  filesystem went read-only after about a minute), online resize, raw block, four volumes at
  once, a node restart with one path down, a node without multipathd. On NVW (OpenShift 4.22,
  MachineConfig from deploy/openshift/multipath): two sessions (SAN and management portal) in
  one map, the active path cut under writes (16 s stall, no errors), a volume moved across
  nodes by the MachineConfig drains. RHEL 9's multipath (0.8.7) has no built-in ALUA grouping
  for LIO block LUNs and put the second path on standby: multipath.conf sets it. On snoarm
  (single-node OpenShift 5.0, arm64): a volume in use during the MachineConfig reboot came back
  with both paths in one active group, and the same path cut gave a 16 s stall and no errors.
- **P1-13 (paths). A path down at attach stayed out until the next attach.** The node plugin now
  looks at its staged volumes every minute (their stage metadata under the kubelet's directory)
  and connects the portals a volume has no path through, under the volume's lock, after a 3 s
  probe: iSCSI volumes on a multipath map, NVMe/TCP with native multipath. An iSCSI volume with
  several portals goes on a multipath map even when one path answered (`multipath <disk>`;
  multipathd's `find_multipaths` leaves a lone disk alone, and a disk in use can't be put under
  a map later). Lab (dev-8b28391): staged with link B down (iSCSI on a one-path map, NVMe/TCP on
  one controller), both paths added 35 s after link B came back, then link A cut under writes:
  iSCSI 15 s and NVMe/TCP 9 s stall, no errors. 8b28391.
- **P1-14. A pool whose disks came back under new IDs stayed UNAVAILABLE.** The reconciler and
  pool import match members by the RAID superblocks on the disks (only when certain; a stripe is
  never guessed) and relink them, keeping their bdev UUIDs. Lab: three pools came back on their
  own after their disks moved from emulated SATA to virtio-SCSI. a548637 (2026-11-18).
  Open: NVMe drives moved to another PCIe slot (TODO.md).
- **P1-15. Group snapshots of volumes in use failed** (velod called an RPC SPDK doesn't have).
  SPDK patch 0003 `bdev_lvol_snapshot_group` quiesces every member bdev, snapshots all, resumes,
  in one call (5 s timeout -> 503 / CSI Unavailable). Lab: dependent writes over NVMe/TCP and
  iSCSI, group snapshots through the API and Kubernetes VolumeGroupSnapshots, all consistent.
  1b4513e, 01e8a55 (2026-11-19).

## Hardening (P2)

- **A-1. API audit log.** Nothing recorded who changed what. velod now keeps an audit log in its
  own file (`audit.db`, beside the database, so a database restore doesn't roll it back and
  backups don't carry it): every API request that changes something, every sign-in attempt
  (including failed ones) and every database download, with the caller (user or
  `token:<name>`), role, client address, route, request body with secrets replaced, status,
  result (ok, denied, failed), error and the ID of the object created. Reads aren't recorded, nor
  requests without valid credentials (sign-ins excepted). Kept a year, at most 100 000 entries.
  `GET /api/v1/audit` (admins; filters by time, actor, result, text), veloctl `audit`, the
  Audit page in the UI; each entry is also logged. `TestAuditLogRecordsChangesAndSignIns`, the
  `internal/audit` tests. Lab (disk-test VM, dev-99ec00b): the log recorded the session's
  changes, reboots and sign-ins with their bodies and results, and kept every entry through a
  database restore (the restore itself recorded). Actions of the routes that take a verb after
  the ID now read `POST /api/v1/disks/{id}:claim` rather than the bare prefix.
- **V-1. Stale member states of a pool whose array was gone.** With none of its disks there the
  data plane lists no array, and the members kept the states last read from it (ACTIVE) beside an
  UNAVAILABLE pool. Slots whose disk is absent now read MISSING; they come back with the disks.
  `TestArrayGoneMembersMissing`.
- **P2-13. virtio-blk disks were invisible.** Discovery dropped `vdX` devices (rotational, no
  model). A disk on the `virtio_blk` driver is now an SSD candidate (model "VirtIO block
  device"); an SSD with neither a serial number nor a WWN is listed but can't be claimed, saying
  why (its ID would be its kernel name, which another disk can get after a restart; veloctl
  lists such disks under the table). Discovery test with both kinds.
- **P2-1. Hosts were trusted by name alone, under names made up by the driver.** Optional
  authentication per initiator group: iSCSI CHAP and mutual CHAP, NVMe/TCP DH-HMAC-CHAP (one-way
  or bidirectional); API, UI, CLI; the CSI chart's `chap.enabled` sets it on the nodes' groups.
  a7dbfed (#59). CSI nodes now connect under their hosts' own names (hostnqn, hostid, initiator
  name; chart `node.identity: host`, the default), reported through a ConfigMap per node and
  registered by the controller; nodes with exports keep their names until they detach; names
  two nodes share fall back to derived ones with a warning event; `PATCH /api/v1/hosts/{id}`
  ([design](design/p2-1-host-identities.md)). 25bbdbc to 96ac497 (2026-12-03). Lab, both
  clusters: CHAP one-way and mutual, DH-HMAC-CHAP on RHCOS x86 and arm64, an appliance reboot
  with authenticated sessions; an upgrade with volumes attached, drains, a forged duplicate, an
  appliance reboot with 9 volumes under real names; UI dialogs clicked through. Found: `helm
  --reuse-values` left `node.identity` unset; a dedicated iface with the host's own IQN would
  make other iSCSI users log in twice (the host's `default` iface is used instead); events on a
  Node must be in `default`. Leftover `velocor-<hash>` ifaces are documented in the README, not
  removed.
- **P2-2. No background scrub.** SPDK patch 0004 adds a RAID scrub: RAID1 windows are quiesced,
  read from every member and compared; unreadable copies are rewritten, mismatching copies made
  equal (SPDK has no resync after an unclean stop), a failed rewrite fails the member; RAID0 gets
  a read scan; rate-limited, resumable at an offset, stops for member removal, rebuilds and
  destruct. velod schedules it (default monthly, 01:00-06:00, 200 MB/s, one pool at a time),
  pauses at the window's end and resumes; API, UI, CLI, metrics and four alerts.
  `TestScrubRepairsDifferingMirrorCopies`; lab: all pools scrubbed under checksummed writes,
  window pause and exact resume; a rate-limit overflow after ~7 GB found and fixed; host I/O cost
  at 200 MB/s about 16% ([performance.md](performance.md)). 170adab, 8311b3a (2026-11-20).
  On md (2026-12-03, lab VM with QEMU `blkdebug`): a sector one member can't read is rewritten
  from the other copy, in a check too, and counted as a mismatch; a sector that can't be written
  either lands in the member's bad-block log, the member stays (pool DEGRADED, replace the disk).
  Found: velod reported such a failed repair write as nothing (`write_errors` 0 on md); a scrub
  now counts what md's bad-block logs gain while it runs (`TestScrubFindings`), checked on the
  VM. Metric, alert and UI texts no longer say the member is failed out. A member md flags
  after a failed write (`write_error`) shows `needs_replacement` (API, UI, CLI, a metric and a
  pool note) while staying ACTIVE; md forgets the flag at a restart, velod keeps it until another
  disk takes the slot or an admin clears it (`clear-replacement`, which clears md's too). Open: a real failing drive (TODO.md).
- **P2-6. No health endpoint.** `/healthz`, `/readyz` (no auth, no detail), quadlet health
  check. d9b5c6b (2026-11-19).
- **P2-7. The CSI driver logged nothing per request.** One line per changing call. d9b5c6b.
- **P2-8. CSI sidecars pinned by tag.** All pinned by digest at versions tested on both
  clusters; `check-pins` compares chart and static manifest. bf1ca8e (2026-11-19).
- **P2-9. CDI StorageProfile.** The chart's hook sets RWX block, csi-clone and snapshot golden
  images for Velocor classes. 064d85e (2026-11-16).
- **P2-11. velod said ONLINE before a restarted data plane was restored.** Status is RECONCILING
  until a pass covers the running `spdk_tgt` (PID and start time). 3816826 (2026-11-19).
- **P2-12. An export on a portal whose address was gone retried forever.** Portals whose
  address isn't on the appliance are skipped (export DEGRADED with a clear message). 91f9415
  (2026-11-18).
- **P2-15. iSCSI sessions could outlive their volumes on a node.** Logout by session ID for every
  session of the target; unstage fails while one remains. 867ddaa (2026-11-19).
- **Deleting a pool left a failed member's disk bound to it** (found with emulated disk errors,
  2026-11-20): a FAILED or MISSING member's disk is in neither `DiskIDs` nor `DetachedDiskIDs`,
  so `DeletePool` skipped it and the disk could never be released or claimed again. It now frees
  every disk naming the pool. `TestDeletePoolReleasesFailedAndMissingMembers`.
- **A paused scrub resumed on a degraded pool** (same lab run): when a scrub's failed repair
  write failed a member, the next scrub tick still saw the pool ONLINE (the reconciler records
  member changes a pass later) and resumed it as a single-copy scan that then counted as a
  complete scrub. Eligibility now also checks SPDK's operational member count;
  `TestScrubManualInterruptionsAndStop` ticks before the reconciler runs.
- **Data-plane restarts failed I/O on hosts** (2026-11-16): 64 KiB clusters meant 16 minutes of
  lvstore recovery. Default cluster size 1 MiB; CSI connects with `--ctrl-loss-tmo=-1`. 194b99c.
  Open: iSCSI `replacement_timeout` (done, below), a "recovering" state (TODO.md P2-10).
- **P2-10 (iSCSI). iSCSI hosts failed I/O after 120 s without a session** where NVMe/TCP hosts
  wait. The CSI node sets `replacement_timeout` -1 (queue until the session is back) in the node
  record before logging in; multipathd still lowers it to 5 s on the paths it manages, where the
  map queues. Lab: a single session (no multipathd) through a 150 s outage under writes stalled
  162 s, no errors. 8b28391.
- **P1-7 (rest). Exports weren't stopped before a reboot.** The kernel's targets served until the
  kernel restarted, so host writes reached the arrays after md had marked them clean for the
  reboot (on the lab VM one came back "not clean" and resynced after a planned reboot) and while
  the disks were being shut down. `velocor-exports-stop.service` now ends every connection at
  shutdown once velod has stopped: it unlinks the NVMe/TCP subsystems from their ports and
  disables the iSCSI target portal groups. Lab (P0-1 VM and the multipath node, writes on an
  SSD and an NVMe pool over iSCSI and NVMe/TCP): three planned reboots; the exports ended within
  70 ms of velod stopping, the hosts saw it at once, the arrays came back clean each time, no
  errors; the hosts' stall was 18-22 s (13-18 s without the unit). cf900fb.
- **P2-10 (rest). Recovery after an unclean stop**, measured on the kernel data plane (lab as
  above): a hard reset under writes stalled the hosts 16-17 s with no errors; velod started 3 s
  after the kernel, and the arrays that were being written resynced only their dirty bitmap
  regions, in about 1 s each. A resync was invisible: the data plane now reports it
  (Array.Resync) and the pool's status message says so with its progress (the pool stays
  ONLINE); scrubs wait and growing is refused meanwhile. Checked with the resync slowed to
  1 MB/s: message shown and cleared after, a scrub refused, no host errors. cf900fb.
- **P1-3 (rest). A pending network change was forgotten when velod restarted** during its
  confirmation window: NetworkManager still rolled it back, but nobody could confirm it any
  more. The pending change is now kept in the database; at start velod takes it up again while
  NetworkManager still holds its checkpoint (same boot), else records it EXPIRED with the
  reason. Lab (P0-1 VM, MTU change on a SAN interface): before, after a velod restart nothing
  was pending while NetworkManager's checkpoint was; now a change was confirmed after a restart
  (and saved), an unconfirmed one expired at its deadline, and one left pending over a reboot
  showed as expired ("the appliance restarted"). c3591e7.
- **P1-4 (rest). Deletion protection for CSI volumes, and deleted snapshots kept.** The
  StorageClass parameter `deletionProtection` creates volumes with deletion protection, and
  clones of snapshots and of volumes too (the clone API takes `deletion_protection`). Deleted
  snapshots can be kept for a retention period (`/system/snapshot-retention`, default 0:
  backup tools delete snapshots routinely and kept ones hold space): hidden, restorable
  (`/deleted-snapshots`), purged by the reconciler when it ends and no clone depends on them.
  The CSI driver's clone-step snapshots skip it (`?retain=false`). veloctl and UI for both.
  Lab (multipath node's k3s with the upstream snapshot controller, P0-1 VM): a protected class's
  volume and both kinds of clone came out protected; deleting a PVC left its PV Released with
  the protection message until protection was turned off, then the retry deleted it; with 1 h
  retention two deleted VolumeSnapshots were kept, one restored and cloned, then purged early;
  the clone-step snapshot was kept only for its deleted clone. c3591e7.
- **P1-14 (rest). NVMe drives moved to another PCIe slot weren't relinked** (their ID is the
  slot's address), and a relink was only a log line. NVMe members are now relinked like SSDs,
  also when another drive sits in the old slot (its ID then names a drive that isn't a member).
  A relink is recorded on the pool (`last_move`, shown on its page), exported as
  `velocor_pool_member_moved_timestamp_seconds` and raises `VelocorPoolMemberMoved` for a day.
  Lab (P0-1 VM, NVMe drives on PCIe root ports): an nvmepool member moved to another root port
  came back ONLINE by itself within a second of velod starting, the alert fired; moved back with
  an unused drive put into the slot it left, it was relinked again and that drive stayed free.
  c3591e7.
- **iSCSI node records of other hosts' volumes piled up on the nodes** (found 2026-12-07). A
  SendTargets discovery lists every target the portal offers and makes a node record of each;
  the node never logged in to them, so nothing deleted them (NVW's nodes held 17-28 such targets,
  snoarm 51). A discovery now deletes the records it made for other targets (not ones there
  before, under the node's discovery lock), and the node plugin deletes Velocor CSI records
  without a session when it starts. On both clusters: the startup removed all of them, other
  drivers' records stayed; with both clusters' volumes staged at once each node held only its
  own target's record, and none after the unstage. 6e0c4d3.
- **E-1. Taking a portal away from an export kept its sessions** (seen on NVW 2026-12-07). LIO
  stops new logins on a removed network portal but keeps the sessions, and configfs doesn't
  say which session came through which portal: the target's portal group is now disabled and
  enabled again when a portal is removed, which ends all its sessions; hosts log in again
  through the portals left. nvmet already ends the controllers on a port it's unlinked from.
  Kernel test `TestRemovedPortalEndsSessions` (fails without the fix). Lab: portal B taken away
  from an iSCSI and an NVMe/TCP export under writes: both paths through B ended, no stall over
  1 s, no errors; put back, both paths returned by themselves. e374355.
- **Slow operations were aborted halfway and left orphans.** Long SPDK calls get a 30 min
  timeout, API changes are detached from the client connection, pool rollback deletes the
  lvstore first. 033321d (2026-11-16).
- **The initial admin password file stayed on disk** after the password changed: deleted once it
  no longer matches. 981f6b3 (2026-11-18).

## Changed-block tracking (L-2)

- **L-2. CBT for incremental backups.** SPDK patch 0005 `bdev_lvol_get_fragmap` (Longhorn's RPC,
  same name and result, reading the blob's cluster table); velod walks SPDK's own snapshot chain
  (which fixed a clone's snapshot missing its origin's data and failures after deleting a middle
  snapshot); CSI SnapshotMetadata service behind `--snapshot-metadata`, chart option
  `snapshotMetadata.enabled` with the `external-snapshot-metadata` sidecar; veloctl and UI views.
  Lab on both clusters with upstream's verifier: block lists exact, reconstructed volumes
  identical. The chart's `--reuse-values` upgrade bug found there was fixed (11a14b2). 3705715
  (2026-11-20). Open: a backup tool that uses the API (TODO.md).

## Pool growth (L-7)

- **L-7 (b). A RAID1 grows onto larger disks.** Once each disk was replaced by a larger one, md's
  own sizes of the members cover the new disks but the array keeps the old size. The data plane
  reports the room (`growable_bytes` on the pool, from 1 GiB, so a replacement a few MiB larger
  offers nothing); `POST /api/v1/pools/{id}/grow` (veloctl `pool grow`, Grow in the UI) runs
  `mdadm --grow --size=max`, `pvresize`, and extends the thin pool's metadata and data to the
  share of the group a new pool would get, online; a retry finishes the thin pool if that step
  failed. RAID1 only; adding disks is L-7 (rest). `TestPoolGrowsOntoLargerDisks` (root, loop
  devices), `TestGrowPool`.
- **L-7 (rest). Adding disks to a pool.** `POST /api/v1/pools/{id}/arrays {disk_ids}` (veloctl
  `pool add-disks`, Add disks in the UI) builds another array of the pool's RAID level from the
  disks, adds it to the pool's volume group and grows the thin pool onto it, online; a failed
  step is undone. A pool is a list of arrays (`array_name` plus `more_arrays`; each member says
  its `array`; slots run across the pool), so a pool of RAID1 arrays stripes its new space over
  mirrors as a RAID10 does, and parity levels (L-3) will fit the same way. The pool needs every
  array: with one missing its volume group isn't activated and the pool waits UNAVAILABLE.
  Everything else works per array: health, replace and rebuild (into the failed disk's own
  array), start-degraded, grow, bad-block mapping to volumes (extents on the array's PV only),
  scrub (one run checks the arrays in turn), delete, metadata copies and import (all arrays
  found by pool ID). Refused while an array is degraded or rebuilding. Arrays can't be removed;
  in-place reshape isn't offered. Server tests (`TestAddArrayToPool`, `TestPoolWithAnArrayMissing`,
  `TestScrubGoesThroughEveryArray`, `TestImportPoolOfTwoArrays`), store tests, and the root test
  `TestPoolOfTwoArrays` (data beyond the first array's size; with the second array's disks gone the
  pool stays down, then comes back with them). That test found Settle failing on the volumes of a
  group still waiting for an array; fixed. Lab (disk-test VM, dev-99ec00b): two SATA disks added
  to a mirror of two SSDs, online; 9 GiB written to an 11 GiB volume (more than the first mirror
  holds; LVM placed 6.4 GiB on the new array) and read back intact after a reboot; a scrub checked
  both arrays in turn; booted without the new array's disks the pool waited UNAVAILABLE (its
  volume group inactive, the other pools ONLINE) and came back ONLINE with the data when they
  returned. The run also found a pool's `allocated_bytes` stale after a volume was purged (any
  pool): the API's space refresh wrote the free space but not the allocated, and the reconciler
  then saw nothing to change. Both now keep the three consistent (`TestAllocatedFollowsPurge`).

## Parity RAID (L-3)

- **L-3. RAID5 and RAID6 pools.** RAID5 (3+ disks) is created with md's partial parity log
  (`--consistency-policy=ppl`), RAID6 (4+) with the write-intent bitmap; md has no PPL for RAID6
  and the two exclude each other. The write hole (a power loss while a disk is missing leaves a
  stripe's parity out of step with its data, and md computes wrong data for the missing disk
  from it) is closed for RAID5: md replays the log and starts the array. md refuses to start a
  RAID6 that is dirty and degraded; the pool waits UNAVAILABLE, and `start-degraded` (and an
  import with `allow_degraded`) takes `force`, refused with an explanation without it
  (`dataplane.ErrDirtyDegraded`). Decided with the user: PPL on RAID5, bitmap on RAID6, a journal
  device maybe later. Also: replace refuses a working disk when the array would lose more than
  its parity; a parity array past that is FAULTED (md keeps it assembled, sometimes still
  "active"); bad blocks are mapped to lost data through the left-symmetric layout (a stripe
  loses its data chunks where more members than its parity are bad or out of sync); scrub
  progress counts member sectors as for RAID1; RAID5/6 grow onto larger disks; RAID50/60 come
  from added arrays (L-7); the UI offers RAID10/5/6 and shows Replace on every redundant level
  (RAID10 pools had none). Tests: `TestRaid5Pool`, `TestParityStartAfterPowerLoss`,
  `TestRaid6GrowAndAddArray`, the parity cases of `TestUnreadableRanges` and `TestGrowable`, and
  the root test `TestParityArrays` (a disk lost and rebuilt, every disk replaced by a larger one
  and the array grown, a power loss with a disk missing taken from the members' files while the
  array was dirty, and for RAID5 reads failing exactly where a bad block meets the missing
  disk). That test found md deadlocking when the parity log is turned back on while md syncs
  the room a grow added (kernel 7.2: the sync waits forever for stripes; 747 active of a
  256-stripe cache): the log now stays off until the array is idle with nothing left to sync,
  and Settle turns it back on (also for a RAID5 that came without it).
  Lab (disk-test VM, dev-12c4309): a power cut (QEMU killed) under 16 threads of 4 KiB
  `O_DSYNC` random writes, then a boot with one disk left out. RAID6 of four: UNAVAILABLE,
  start-degraded refused without force and started with it; RAID5 of three: started degraded
  without force (md: "starting dirty degraded array with PPL"). Every block of both 6 GiB volumes
  verified against the last acknowledged write (35,484 and 22,240 blocks written): nothing stale
  or corrupt. The returning disk was rebuilt (70 s, 8 GiB) and a scrub found no mismatch. The
  parity log's cost, same RAID5, same volume: 1 MiB direct writes 413 MB/s without it against
  23–58 MB/s with it, 4 KiB sync random writes 1,441/s against about 950/s; md flushes the
  members around each log write, which these qcow2-backed disks make expensive (see
  performance.md). The run also found claiming a disk recorded at an earlier boot but not
  attached now failing with a nonsense path (and passing with force): now refused as not
  attached.

## Delta OS upgrades (L-5)

- **L-5. An upgrade downloads what changed, not the embedded images again.** bootc fetches only
  the layers of the new OS image it doesn't have. Each build changed one 227 MB layer holding all
  three embedded image archives (velod, Prometheus, Alertmanager) although only about 8 MB of
  velod was new, so an upgrade on the same Fedora base downloaded 257 MB of 1.35 GB (measured
  between dev-99ec00b and dev-12c4309). Each image is now an OCI layout in a layer of its own
  (`velocor-embed-image`), velod's Fedora base layer in another, with every time set to the
  epoch and scratch space on tmpfs, so a layer whose contents didn't change is byte-identical;
  the preload service loads a layout with skopeo, which keeps the digest the quadlets pin.
  Measured locally, same base, two velod builds: 257 MB of new layers before, 38 MB after (the
  `dnf install` layer, 27 MB, which records install times and so changes every build; veloctl
  3 MB; velod 8 MB). A new Fedora base adds whatever Fedora changed (its image comes in about 65
  layers split by package; 260–530 MB between builds days apart, most of it a new kernel and its
  initramfs), plus velod's base (59 MB) when fedora-minimal changed. Evaluated and not used:
  **rechunking** the whole image (`rpm-ostree compose build-chunked-oci`; 192 MB per build, as
  it puts every file outside a package, the initramfs among them, in one 144 MB layer); **ostree
  static deltas** (need an ostree repository served beside the registry; bootc pulls container
  images); **zstd:chunked** (partial pulls are podman's, not bootc's) and **registry layer
  deltas** (no registry or client support). Nothing changes for signing (the OS image is signed
  as a whole by CI) and no fallback is needed: a pull fetches every layer it lacks, all of them
  if need be.
  Lab (disk-test VM, upgrades through the API): dev-12c4309 to dev-b476a00 (a newer Fedora base
  and the new layout) downloaded 44 layers, 515.5 MB; dev-b476a00 to dev-058b0b5 (same base, a
  new velod) 32 layers, 37.8 MB, staged in 25 s. Both booted; the preload service loaded velod
  from its layout and removed the old one, and Prometheus and Alertmanager, removed from
  podman's storage, came back from theirs under the digests the quadlets pin.

## velod killed in the middle of a change (T-1)

- **T-1. Multi-step changes are finished or undone after velod is killed.** An API operation of
  several data-plane steps killed in between left damage no restart repaired: a pool stuck
  "creating" (its name taken), an added array never put into the thin pool (its disks bound, the
  space never usable, retry and grow refused), and volumes, snapshots or clones in the data plane
  without records (reported as unmanaged, never removable). Such an operation now records an
  intent before its first step and drops it when done (`store.Intent`); the reconciler resolves
  another run's intents after Settle: it undoes pool, volume, snapshot, clone and group snapshot
  creation the client never got, and finishes adding an array and deleting a pool. A restored
  backup drops its intents. `TestCrashMidOperation` stops each of 16 operations after every
  data-plane step and checks a new server on the same database and data plane leaves nothing over
  or stuck and a retry works. 2069ad7.
- **T-1. LVs a killed LVM command left suspended.** In the lab, a kill during a snapshot killed
  `lvcreate` after LVM had committed the snapshot and before it resumed the origin: the volume
  stayed suspended (its I/O waits), and the next reconciler pass's `mdadm --examine --scan`, which
  read every block device, waited in the kernel for 17 hours, so the change was never resolved.
  Every LVM command velod runs that changes something now holds a lock shared; Settle first
  resumes the suspended LVs of velod's volume groups holding it alone (so what it finds is left
  over), dropping a table LVM loaded and never swapped in and reloading the group's tables from
  LVM's committed metadata; and looking for arrays reads only the claimed disks in no array.
  c4d6e3b.
- **T-1. The CSI driver against a real data plane outside a cluster:** csi-sanity, and a write,
  snapshot, restore, online expansion and raw block over NVMe/TCP and iSCSI, with the driver's
  real node code against velod on the kernel data plane, in the kernel-test VM. 2069ad7.
- Lab (disk-test VM, dev-c4d6e3b, `systemctl kill -s KILL` on velod at delays spread over each
  operation, then a reconcile): 10 snapshot creates (one left the origin suspended: resumed at
  start and the snapshot deleted; one more undone), 8 volume creates (killed after the record was
  written: kept, as a retry by name returns them) and 6 pool creates (3 undone, the array and
  volume group removed and the disks free again). Nothing suspended, unmanaged or stuck after
  any of them. On dev-2069ad7 the same trials had found the suspended origin.
- **Server errors are logged with their cause.** In that lab run one pool delete answered 500
  and velod's log said only `status=500`: the cause went to the client alone, and a read that
  fails isn't in the audit log at all. Every 5xx is now logged at error level with the method,
  path and error. The kernel data plane and the monitoring manager log through velod's logger
  (they used slog's default handler), which is also made the default for anything else. The CSI
  driver logs the same way (it used Go's `log` package): one logger, handed to the controller,
  node, mounter and node identities, with fields instead of formatted text; its log of CSI calls
  (P2-7) gives `method`, the IDs, `took` and `result`, a failed call at warning level with `err`.

## Build, packaging and CI (B)

- **B1/B2.** The OS image embeds the velod and SPDK images built in the same run, referenced by
  digest; velod's own container-update path removed. 1869d26, 2380faa (2026-11-16).
- **B3, B4, B5, B6, B7.** Base images, SPDK and actions pinned; builds with the golang image
  matching go.mod's toolchain; CI runs check-pins, vet, golangci-lint, shellcheck, helm lint and
  the real-SPDK integration tests; per-job permissions; Makefile tags `dev-<sha>` by default and
  needs `RELEASE=true` for release tags. 1869d26, 5ade8f8 (2026-11-16).
- **B8.** `make qcow2` is rootless; decision 2026-11-19: no qcow2 with releases (the README
  explains how to build one). 7c26f5c.
- **B9, B10.** No internal registry names in the repo; images have no default arguments.
- **B11, B12.** Secrets kept out of build contexts and disk images. edaa144, bddac0b.
- **B13.** Dev builds and pruning scripts (`hack/build-dev-images.sh`, `hack/prune-dev-tags.sh`).
  edfad5f (2026-11-16).
- **B16.** The CI workflow proven end to end: `main` run with ghcr push, cosign and attestations,
  and the `v0.1.0-rc.1` pre-release. 11acba8 (2026-11-19). Open: Renovate, old `latest` tags.
- **B17.** Pinned Fedora base digests vanish from quay.io: decision 2026-11-17 to follow the
  rolling `:45` tags, resolved to a digest per build and recorded in labels. 16f25b0.
- **B18.** CI after the SPDK patch: one base resolution per run, SPDK patch unit tests gate
  publishing, actionlint. aa8411d (2026-11-17).
- **B19, B20, B21, B22.** First CI runs: veloctl password prompts on macOS/Windows (9778130), extra-tag
  push (3aaccf9), registry credentials for the OS image build (7309a18), attestations skipped
  while the repository was private (fe45c4d).
- **B23.** Pull requests run only the jobs their changes need. 71f4a27 (2026-11-19).
- **B24.** The Makefile overrode the Containerfiles' Fedora release. c0d0611 (2026-11-19); a
  Fedora 46 build passed but 46 is still pre-release (move when released; TODO.md).
- **B25. Loading the embedded images could fail at boot** (velocor-1, 2026-12-07). podman's own
  tmpfiles rule (`R! /var/tmp/container_images*`) removes its temporary directories at boot, and
  the preload unit (no default dependencies) could run beside `systemd-tmpfiles-setup`: it removed
  the directory `podman load` was writing to, and velod started only because it could pull its
  image. The unit now runs after `systemd-tmpfiles-setup`. Lab: with the velod image removed, the
  lab VM loaded it at boot right after tmpfiles finished, and velod started from it.

## Kernel data plane (K-0 to K-4) and the review of 2026-11-24

Decided 2026-11-20 after P0-7 and the three-way benchmark: md RAID + LVM thin + nvmet/LIO instead of
SPDK (design note, performance.md).

- **K-0** (PR #32): design review; QoS dropped; 64 KiB chunks with zeroing.
- **K-1** (2026-11-23): `internal/kernel`, with root integration tests. Found: `--errorwhenfull` needs
  `lvchange`; `N%VG` leaves no room for pool metadata; `pvcreate` starts an LVM devices file (every
  LVM call carries velod's own `--config`); iSCSI portals must stay on SELinux-labelled ports.
- **K-2** (2026-11-23/24): `dataplane.Plane`, then `kernelplane`; SPDK names renamed in the store and
  API (`store.UpgradeJSON`). Found: `nsenter` must enter the host's IPC namespace (udev's
  semaphores); discovery took vfio-bound drives from a running SPDK; LIO admits initiators by IQN
  only; nvmet lists hosts only in debugfs, which Fedora builds without.
- **K-3** (PR #45, 2026-11-24): CSI matrix on both clusters, KubeVirt live migration, P0-7 scenario,
  benchmark. Found and done: bad-block and lost-data reporting; RPS/RFS on single-queue NICs (4k
  random read 31.9k -> 47.1k IOPS); `init_on_alloc=0` by default with a setting.
- **K-4** (2026-11-24): SPDK removed from code, images, CI and the appliance; tests moved to an
  in-memory data plane; volumes always thin. Found by modelling md: a rebuild was shown as FAILED,
  a degraded pool stayed UNAVAILABLE after a reboot, a stopped scrub was recorded as finished.
  Found on the appliance: Fedora's weekly `raid-check` would scrub velod's arrays on its own
  (masked, with `mdmonitor`). Finished 2026-12-03: a 24 h soak on both clusters passed (288 cycles
  each, 96 snapshot verifies with no bad block, no failure or outage, worst pause 0.46 s), and the
  disk-replacement lab VM was rebuilt on the kernel data plane.
- **Closed by the move:** P0-7 (one bad sector took a mirror offline: md fails that read only), L-6
  (a full pool gives ENOSPC), L-1 (flushes reach the drives), L-4 (RAID10), P2-4 (SPDK cores),
  P2-14 (iSCSI write splitting), P2-16 (the slow writes were SPDK's baseline), P2-3(reconciler
  cost), B15 (CI compiled SPDK), U-1 (our SPDK patches).
- **Review of 2026-11-24** (47 findings, 19 performance items; b054fce, 247f5ef). Worst: the
  reconciler resumed volumes in the middle of a group snapshot (1); names could leave their
  configfs directory (2); concurrent exports got each other's nvmet port, so one could listen on
  the wrong address (8: reproduced on a real kernel); the write-cache policy never applied to
  NVMe (11); one RAID0 pool stopped every scheduled scrub (14); a CSI unstage failed for ever once
  its device was gone (16). Not changed: 28 (userspace drivers are gone).
- **NVMe drives with several namespaces** (review 24 and the second half of 13): discovery, the
  data plane's handle and unbinding a drive all go by the controller, so namespace 2 would have
  been used as namespace 1. Decision: refuse them. The hardware scan counts a controller's
  namespaces (block devices, or path devices with native multipath) and marks a drive with more
  than one `unsupported` with the reason; it can't be claimed (so not pooled or used as a
  replacement), isn't offered as unclaimed, and the UI says why. Disks already in a pool stay.
- **The CSI controller ran one call at a time** (review performance item; one global lock), and
  velod admitted space for one pool at a time across all pools. Now calls are serialized per
  volume, name, snapshot name and node, and admission per pool. Tests for each race the global
  lock kept away (a single-node volume published to two nodes, a shared export losing a node,
  duplicate volumes, snapshots, hosts and initiator groups) fail without locking and pass with it.
- **The last performance items:** lookups by name decoded every record of the bucket; they now
  skip records whose bytes can't hold the name and stop at the first match (and `DeleteExport`
  at the first other export of the volume). The metadata manifest was rebuilt and hashed for
  every pool on every pass; it's now rebuilt only after the database was written (its revision,
  bbolt's last write transaction, changed), and idle passes write nothing. `Connections` runs
  `ss` once per request instead of once per portal.
- **Durability is information** (K-4 decision, 2026-12-02). Flushes and FUA writes reach the
  drives through dm and md, and nvmet and LIO tell hosts about a volatile cache. So a drive's cache
  no longer loses writes a host flushed. The pool and disk rating AT_RISK became VOLATILE_CACHE,
  shown as information. The status warning for it and the `VelocorPoolDurabilityAtRisk` alert are
  gone. A drive that refuses an operator's cache-off policy is still a warning. The policy (P0-4)
  and the power-loss-protection declaration stay as options.
- **SPDK archived.** `docs/upstream` (the two unsent SPDK write-ups) and everything else we learned
  about SPDK are in one record, [archive/spdk.md](archive/spdk.md): its bugs and gaps, the five
  patches, the performance findings, the operational lessons and the decision to leave.
- **P1-6. Single-node scope stated.** [ARCHITECTURE.md](ARCHITECTURE.md#scope-one-appliance) and
  the README now say that there is no high availability. They also say what hosts see while the
  appliance reboots: NVMe/TCP hosts on the CSI driver wait and resume; iSCSI hosts fail I/O after
  open-iscsi's 120 s `replacement_timeout` (raising it is P2-10).
- **B14. RPM contents recorded, not locked** (decided 2026-12-02). Fedora's update repositories keep
  only the newest build of each package and the bases roll (B17), so versions aren't pinned.
  Instead:
  - every image carries `/usr/share/velocor/rpms.txt` (each package's version, arch and signing
    key), written by `deploy/containers/rpm-manifest.sh`;
  - a package not signed by a key in `deploy/containers/rpm-keys.txt` fails the build, base
    packages included;
  - builds copy the manifests to `bin/rpms/`, CI keeps them as an artifact and releases attach
    them;
  - `hack/rpms.sh diff <old> <new>` lists what changed between two builds.
- **The `thin` StorageClass parameter** (ignored since volumes are always thin) is no longer in
  the shipped classes. The chart keeps it on classes an older chart made, by looking them up,
  since a class's parameters can't change.
- **Soak, 12 h** (dev-1541f2a, 2026-12-01/02): both clusters, 4 workers each (NVMe/TCP and iSCSI),
  24 MB/s, 144 cycles. Results: 0 failures, 0 bad blocks in 48 snapshot verifications per
  cluster, 11 planned pod restarts each, worst pause 0.56 s, no pause of 1 s or more.
- **Reconciler cost** (K-2 lab VM, 20 volumes and exports): a pass took 20 s and an idle minute
  started 943 processes; after 247f5ef 0.03 s (its reports reused) and 57. A group snapshot of 16
  volumes went from 6.4 s to 1.8 s.

## Found by testing against real SPDK (second review, 2026-11-16, 044f6e9)

- **R1.** SSD bdevs got a random UUID on every creation, so every SSD pool went offline after a
  `spdk_tgt` restart: deterministic per-disk bdev UUIDs.
- **R2.** A deleted RAID's superblocks re-assembled it: `bdev_raid_delete` with `clear_sb`.
- **R3.** raid5f can't hold a volume store: RAID5F refused (see L-3).
- **R4.** SPDK v26.09 had no fragmap RPC: CBT returned 501 (see L-2, now done).
- **R5.** Host NQNs validated when entered.

## First review (2026-11-15; fixed in 102324d, 0470f20, 2026-11-16)

- **Critical:** C1 reconciler could wipe pools on SPDK restart (it now never creates storage);
  C2 iSCSI LUN masking; C3 snapshot name collisions; C4 SPDK errors swallowed while state was
  saved; C5 CSI could mount the wrong NVMe device; C6 boot-disk guard gaps; C7 CBT fabricated
  data; C8 CSI CBT routes mismatched; C9 boot guard failed open; C10 filter policies ignored.
- **High:** H1 publish ignored node_id; H2 wrong `PublishedNodeIds`; H3 DeleteVolume blocked by
  snapshots; H4 RAIDs without superblocks; H5 lost updates (field-level `Mutate*`); H6 sizes
  rounded down.
- **Security:** S1 shell injection in container updates; S2 JWT revocation; S3 shared default
  admin password; S4 login rate limiting; S5 PBKDF2-SHA256 600k; S6 `/metrics` unauthenticated;
  S7 TLS verification skipped by default; S8 body limits and timeouts; S9 iSCSI initiator name
  overwritten; S11 resource names validated; S12 vfio no-IOMMU opt-in. (S10 became P2-1.)
- **Operational:** M1 SPDK auto-updated; M2 a write per API-token request; M3 reconciler
  rewrote every record; M4 partial NVMe-oF subsystems not repaired; M5 group snapshot
  consistency (later P1-15); M6 IPv4-only listeners; M7 no iSCSI rescan on expansion; M8 docs
  claimed a gRPC API.
- **Cleanup:** migration code removed before the first release (7b524ac); web UI rewritten
  (2038f8d); veloctl commands (763bb21); the stateful fake SPDK and the real-SPDK harness.
