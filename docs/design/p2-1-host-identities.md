# Design: real host identities for CSI nodes (P2-1, second half)

Status: accepted, 2026-12-03. Tracks TODO P2-1. The first half (optional CHAP and DH-HMAC-CHAP)
is merged (#59).

## What happens today

The controller registers each Kubernetes node on the appliance under names made up from the
node name, and the node plugin connects under those same names:

| | Name used | Made by |
|---|---|---|
| NVMe host NQN | `nqn.2026-01.io.velocor:node:<node>` | `nodeHostNQN` |
| NVMe host ID | a UUID hashed from that NQN | `deterministicHostID` |
| iSCSI initiator | `iqn.2026-01.io.velocor:<node>` | `nodeInitiatorIQN`, through a dedicated open-iscsi iface |

The two sides agree without exchanging anything, which is why it was done this way. The
controller only learns a node's ID (its name), and the node plugin has no appliance credentials.

The drawbacks:

1. **Guessable.** Anyone on the SAN who knows a node's name knows the name it's admitted under.
   Since #59 this only matters without CHAP, and an NQN or IQN is never a secret anyway: both
   travel in the clear and show up in logs. CHAP is the control. Real identities are a
   correctness and operations fix, not a security one.
2. **Not the host's own.** On the appliance, a host's admins see names that appear nowhere on
   the host (`/etc/nvme/hostnqn`, `/etc/iscsi/initiatorname.iscsi`), so they can't match the
   two up. A host that also connects outside the CSI driver shows up as two different hosts.
3. **A second NVMe identity per host.** The kernel then holds two host NQNs. Tools that assume
   one (`nvme connect-all`, autoconnect, `nvme list-subsys`) see two.

Every lab node has its own identity (checked 2026-12-03, from the CSI node pods): the hostnqn
is the DMI product UUID (`nqn.2014-08.org.nvmexpress:uuid:<uuid>`), the IQN is
`iqn.1994-05.com.redhat:<random>`, and `/etc/nvme/hostid` matches the UUID, except on snoarm,
where it differs. Cloned VMs whose SMBIOS UUID was copied along with the disk share a hostnqn,
so duplicates have to be caught (see below).

## Constraints

- **The node can't tell the controller much.** In CSI the only node → controller channel is
  `NodeGetInfo`: a node ID of at most 256 bytes, plus topology segments. Segments become node
  labels (63 characters, no `:`), so they can't carry an NQN. A node name (up to 253 bytes) plus
  an NQN and an IQN (up to 223 bytes each) doesn't fit in a node ID. Changing the node ID of a
  node that has volumes attached also breaks their detach: the attacher sends the new ID, and
  the export is recorded under the old one.
- **The controller → node channel already exists.** `ControllerPublishVolume` returns a
  publish context, which the node gets in `NodeStageVolume` and saves with the staging data.
- **An identity can't change under attached volumes.** The ACL holds the old name. A session
  reconnecting under a new name (after an appliance restart, say) would be refused. This is
  the same rule as for credentials, and it gets the same handling: change it only while the
  node has no exports (`ensureGroupAuth`).
- **NVMe host NQN and host ID go together.** Linux refuses a connection that pairs a known
  host NQN with a different host ID. With the real NQN, the node must also send the real
  `/etc/nvme/hostid`, not a hashed one.
- **The driver doesn't use the Kubernetes API today** (no client-go), and the node plugin
  holds no appliance credentials. Both choices are deliberate.

## Proposal

### 1. The node reports its identity in a ConfigMap

At startup, before it registers with the kubelet, the node plugin:

- reads `/etc/nvme/hostnqn`, `/etc/nvme/hostid` and `/etc/iscsi/initiatorname.iscsi` (already
  mounted from the host). A missing or malformed file leaves that protocol on the derived name.
- writes them to ConfigMap `velocor-node-<node>` in the driver's namespace, labelled
  `csi.velocor.io/node-identity`. The ConfigMap is owned by its Node object, so it goes when
  the node is deleted.

It uses a small in-cluster REST client (service account token, cluster CA, `KUBERNETES_SERVICE_*`):
a GET and a PUT, not client-go. RBAC is a Role in the driver's namespace:

- node plugin: `configmaps` create, get and update;
- node plugin: `nodes` get (read-only, for the owner reference's UID);
- controller: `configmaps` get and list.

If the API can't be reached, the node retries for up to two minutes, then registers anyway and
keeps retrying in the background. Until the record is written, the controller uses derived
names, which is safe: see 3.

**Why not the alternatives.**
- *Node ID:* too small, and changing it breaks attached volumes (above).
- *Appliance credentials on every node:* gives every node a token that can change ACLs. The
  appliance can't tell which node is calling, so it gains nothing over a ConfigMap.
- *Node annotations:* `patch nodes` also lets a node plugin change labels and taints, which
  steer scheduling. That's far more than it needs.

### 2. The controller decides, and tells the node through the publish context

In `ensureNodeInitiatorGroup` (under the node's lock, as now), the controller:

1. reads `velocor-node-<node>` and works out the identity it wants: the reported one for each
   protocol, or the derived one where there's no report.
2. compares it with the node's host record on the appliance. If the record differs, it changes
   it only while the node has no exports. A node with exports keeps the names it has, and
   nothing is refused: the publish context tells it which names to use, so it moves once its
   volumes have detached. (Credentials can't work that way, because every node logs in with
   the one cluster-wide set.) A new API call, `PATCH /api/v1/hosts/{id}` (`host_nqn`,
   `initiator_iqn`, role CSI_PROVISIONER), changes a host in place. Until now hosts could only
   be created and deleted.
3. adds the names the appliance has *now* to the publish context: `host_nqn` and
   `initiator_iqn`. The host ID isn't needed there: with the derived NQN the node uses the
   hashed ID, as before, and with its own NQN it uses its own `/etc/nvme/hostid`.

The node connects with what the publish context says:

- If the publish context has no identity (from an older controller), the node falls back to
  the derived names, as today.
- If it names an identity the node doesn't have (a stale report), staging fails with a clear
  message instead of connecting under someone else's name.
- Unstage needs no identity: it works from the target IQN or NQN saved at staging time.

So the controller is the only one that decides, and the node never has to guess what the
appliance has. Upgrades need no flag day: a node with volumes attached keeps its derived names
until it's drained, and an older node plugin under a newer controller keeps working. The node
plugin reads the host's files in both modes, so a switch back to `derived` works the same way.

### 3. Duplicates and conflicts are refused, not merged

- **Two nodes report the same hostnqn or IQN** (cloned VMs). Neither gets it: which one came
  first can't be told reliably. Each uses the derived name for that protocol, and gets a
  warning event on its identity ConfigMap, in the driver's namespace, naming the
  other node and the fix: give the clone its own identity, or set
  `node.identity: derived`.
- **Another node's host on the appliance still has the name** (a node renamed or rebuilt, whose
  old host wasn't deleted). Handled like a duplicate: derived name, warning event.
- **The name already belongs to a host or group on the appliance that the driver didn't
  create** (an admin registered the same machine by hand). The controller refuses, with
  FailedPrecondition, rather than adopting a host that someone else manages. Adopting it would
  also run into the rule that a host with NVMe keys can be in only one group.

### 4. Chart setting

`node.identity: host | derived`, default `host`: new installs get real
names, and upgraded clusters move over node by node as nodes drain. `derived` keeps today's
behaviour and needs no RBAC beyond today's: the Role isn't installed and the node doesn't
write a ConfigMap.

### 5. iSCSI details

With derived names the node keeps logging in through a dedicated iface (named from a hash of
the initiator name, with `iface.initiatorname` set), so the host's global
`/etc/iscsi/initiatorname.iscsi` is never written. With the host's own IQN it logs in through
the host's `default` iface, which already has that name. A dedicated iface with the same name
would be worse than useless: open-iscsi discovery and login without `-I` use every iface on the
host, so other iSCSI users on the node would log in through both and get two disks for one LUN.
The lab test found exactly that kind of leak with the derived iface; the README ("Node
identities") says how to find and remove a leftover one. CHAP settings live in the node record
(#59), per target, portal and iface, so they work with either.

## What this doesn't cover

- **Proving which node is calling.** Any node plugin could write another node's ConfigMap.
  This adds no exposure: a compromised node plugin is already root on its host, holds the
  cluster's shared CHAP secret, and can send any NQN. Per-node CHAP secrets would close that
  gap, and are a later step if wanted.
- **Hosts outside Kubernetes.** Admins register those with their real names already
  (README, "Say which hosts may connect").

## Tests

- **Unit tests:**
  - the identity file parsers;
  - the REST client against an httptest API server;
  - the controller's decision table (no report; report; change with and without exports;
    duplicate; foreign host);
  - the node's use of the publish context (present, absent, not its own);
  - `PATCH /api/v1/hosts`.
- **Kernel integration test** (lab VM): connect with a real-style host NQN and host ID pair;
  check that a mismatched pair is refused, as Linux does.
- **Clusters (NVW, snoarm):**
  - upgrade with volumes attached: they keep working and keep their derived names;
  - drain one node: it moves to its real names, checked on the appliance and in its ACLs;
  - CHAP on and off with real names;
  - `derived` mode;
  - a forged duplicate report (a test ConfigMap copying another node's hostnqn) is refused;
  - an appliance reboot with real-name sessions attached.

## Decisions (2026-12-03)

1. `node.identity` defaults to `host`. Upgraded clusters move node by node as nodes drain.
2. A duplicate falls back to the derived name for that protocol, with a warning event. The
   event is on the node's identity ConfigMap, because an event on a Node has to go in
   `default`, and the driver stays in its own namespace. It doesn't block the node.
