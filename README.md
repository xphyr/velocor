# Velocor

**Velocor** is an open-source, API-first, all-flash SAN/NAS storage appliance distribution built on the Linux kernel's storage stack (md RAID, LVM thin provisioning, and its NVMe/TCP and iSCSI targets) and **Fedora Image Mode (`bootc`)**, with a control plane written in Go.

The data plane is the kernel of a thin, immutable `fedora-bootc:45` host OS; the control plane (`velod`) runs in a Podman Quadlet container and only configures it, so `velod` can be restarted without interrupting NVMe/TCP and iSCSI I/O.

---

## Table of Contents

- [Core Components & Features](#core-components--features)
- [Architecture Overview](#architecture-overview)
- [Building from Source](#building-from-source)
- [Installing the Velocor Storage Appliance](#installing-the-velocor-storage-appliance)
  - [Option 1: Bare-Metal / VM Installation via Fedora Image Mode (`bootc`)](#option-1-bare-metal--vm-installation-via-fedora-image-mode-bootc)
  - [Option 2: Virtual Machine Disk Image (`qcow2`)](#option-2-virtual-machine-disk-image-qcow2)
  - [Option 3: Podman Quadlet Deployment on an Existing Linux Host](#option-3-podman-quadlet-deployment-on-an-existing-linux-host)
  - [Option 4: Local 2-Node QEMU/KVM Test Lab](#option-4-local-2-node-qemukvm-test-lab)
- [Appliance Quickstart (`veloctl` & Web UI)](#appliance-quickstart-veloctl--web-ui)
- [Installing the Kubernetes CSI Driver (`csi.velocor.io`)](#installing-the-kubernetes-csi-driver-csivelocorio)
  - [1. Kubernetes Worker Node Prerequisites](#1-kubernetes-worker-node-prerequisites)
  - [2. Prepare the Velocor Appliance & Service Token](#2-prepare-the-velocor-appliance--service-token)
  - [3. Create the Kubernetes Authentication Secret](#3-create-the-kubernetes-authentication-secret)
  - [4. Deploy the CSI Driver & Snapshot Classes](#4-deploy-the-csi-driver--snapshot-classes)
  - [5. StorageClass Parameters](#5-storageclass-parameters)
  - [6. Usage Examples (PVC, Snapshots, Clones, Raw Block, Expansion)](#6-usage-examples-pvc-snapshots-clones-raw-block-expansion)
- [Documentation](#documentation)

---

## Core Components & Features

- **`velod` (`cmd/velod`)**: Node control-plane daemon, hardware manager, transactional desired-state store (`bbolt`), background drift reconciler, and single-port (`:8443`) REST/JSON + OpenAPI server, authenticated Prometheus `/metrics` endpoint, and embedded Web UI console.
- **`veloctl` (`cmd/veloctl`)**: Operator CLI for managing users, tokens, disks, pools, volumes, snapshots, network portals, initiator groups, and exports.
- **The data plane**: the kernel's md RAID 0/1/10 on NVMe and SATA/SAS SSDs, one LVM volume group with a thin pool per array (64 KiB chunks), a device-mapper wrapper per volume (the pause point for group snapshots), and the kernel's NVMe/TCP (nvmet) and iSCSI (LIO) targets.
- **`velocor-csi` (`cmd/velocor-csi`)**: Kubernetes CSI driver (`csi.velocor.io`) supporting dynamic NVMe-oF/TCP and iSCSI provisioning, online volume expansion, CoW snapshots, cloning, and `VolumeGroupSnapshot`. Changed Block Tracking (CSI `SnapshotMetadata`, KEP-3314) is opt-in; see [Changed Block Tracking](#changed-block-tracking-cbt-for-incremental-backups-opt-in).
- **Boot-Disk Safety Guard**: Automatically resolves backing devices and PCIe BDF addresses for `/`, `/boot`, `/boot/efi`, and `/sysroot` on startup and permanently marks them `is_boot_device = true` so OS drives can never be claimed or formatted.

---

## Architecture Overview

```text
+-----------------------------------------------------------------------------------+
|                        Velocor Appliance (fedora-bootc:45)                        |
|                                                                                   |
|  +-------------------------------------+   +-----------------------------------+  |
|  | velocor-velod.service (Quadlet)     |   | Linux kernel (data plane)         |  |
|  | - velod Control Plane (:8443 TLS)   |   | - md RAID 0/1/10 on the disks     |  |
|  | - REST + Embedded Web UI            |-->| - LVM thin pool per array         |  |
|  | - bbolt DB (/var/lib/velocor/*.db)  |   | - dm wrapper per volume           |  |
|  | - Reconciler & Hardware Manager     |   | - nvmet: NVMe/TCP (:4420)         |  |
|  +-------------------------------------+   | - LIO: iSCSI (:3260)              |  |
|        mdadm, lvm, dmsetup, configfs       +-----------------------------------+  |
+-----------------------------------------------------------------------------------+
```

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for a detailed breakdown of the storage hierarchy and control/data plane separation.

**Scope: one appliance.** Velocor has no high availability. Each pool lives on one appliance's disks, protected by RAID, and nothing replicates it to another appliance. While the appliance reboots, for example for an OS upgrade, its volumes are unavailable:
- hosts connected by the CSI driver, NVMe/TCP and iSCSI, wait and resume;
- iSCSI hosts connected by hand fail I/O after open-iscsi's `replacement_timeout` (120 s by
  default), and NVMe/TCP hosts connected by hand after `ctrl_loss_tmo` (600 s).

See [Scope: one appliance](docs/ARCHITECTURE.md#scope-one-appliance).

---

## Building from Source

### Prerequisites

- **Go**: the version in `go.mod`'s `toolchain` line (container builds use exactly that version)
- **Podman** (for building workload and `bootc` OS container images)
- **QEMU/KVM**, `qemu-img`, `genisoimage`, and `jq` (optional, for the local 2-node VM lab)

### Build Binaries

```bash
# Build velod, veloctl, and velocor-csi into ./bin/
make build

# Run unit tests with the race detector
make test
```

### Build & Push Container Images

Images are named `$(IMAGE_PREFIX)/<name>:$(TAG)`. `IMAGE_PREFIX` defaults to `ghcr.io/xphyr`;
`TAG` defaults to `dev-<short sha>`, so a local build never overwrites a shared tag (`latest`
and version tags are pushed only by CI's release job).

```bash
# Build velocor-velod and velocor-csi locally
make images IMAGE_PREFIX=registry.example.com/velocor

# Push them, then build and push velocor-os (refuses a dirty tree: commit first)
make push IMAGE_PREFIX=registry.example.com/velocor
```

The OS image (`velocor-os`) embeds the `velocor-velod` image of the same build, pinned by digest,
so `make push` pushes that first and the OS image build resolves its digest from the registry. An
appliance therefore runs exactly the containers it was built and tested with, needs no registry
at boot, and changes them only through an OS upgrade. Each embedded image is a layer of its own
that stays the same from build to build while the image does, so an upgrade downloads only what
changed: about 40 MB between two builds on the same Fedora base, more when Fedora has updated
packages (a new kernel and its initramfs are most of it).

The Go toolchain and the GitHub Actions are pinned (`make check-pins`
verifies it; Renovate proposes bumps). The Fedora base images follow Fedora's rolling release tag
(e.g. `:45`, set in the Containerfiles; the Makefile uses the same) to pick up its daily fixes: each build resolves the tag to a digest, builds from exactly
that digest and records it in the image's `org.opencontainers.image.base.name` /
`org.opencontainers.image.base.digest` labels (`skopeo inspect` shows which base a build used).

### Build a Local `qcow2` VM Image

To try a build of your own, push it (above) and turn its OS image into a disk image:
`make qcow2 IMAGE_PREFIX=... QCOW2_KEYS="a.pub b.pub"` runs `hack/build-qcow2.sh` (see
[Option 2](#option-2-virtual-machine-disk-image-qcow2)) for the OS image of the current commit.

### Logging in to the appliance

The appliance's only login is **`velocor-admin`** (member of `wheel`, passwordless sudo, SSH keys
only). Root cannot log in over SSH, and password authentication is disabled. Neither the image nor
the repository contains keys or passwords; give `velocor-admin` keys in one of these ways:

- `hack/build-qcow2.sh --authorized-keys <file.pub>` writes them to
  `/etc/ssh/authorized_keys.d/velocor-admin` in the installed disk.
- **cloud-init** (included in `velocor-os`): keys supplied by the hypervisor or a seed ISO go to
  `velocor-admin`.
- After installing with `bootc install to-disk` (below), add the file
  `/etc/ssh/authorized_keys.d/velocor-admin` (mode 0644, owned by root) to the installed system.

---

## Installing the Velocor Storage Appliance

### Option 1: Bare-Metal / VM Installation via Fedora Image Mode (`bootc`)

The recommended production deployment installs the immutable `velocor-os` image (`deploy/bootc/Containerfile`) onto a target boot disk. The image comes with the storage tools, kernel settings, `veloctl`, and the systemd Podman Quadlet definitions.

1. **Boot the target machine or VM** using a Fedora Live ISO (or any Linux rescue environment with Podman installed).
2. **Install `velocor-os` to the target boot drive** (e.g., `/dev/sda` or `/dev/nvme0n1`):

   ```bash
   export BOOTC_IMAGE="ghcr.io/xphyr/velocor-os:<version>"
   export TARGET_DISK="/dev/sda"

   sudo podman pull "${BOOTC_IMAGE}"

   sudo podman run --rm --privileged --pid=host \
     --security-opt label=type:unconfined_t \
     -v /var/lib/containers:/var/lib/containers \
     -v /dev:/dev \
     "${BOOTC_IMAGE}" \
     bootc install to-disk \
       --filesystem xfs \
       --generic-image \
       "${TARGET_DISK}"
   ```

   Then give `velocor-admin` your SSH key (root SSH login is disabled):

   ```bash
   sudo mount /dev/disk/by-label/root /mnt
   for d in /mnt/ostree/deploy/*/deploy/*.0; do
     sudo install -d -m 0755 "$d/etc/ssh/authorized_keys.d"
     sudo install -m 0644 ~/.ssh/id_ed25519.pub "$d/etc/ssh/authorized_keys.d/velocor-admin"
   done
   sudo umount /mnt
   ```

3. **Reboot into the installed disk.** On first boot, systemd automatically generates and starts `velocor-velod.service` from `/usr/share/containers/systemd/`.
4. **Verify service status on the appliance:**

   ```bash
   bootc status
   systemctl status velocor-velod.service
   ```

5. **Atomic OS Upgrades & Rollbacks:**

   ```bash
   # Upgrade the appliance OS image via veloctl (or `bootc upgrade` on the host). The OS image
   # carries velod, so this is also how it is updated.
   veloctl system upgrade ghcr.io/xphyr/velocor-os:v0.2.0

   # Roll back to the previous OS deployment if needed
   veloctl system rollback
   ```

---

### Option 2: Virtual Machine Disk Image (`qcow2`)

Releases don't include a disk image. Build one from the published `velocor-os` image with
`hack/build-qcow2.sh` from this repository (check out the release's tag). The script needs no
root: it starts a throwaway Fedora Cloud VM under KVM, which pulls the image and runs
`bootc install to-disk` onto a second virtual disk; that disk becomes the qcow2. Nothing from
the build host goes into the image.

**Requirements on the build host:** x86_64 Linux with access to `/dev/kvm`, `qemu-system-x86_64`,
`qemu-img`, `genisoimage`, `ssh` and `curl`, and about 10 GB free in `~/.cache/velocor-qcow2`
(the builder's Fedora Cloud image is downloaded there once and reused).

```bash
git checkout <version>
hack/build-qcow2.sh \
  --image ghcr.io/xphyr/velocor-os:<version> \
  --output velocor-os-<version>.qcow2 \
  --size 32G \
  --authorized-keys ~/.ssh/id_ed25519.pub   # optional, repeatable
```

- `--image` takes a tag or a digest (`ghcr.io/xphyr/velocor-os@sha256:…`); pin a digest to
  build exactly the release you verified.
- `--size` is the boot disk's virtual size (thin; at least 32G leaves room for OS upgrades).
- `--authorized-keys` gives `velocor-admin` SSH keys (see
  [Logging in to the appliance](#logging-in-to-the-appliance)). Without it, supply keys with
  cloud-init, which the image includes.

Create the VM from a copy of the qcow2: UEFI firmware, a Q35 machine type, at least 4 vCPUs and
4 GiB of memory, the qcow2 as the boot disk, the data disks
as separate virtio-scsi, virtio-blk or NVMe devices, each with a serial number (QEMU `serial=`,
libvirt `<serial>`; a disk without a serial number or WWN is listed but can't be used, as nothing
would identify it after a restart), and a separate NIC for the SAN if you have one. On first
boot, read the initial admin password as described in the
[Appliance Quickstart](#appliance-quickstart-veloctl--web-ui). Later OS upgrades come from the
registry (`veloctl system upgrade`); there is no need to rebuild the qcow2.

### Option 3: Podman Quadlet Deployment on an Existing Linux Host

You can run Velocor on an existing **Fedora 45+**, **RHEL / CentOS Stream 9/10**, or compatible Linux host with Podman `4.8+`:

1. **Install required host packages:**

   ```bash
   sudo dnf install -y podman mdadm lvm2 device-mapper-persistent-data nvme-cli pciutils iproute xfsprogs jq
   ```

2. **Leave arrays and volume groups to velod** (the host must not assemble or activate them, nor
   scan the volumes' contents), and create its directories:

   ```bash
   sudo cp deploy/bootc/mdadm.conf /etc/mdadm.conf
   sudo cp deploy/bootc/lvmlocal.conf /etc/lvm/lvmlocal.conf   # if the host itself doesn't use LVM
   sudo systemctl mask raid-check.timer mdmonitor.service
   sudo mkdir -p /var/lib/velocor /run/velocor /etc/containers/systemd
   ```

3. **Install the Podman Quadlet service unit** (set its `Image=` to a velod image):

   ```bash
   sudo cp deploy/quadlets/velocor-velod.container /etc/containers/systemd/

   sudo systemctl daemon-reload
   sudo systemctl start velocor-velod.service
   ```

4. **Install the `veloctl` CLI on your workstation or host:**

   ```bash
   make build-veloctl
   sudo install -m 0755 bin/veloctl /usr/local/bin/veloctl
   ```

---

### Option 4: Local 2-Node QEMU/KVM Test Lab

For local development and end-to-end testing, `hack/vm-lab/lab.sh` provisions a 2-node QEMU/KVM lab (3 GiB total RAM) consisting of `velocor-san` (with 2 emulated PCIe NVMe drives + 2 VirtIO-SCSI SSDs) and `velocor-initiator`:

```bash
# 1. Start velocor-san (API forwarded to https://127.0.0.1:18443) and velocor-initiator
./hack/vm-lab/lab.sh up

# 2. Run end-to-end verification (bootc, Quadlets, disk claim, RAID1 pool, NVMe-oF/TCP, snapshots, iSCSI)
./hack/vm-lab/lab.sh verify

# 3. Stop the lab VMs
./hack/vm-lab/lab.sh down
```

See [hack/vm-lab/README.md](hack/vm-lab/README.md) for environment overrides and SSH helpers.

---

## Appliance Quickstart (`veloctl` & Web UI)

### 1. Access the Web UI or Authenticate `veloctl`

- **Web UI Console**: Open `https://<appliance-ip>:8443` in your browser.
- **Bootstrap Credentials**:
  - **Username**: `admin`
  - **Password**: generated randomly on first boot and written to `/var/lib/velocor/initial-admin-password` (root-only), unless `VELOCOR_INIT_PASSWORD` is set on first boot. There is no shared default password.
  - The bootstrap password must be changed at first login; until then the API only allows changing it. velod deletes the file once the password has been changed.

Authenticate via `veloctl` (session token is saved to `~/.config/velocor/token`):

```bash
export VELOCOR_ENDPOINT="https://<appliance-ip>:8443"
# veloctl verifies TLS. Trust the appliance's self-signed certificate (copy it once):
scp root@<appliance-ip>:/var/lib/velocor/tls.crt ~/.config/velocor/appliance.crt
export VELOCOR_CA_CERT=~/.config/velocor/appliance.crt   # or pass --ca-cert

sudo cat /var/lib/velocor/initial-admin-password   # on the appliance
veloctl login --username admin                      # prompts for the password

# Required before any other API call: replace the bootstrap password
# (or simply sign in to the Web UI, which prompts for it)
veloctl passwd

# Check appliance health and configuration warnings
veloctl system status
```

`VELOCOR_INSECURE=true` (or `--insecure`) skips certificate verification entirely; use it only in a lab.

**Audit log.** The appliance records every change made through the API (and so through the Web
UI, `veloctl` and the CSI driver), every sign-in attempt and every database download: when, who
(user or `token:<name>`), from which address, the route and path, the request body with
passwords, tokens, keys and URLs replaced, and the result. Reads aren't recorded, nor are
requests without valid credentials (other than sign-ins). Admins see it on the Web UI's
**Audit** page or with `veloctl audit`:

```bash
veloctl audit --since 24h                  # the last day's changes
veloctl audit --result denied --since 7d   # refused requests and failed sign-ins
veloctl audit --actor token:nvw-csi --q exports --details
```

The log is kept in `/var/lib/velocor/audit.db`, apart from the configuration database: a
database restore doesn't roll it back, and configuration backups don't include it. Entries are
kept for a year, at most 100,000 of them (the oldest go first). Each entry is also written to
velod's journal (`audit` lines), for forwarding to a central log.

### 2. Discover & Claim Physical Disks

```bash
# Rescan hardware and list discovered NVMe and SSD drives
veloctl disk scan
veloctl disk list

# Claim non-boot drives
veloctl disk claim nvme-0000-00-03-0
veloctl disk claim nvme-0000-00-04-0
```

### 3. Create a Storage Pool & Network Portal

```bash
# Create a RAID1 pool
veloctl pool create \
  --name flash-pool-0 \
  --raid RAID1 \
  --disks nvme-0000-00-03-0,nvme-0000-00-04-0

veloctl pool list

# Create an NVMe-oF/TCP portal (port 4420) and/or iSCSI portal (port 3260)
veloctl portal create --name nvmf-tcp-0 --protocol NVMEOF_TCP --ip <appliance-san-ip> --port 4420
veloctl portal create --name iscsi-0    --protocol ISCSI      --ip <appliance-san-ip> --port 3260

veloctl portal list
```

Pools are scrubbed in the background: every disk is read so that a copy a disk can no longer
read is rewritten from a good one while one exists, instead of being discovered during a
rebuild, and RAID1 copies that differ (after an unclean shutdown) are made equal. By default
each pool is scrubbed every 30 days between 01:00 and 06:00 (appliance time) at up to
200 MB/s, one pool at a time; a scrub still running at 06:00 pauses and resumes the next night.
Results are on the pool's page and in the `VelocorScrub*` alerts.

```bash
veloctl system scrub                                   # show the schedule
veloctl system scrub --window 22-5 --max-mb-per-sec 100
veloctl pool scrub <pool-id>                           # current or last scrub and its findings
veloctl pool scrub <pool-id> --start                   # scrub now, outside the window
```

RAID5 (three or more disks, survives one lost disk) and RAID6 (four or more, survives two) use
md's parity levels. A RAID5 keeps a partial parity log, so a power cut while a disk is missing
can't leave wrong parity behind; md has none for RAID6, so a RAID6 that lost power while
missing a disk waits until an operator starts it (`veloctl pool start-degraded <pool-id>
--force`). Parity costs write speed: every small write reads and rewrites parity, and RAID5's
log costs more (a lot on the lab VM; see docs/performance.md).

A RAID1, RAID5 or RAID6 pool grows once each of its disks has been replaced by a larger one (`veloctl pool
replace`, one disk at a time, waiting for each rebuild): the pool then shows how much room it
has to grow (`growable_bytes`, from 1 GiB), and `veloctl pool grow <pool-id>` (or Grow on the
pool's page) makes the RAID use the larger disks and adds the space to the pool, online.

Disks added to a pool become another array of its RAID level (`veloctl pool add-disks <pool-id>
--disks d5,d6`, or Add disks on the pool's page; the disks must be claimed): the pool's space
grows onto it while volumes keep serving I/O, and new data spreads over both arrays, as in a
RAID10 (or, with RAID6 arrays, a RAID60). The pool then needs every one of its arrays: a pool of
mirrors survives a disk lost in each array, not both disks of one. An array can't be removed from a pool again, and adding disks
is refused while an array is degraded or rebuilding.

A disk that failed a write but stayed in its RAID is flagged for replacement
(`needs_replacement`) until it is replaced; `veloctl pool clear-replacement <pool-id> <disk-id>`
(Keep disk on the pool's page) clears the flag if you keep it.

### 4. Provision Volumes, Snapshots & Manual SAN Exports

```bash
# Create a 50 GiB volume (volumes are always thin-provisioned)
veloctl volume create --name app-data --pool <pool-id> --size-gib 50

# Say which hosts may connect (NQN from /etc/nvme/hostnqn on each host)
veloctl initiator-group create --name app-hosts --nqns nqn.2014-08.org.nvmexpress:uuid:<host-uuid>

# Export the volume over NVMe-oF/TCP to that group only
veloctl export create \
  --name exp-app-data \
  --volume <volume-id> \
  --protocol NVMEOF_TCP \
  --portals <portal-id> \
  --initiator-groups <initiator-group-id>

# Later: add a host to the group (re-applied to every export using it), see who's connected,
# or change who may reach one export
veloctl initiator-group update <initiator-group-id> --nqns nqn...:host-a,nqn...:host-b
veloctl export connections <export-id>
veloctl export access <export-id> --initiator-groups <id1>,<id2>
veloctl volume usage <volume-id>
```

Exports with no initiator groups are refused unless `--allow-any-host` is given explicitly, which lets anyone who can reach the portal connect.

Taking a portal away from an export (`PATCH /api/v1/exports/{id}` with fewer `portal_ids`) also
ends the connections that came in through it. NVMe/TCP ends the hosts' controllers on that
portal. iSCSI ends every session of the export, as LIO doesn't say which session came in through
which portal; hosts log in again through the portals left within seconds. A host that reached
the export only through the portal taken away loses it.

#### Host authentication (optional)

By default an initiator group lets its hosts in by name: their NVMe host NQN or iSCSI initiator
IQN. A host chooses its own name, so one that copies an allowed name gets in too. Where that
matters, give the group credentials; its hosts must then authenticate as well:

- **iSCSI:** CHAP. With mutual CHAP the appliance proves itself to the initiators too.
- **NVMe/TCP:** in-band authentication (DH-HMAC-CHAP), with a key of the form `DHHC-1:...`
  (make one with `nvme gen-dhchap-key`). A second key makes it bidirectional.

```bash
# Secrets are read from files ("-" for standard input), never from arguments
veloctl initiator-group update <initiator-group-id> --chap-user app --chap-secret-file chap.txt
veloctl initiator-group update <initiator-group-id> --nvme-key-file host.key [--nvme-ctrl-key-file appliance.key]
veloctl initiator-group update <initiator-group-id> --no-chap --no-nvme-auth   # by name again
```

The same settings are on the **Hosts** screen of the web UI. On the hosts:

```bash
# iSCSI (open-iscsi), before logging in
iscsiadm -m node -T <target-iqn> -p <portal> -o update -n node.session.auth.authmethod -v CHAP
iscsiadm -m node -T <target-iqn> -p <portal> -o update -n node.session.auth.username -v app
iscsiadm -m node -T <target-iqn> -p <portal> -o update -n node.session.auth.password -v <secret>
# NVMe/TCP
nvme connect -t tcp -a <portal-ip> -s 4420 -n <subsystem-nqn> --dhchap-secret <host key> [--dhchap-ctrl-secret <appliance key>]
```

Authentication is per initiator: a group with credentials and one without can share an export.
Secrets are stored encrypted with a key kept beside the appliance's database (not in it), so
configuration backups and pool metadata copies hold none in usable form. The API and UI only
show whether one is set. After a restore on another appliance or a pool import, set them again;
until then the exports that need them aren't served. NVMe keys belong to a host, so a host with
keys can be in one initiator group only. New settings apply from each host's next login: connected
hosts stay connected, but need the new settings before they reconnect.

#### Deleting volumes

A deleted volume isn't destroyed at once. It disappears from the API, the UI and Kubernetes, and
can't be exported, but its data is kept for **24 hours** by default. Until then an administrator
can bring it back, or purge it early. This applies to deletes from the CSI driver too, so a
deleted PVC can be recovered. A deleted volume keeps holding the space it used, and a pool
can't be deleted while it holds deleted volumes.

```bash
veloctl volume deleted                              # deleted volumes and when they'll be purged
veloctl volume restore [--name new-name] <volume-id>
veloctl volume purge --yes <volume-id>              # destroy its data now
veloctl system volume-retention --hours 72          # 0 = destroy volumes at once; at most 720
veloctl volume protect <volume-id>                  # refuse deletes; --off to allow them again
```

Volumes with deletion protection (`veloctl volume create --protect`, or **Protect** on the
volume's page) can't be deleted, by anyone, until an administrator turns protection off. A CSI
`DeleteVolume` for one fails with `FailedPrecondition`, and the provisioner keeps retrying.
Restoring, purging, protection and the retention period need an administrator; a CSI token can
only delete.

Deleted snapshots are destroyed at once by default, because backup tools create and delete
snapshots all the time and kept ones would hold pool space. With a snapshot retention period
they are kept like volumes: hidden, restorable by an administrator, and purged when the period
ends.

```bash
veloctl system snapshot-retention --hours 24        # 0 (the default) = destroy snapshots at once
veloctl snapshot deleted                            # deleted snapshots and when they'll be purged
veloctl snapshot restore [--name new-name] <snapshot-id>
veloctl snapshot purge --yes <snapshot-id>
```

A snapshot that volumes were cloned from can be deleted too. It disappears at once, and its
data goes when the last of those volumes has been deleted and purged (and its retention period,
if any, has ended).

---

## Installing the Kubernetes CSI Driver (`csi.velocor.io`)

The Velocor CSI driver (`velocor-csi`) integrates Kubernetes clusters with a Velocor storage appliance over **NVMe-oF/TCP** and **iSCSI**.

### Supported CSI Capabilities

- **Dynamic Volume Provisioning & Deletion** (`ReadWriteOnce`, `ReadOnlyMany`, `ReadWriteOncePod`)
- **Filesystem (`ext4`, `xfs`) & Raw Block (`volumeMode: Block`) Volumes**
- **Per-Node Host ACLs**: Automatically registers each Kubernetes node's NQN/IQN in a dedicated Velocor `Host` and `InitiatorGroup` (`csi-node-<node-name>`) during `ControllerPublishVolume`
- **Online Volume Expansion** (`allowVolumeExpansion: true`)
- **CoW Volume Snapshots & Restores** (`VolumeSnapshot`)
- **Volume Cloning** (`dataSource` referencing an existing `PersistentVolumeClaim` or `VolumeSnapshot`)
- **Volume Group Snapshots** (`VolumeGroupSnapshot` via CSI `GroupController`), crash-consistent across the volumes, including volumes in use: I/O to all of them pauses briefly (hosts' writes wait, nothing fails) while they are snapshotted together. If I/O already in flight doesn't complete within 5 seconds, nothing is taken and the request can be retried.

#### Shared volumes and KubeVirt live migration

- **ReadWriteMany (and ReadOnlyMany) are supported for raw block volumes (`volumeMode: Block`)**,
  which is what a KubeVirt VM needs to live-migrate: during a migration the VM's disk is used by
  the source and the target node at once. A shared volume gets one export (one NVMe-oF
  subsystem) that each node using it is allowed into; nodes are added and removed while the
  others stay connected. Whatever shares the device must coordinate its writes and use direct
  I/O, as QEMU does.
- **A ReadWriteMany filesystem is refused:** a filesystem written from two nodes is corrupted.
- **CDI StorageProfile:** on clusters with KubeVirt CDI, the chart's hook Job fills in each
  Velocor StorageClass's StorageProfile (`cdi.storageProfile` in `values.yaml`): ReadWriteMany
  block first, driver clones (`csi-clone`), snapshots for golden images. DataVolumes then need no
  access or volume mode of their own, and VMs created from them are live-migratable.

#### Changed Block Tracking (CBT) for incremental backups (opt-in)

The driver can serve the CSI `SnapshotMetadata` service (KEP-3314): the blocks a snapshot holds
data in, and the blocks written between two snapshots of a volume, which is what backup tools
such as Kasten copy in an incremental backup. It is **off by default** because it needs pieces
outside the driver:

- the cluster's `SnapshotMetadataService` CRD (`cbt.storage.k8s.io/v1beta1`), installed from
  [kubernetes-csi/external-snapshot-metadata](https://github.com/kubernetes-csi/external-snapshot-metadata)
  like the VolumeSnapshot CRDs;
- a TLS certificate for the `external-snapshot-metadata` sidecar's service (on OpenShift the
  service CA issues it).

Enable it with the chart's `snapshotMetadata.enabled=true` (and, outside OpenShift,
`snapshotMetadata.tlsSecretName` and `snapshotMetadata.caCert`). Without it the driver doesn't
advertise the capability and backup tools take full backups, which work normally.

How it's computed: from the thin pool's own block mappings, read from a snapshot of its metadata
while the pool keeps serving I/O (`thin_dump` for the blocks a snapshot holds, `thin_delta` for
the changes between two). Granularity is the pool's chunk size, 64 KiB.
`veloctl snapshot allocated-blocks` / `changed-blocks` and the volume page's "Changed blocks"
show the same answers.

---

### 1. Kubernetes Worker Node Prerequisites

Every Kubernetes worker node that mounts Velocor volumes must have the initiator utilities and kernel modules installed for your chosen protocol(s):

- **For NVMe-oF/TCP (`velocor-nvme-tcp`):**
  ```bash
  # Install nvme-cli and load the nvme-tcp kernel module on each worker node
  sudo dnf install -y nvme-cli xfsprogs e2fsprogs
  sudo modprobe nvme_tcp
  echo "nvme_tcp" | sudo tee /etc/modules-load.d/nvme-tcp.conf
  ```
- **For iSCSI (`velocor-iscsi`):**
  ```bash
  # Install open-iscsi / iscsi-initiator-utils and enable iscsid on each worker node
  sudo dnf install -y iscsi-initiator-utils xfsprogs e2fsprogs
  sudo systemctl enable --now iscsid
  ```

> **Note:** If your cluster uses `VolumeSnapshot` or `VolumeGroupSnapshot`, ensure the standard Kubernetes [external-snapshotter CRDs and snapshot-controller](https://github.com/kubernetes-csi/external-snapshotter) are installed on the cluster.

---

### 2. Prepare the Velocor Appliance & Service Token

Before deploying the CSI driver, verify that your Velocor appliance has:
1. At least one healthy **Storage Pool** (`veloctl pool list`).
2. At least one **Network Portal** matching your desired protocol (`veloctl portal list`, e.g., `NVMEOF_TCP` on `:4420` or `ISCSI` on `:3260`) reachable from the Kubernetes worker nodes.
3. A scoped **`CSI_PROVISIONER` service token**:

```bash
veloctl token create --name k8s-csi --role CSI_PROVISIONER
```

Copy the output `Secret Token` (`velo_pat_...`); it is shown only once.

---

### 3. Create the Kubernetes Authentication Secret

Create the `velocor-csi` namespace and the `velocor-csi-auth` Secret referenced by the `velocor-csi-controller` Deployment:

```bash
kubectl create namespace velocor-csi

kubectl -n velocor-csi create secret generic velocor-csi-auth \
  --from-literal=VELOCOR_ENDPOINT="https://<velocor-appliance-ip>:8443" \
  --from-literal=VELOCOR_TOKEN="velo_pat_<your-token>" \
  --from-file=VELOCOR_CA_CERT=./velocor-tls.crt   # copy of /var/lib/velocor/tls.crt from the appliance
```

| Environment Key | Description |
| :--- | :--- |
| `VELOCOR_ENDPOINT` | Base HTTPS URL of the `velod` API on the Velocor appliance (e.g., `https://10.0.2.15:8443`). |
| `VELOCOR_TOKEN` | Personal/Service Access Token (`velo_pat_...`) with role `CSI_PROVISIONER` or `ADMIN`. |
| `VELOCOR_CA_CERT` | PEM certificate used to verify the appliance. For the auto-generated self-signed certificate, use the contents of `/var/lib/velocor/tls.crt`. Not needed when the appliance uses a certificate from a CA the cluster already trusts. |
| `VELOCOR_INSECURE` | Optional. `"true"` disables TLS verification entirely, exposing the API token to anyone on the network path. Lab use only. |

---

### 4. Deploy the CSI Driver & Snapshot Classes

> **Custom Registry & Release Manifests:** If you pushed `velocor-csi` to a custom registry, update the `image:` field in [deploy/k8s/csi/velocor-csi.yaml](deploy/k8s/csi/velocor-csi.yaml) (default: `ghcr.io/xphyr/velocor-csi:latest`). For tagged GitHub Releases, a `velocor-csi.yaml` pinned to that release's image digest is attached to the release; the Helm chart from a release pins the digest too (`image.digest`).

Apply the CSI driver manifest (creates the `CSIDriver`, RBAC roles, `velocor-csi-controller` Deployment, `velocor-csi-node` DaemonSet, and the `velocor-nvme-tcp` and `velocor-iscsi` StorageClasses):

```bash
kubectl apply -f deploy/k8s/csi/velocor-csi.yaml
```

Or install using the Helm chart ([deploy/charts/velocor-csi](deploy/charts/velocor-csi)):

```bash
helm install velocor-csi deploy/charts/velocor-csi \
  --namespace velocor-csi \
  --create-namespace \
  --set auth.existingSecret=velocor-csi-auth
```

To upgrade, prefer `--reset-then-reuse-values` (Helm 3.14+) over `--reuse-values`: the latter
keeps only the old release's values, so settings a newer chart adds (such as pinned sidecar
images) are missing. The chart fills in its `snapshotMetadata` defaults itself either way.

```bash
helm upgrade velocor-csi deploy/charts/velocor-csi --namespace velocor-csi --reset-then-reuse-values
```

The controller reads its credentials when it starts. The chart restarts it when the credentials in
its values change; after changing a secret of your own (`auth.existingSecret`), restart it:

```bash
kubectl -n velocor-csi rollout restart deployment/velocor-csi-controller
```

#### Node authentication (optional)

Off by default: nodes get in by their initiator names. With `--set chap.enabled=true`, every node
logs in with one cluster-wide CHAP user and secret (CHAP over iSCSI, DH-HMAC-CHAP over NVMe/TCP
with keys derived from the same secret), and the appliance refuses hosts without it. The chart
makes the Secret (`velocor-csi-chap`, random secrets, kept across upgrades and on uninstall), or
give your own with `chap.existingSecret` (keys `VELOCOR_CHAP_USER`, `VELOCOR_CHAP_SECRET`, and for
mutual authentication `VELOCOR_CHAP_MUTUAL_USER`, `VELOCOR_CHAP_MUTUAL_SECRET`; restart the pods
after changing it). `chap.mutual=true` makes the appliance prove itself to the nodes too.

A node takes new settings (turned on or off, a new secret) only while no Velocor volume is
attached to it: an attached one would be cut off when it next reconnected. Until the node is
drained, attaching another volume there fails with an event saying so. Turning it on is easiest
before the first volume is attached; on a cluster in use, drain the nodes one at a time.

#### Node identities

Each node connects under its host's own names: the NVMe host NQN and host ID in
`/etc/nvme/hostnqn` and `/etc/nvme/hostid`, and the iSCSI initiator name in
`/etc/iscsi/initiatorname.iscsi`. The appliance's host list then shows the same names as the
host itself. The node plugin reports them in a ConfigMap (`velocor-node-<node>` in the driver's
namespace, removed along with its Node), and the controller registers them.

- **Missing files:** a node without these files, or with names the appliance can't accept, uses
  names made up from the node name for that protocol.
- **Shared names:** if two nodes report the same name (cloned machines), neither uses it. Both
  fall back to made-up names for that protocol, and each gets a `DuplicateHostIdentity` warning
  event on its ConfigMap (`kubectl get events -n <driver namespace>`).
- **Names registered by hand:** if a name already belongs to a host or initiator group that you
  registered on the appliance yourself, attaching to that node fails with a message naming it.
- **Upgrades:** a node with volumes attached keeps its current names until they detach, then
  moves.
- **Turning it off:** `--set node.identity=derived` uses the made-up names everywhere, as earlier
  versions did, and installs no ConfigMap permissions.
- **Other iSCSI users on the node:** with a made-up name the node plugin logs in through an
  open-iscsi iface of its own, `velocor-<hash>`. open-iscsi uses every iface on the host for a
  discovery or login without `-I`, so another iSCSI user on the node (another CSI driver, or
  `iscsiadm` by hand) can end up logged in through Velocor's iface, under Velocor's initiator
  name. With the host's own names Velocor uses the `default` iface and makes none, but a node
  that ran an earlier version, or runs with `node.identity=derived`, still has its iface. The
  driver never deletes it, because other sessions may use it. To check a node:

  ```bash
  iscsiadm -m iface                      # velocor-<hash> ifaces
  iscsiadm -m session -P 1 | grep -E 'Target:|Iface Name:'
  ```

  Once no session uses the iface (Velocor's volumes on that node have moved to the host's names,
  and no other driver's session shows it), remove its node records and then the iface:
  `iscsiadm -m node -I velocor-<hash> -o delete`, then `iscsiadm -m iface -I velocor-<hash> -o delete`.
  If another driver's session runs through it, leave it in place until that session has logged
  out; that driver's owners decide when.

Optionally, install the `VolumeSnapshotClass` and `VolumeGroupSnapshotClass`:

```bash
kubectl apply -f deploy/k8s/csi/volumesnapshotclass.yaml
kubectl apply -f deploy/k8s/csi/volumegroupsnapshotclass.yaml
```

Verify that the controller and node pods are running:

```bash
kubectl -n velocor-csi get pods -o wide
kubectl get storageclass
```

---

### 5. StorageClass Parameters

[deploy/k8s/csi/velocor-csi.yaml](deploy/k8s/csi/velocor-csi.yaml) installs two ready-to-use `StorageClass` resources (`velocor-nvme-tcp` and `velocor-iscsi`). You can also define custom `StorageClass` objects with the following parameters:

| Parameter | Values | Default | Description |
| :--- | :--- | :--- | :--- |
| `protocol` | `NVMEOF_TCP`, `ISCSI` | `NVMEOF_TCP` | SAN transport protocol used to export the volume to Kubernetes nodes. |
| `pool` | Pool ID or Pool Name | Auto-selected | Target Velocor storage pool. If omitted, selects the first online pool with sufficient free space. |
| `thin` | | | Ignored: volumes are always thin-provisioned. The shipped classes no longer set it. The Helm chart keeps it on classes an older chart created, because a StorageClass's parameters can't change. The static manifest can't do that: before re-applying it over an older install, delete the two classes (`kubectl delete storageclass velocor-nvme-tcp velocor-iscsi`). Existing volumes keep working. |
| `deletionProtection` | `true`, `false` | `false` | Creates the class's volumes, and clones made from them or their snapshots, with deletion protection: deleting a PV fails (the provisioner keeps retrying) until an administrator turns the protection off in Velocor. |
| `portals` | Portal names or IDs, comma-separated | The chart's `defaultPortals`, else the protocol's only portal | Portals the class's volumes are exported on, all of the class's protocol. See below. |
| `csi.storage.k8s.io/fstype` | `ext4`, `xfs` | `ext4` | Filesystem formatted onto mounted volumes by the CSI node plugin. |

**Choosing portals.** An appliance often has portals on more than one network, for example a
management network and one or two SAN networks. The driver never guesses which one Kubernetes
should use: if the appliance has more than one portal of a class's protocol, set `portals` on
the class (or `defaultPortals` in the Helm values, which covers every class without its own
list and may name portals of both protocols). Otherwise provisioning fails with a message
listing the portals. Portals that don't exist, or of the wrong protocol, are refused when a
volume is provisioned.

Each volume is exported on every listed portal, in the listed order:

- **NVMe/TCP:** nodes connect to every portal, and the kernel's native NVMe multipath (on by
  default on Fedora, RHEL and RHCOS) merges the paths into one device. With native multipath
  off, nodes use only the first portal that answers.
- **iSCSI:** on nodes that run multipathd (dm-multipath), nodes log in to every portal and use
  the multipath device. Without multipathd they log in to the first portal that answers, and
  the others are a fallback for the next attach.

A portal that is down when a volume is attached is skipped, and the volume is attached on the
paths it has (with iSCSI multipath, after waiting up to 30 s for the others). The node plugin
looks at its volumes every minute and connects a missing path once its portal answers again.
With iSCSI that needs multipathd: a volume whose StorageClass lists several portals is put on a
multipath map even when only one path answered, so the others can join it. Without multipath
(no multipathd, or native NVMe multipath off) a volume has one path and nothing is added.

**dm-multipath for iSCSI.** Turn multipathd on on the nodes: on Fedora and RHEL,
`mpathconf --enable --with_multipathd y`; on OpenShift, a MachineConfig that writes
`/etc/multipath.conf` and enables `multipathd.service` (ready-made ones, and what to check
first: [deploy/openshift/multipath](deploy/openshift/multipath/README.md)). Also make multipath
queue I/O while every path is down, as it is while the appliance restarts:

```
devices {
    device {
        vendor "LIO-ORG"
        product ".*"
        no_path_retry queue
    }
}
```

Without this, multipath's built-in setting for LIO targets fails I/O after about a minute with
no path: in the lab, a 90-second outage left the filesystem read-only. A single iSCSI session
(no multipath) waits for as long as the outage lasts: the CSI driver sets its
`replacement_timeout` to -1. With the setting, I/O waits for as long as the outage lasts (tested
up to 3 minutes), as with NVMe/TCP. It applies to every LIO-based target the node uses. When one
path dies, I/O stalls for about 15 s before multipath sends it down another path (NVMe/TCP:
about 8 s).

A volume keeps its class's list for its lifetime (Kubernetes doesn't let StorageClass
parameters change), while `defaultPortals` can be changed and applies at each volume's next
attach. A portal listening on every address (`0.0.0.0`) can't be used: nodes need an address
to connect to, so create a portal for each SAN address. The older `auth.portalOverride` value
(one `IP:port` for every volume) still works but is deprecated.

Example custom `StorageClass` pinning to a specific pool, exported on two SAN portals, with XFS:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: velocor-nvme-xfs
provisioner: csi.velocor.io
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  protocol: NVMEOF_TCP
  pool: flash-pool-0
  portals: san-a,san-b
  csi.storage.k8s.io/fstype: xfs
```

---

### 6. Usage Examples (PVC, Snapshots, Clones, Raw Block, Expansion)

#### Dynamic PVC & Pod Verification

A sample manifest is included at [deploy/k8s/csi/test-pvc-pod.yaml](deploy/k8s/csi/test-pvc-pod.yaml):

```bash
kubectl apply -f deploy/k8s/csi/test-pvc-pod.yaml
kubectl get pvc test-velocor-pvc
kubectl get pod test-velocor-pod
kubectl logs test-velocor-pod
```

#### Online Volume Expansion

Both `velocor-nvme-tcp` and `velocor-iscsi` have `allowVolumeExpansion: true` enabled. To grow an existing PVC:

```bash
kubectl patch pvc test-velocor-pvc -p '{"spec":{"resources":{"requests":{"storage":"5Gi"}}}}'
```

#### Creating a CoW `VolumeSnapshot`

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: test-velocor-snap
spec:
  volumeSnapshotClassName: velocor-snapshots
  source:
    persistentVolumeClaimName: test-velocor-pvc
```

#### Cloning a Volume from a Snapshot or PVC

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: cloned-velocor-pvc
spec:
  accessModes:
    - ReadWriteOnce
  storageClassName: velocor-nvme-tcp
  resources:
    requests:
      storage: 5Gi
  dataSource:
    name: test-velocor-snap
    kind: VolumeSnapshot
    apiGroup: snapshot.storage.k8s.io
```

---

## Documentation

- [Architecture Guide](docs/ARCHITECTURE.md) — Decoupled control/data planes, two-tier flash management, filter bdevs, snapshots, and unified API design.
- [Monitoring and Alerts](docs/monitoring.md) — Prometheus metrics, the shipped alert rules, and how to scrape the appliance.
- [Implementation Roadmap](docs/ROADMAP.md) — Phase-by-phase breakdown of completed subsystems.
- [QEMU/KVM 2-Node Lab Guide](hack/vm-lab/README.md) — Local virtualized SAN + initiator testing instructions.

---

## License

Velocor is licensed under the [Apache License 2.0](LICENSE).
