# dm-multipath on OpenShift nodes

With dm-multipath on a node, the Velocor CSI driver logs in to each iSCSI volume through every
portal of its StorageClass and uses the multipath device. I/O then carries on when one SAN path
fails: it stalls for about 15 s, then continues on the other path. Without dm-multipath, iSCSI
volumes use one session. NVMe/TCP volumes don't need any of this: the kernel's native NVMe
multipath already uses every portal. Background and test results are in the main
[README](../../../README.md#5-storageclass-parameters) under "dm-multipath for iSCSI".

These MachineConfigs install [multipath.conf](multipath.conf) as `/etc/multipath.conf` and
enable `multipathd.service`:

| File | Machine config pool | For |
|---|---|---|
| [99-master-velocor-multipath.yaml](99-master-velocor-multipath.yaml) | `master` | Single-node and compact (three-node) clusters, where the control-plane nodes run workloads |
| [99-worker-velocor-multipath.yaml](99-worker-velocor-multipath.yaml) | `worker` | Clusters with separate worker nodes |

Apply the one for every pool whose nodes run pods with Velocor iSCSI volumes. Custom pools
(for example `infra`) need a copy with that role in `metadata.name` and in the
`machineconfiguration.openshift.io/role` label.

## Before you apply

- **The nodes reboot.** The Machine Config Operator applies the change one node at a time and
  drains each node first. A single-node cluster isn't drained and is unavailable while its node
  reboots; its pods start again afterwards, and their iSCSI volumes then use every portal.
- **Check for an existing `/etc/multipath.conf`.** A node installed with multipath on its boot
  disk (the `rd.multipath` kernel argument), or another MachineConfig, may already manage this
  file. Merge the `devices` section of [multipath.conf](multipath.conf) into that configuration
  instead of applying these MachineConfigs, as two MachineConfigs that write the same file
  conflict.
- **Other storage on the nodes.** `find_multipaths on` leaves disks that have only one path alone,
  so local disks and single-session iSCSI volumes of other drivers are untouched. The `LIO-ORG`
  device section also applies to other LIO-based iSCSI targets the nodes use: their paths are
  grouped by ALUA priority, and with every path down their I/O waits instead of failing.

## Apply and check

```bash
oc apply -f deploy/openshift/multipath/99-master-velocor-multipath.yaml   # or 99-worker-...
oc get mcp -w      # wait until UPDATED is True and UPDATING is False for the pool
oc debug node/<node> -- chroot /host systemctl is-active multipathd   # "active"
```

Volumes attached before the change keep their single session until they are next attached, for
example when their pod moves to another node. Newly attached volumes use every portal. To check
a volume on a node, run `multipath -ll`: it lists one map per volume, with a path per portal.

## Other distributions

On Fedora or RHEL nodes outside OpenShift, copy [multipath.conf](multipath.conf) to
`/etc/multipath.conf` and run `systemctl enable --now multipathd`. If the node already has a
configuration, add the `devices` section to it instead.

## Regenerating

The YAML files are generated from their Butane sources (`*.bu`) and `multipath.conf`. After
changing either, run `hack/gen-multipath-machineconfigs.sh` (needs
[butane](https://coreos.github.io/butane/)).
