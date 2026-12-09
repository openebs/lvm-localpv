# Volume Placement

The LVM LocalPV driver normally packs volumes onto the available volume groups (VGs)
by filling the least-free VG first. That behavior is unchanged for PVCs that do not use
placement. Volume placement lets you override the VG choice per PVC: several PVCs can
form a **placement group** and ask the driver to keep their volumes together on the
same VG, or to spread them over different VGs.

Placement is declared with two required PVC annotations and an optional node-pinning
annotation instead of a StorageClass parameter because the strategy differs from one
PVC to the next. A single application may want its data volumes on separate disks while
keeping a log volume next to its data, and both claims can use the same StorageClass.
This is the first configuration channel in this project that is set on the PVC rather
than in the StorageClass.

The strategy controls **which VG on a node** is used. By default, node selection is
unchanged and is still controlled by the existing StorageClass `scheduler` parameter
and topology. Placement filters and orders the eligible VGs on the selected node; the
optional node-pinning annotation can additionally restrict a group to one node.

### Local PV scheduling semantics

LVM LocalPV volumes are node-local: a volume is created in a VG on a specific node, and
the pod using it can only be scheduled to that node. Node selection is therefore a pod
scheduling concern, not a storage one:

- Multiple volumes of one pod are always on the same node.
- A StatefulSet that wants single-node multi-disk can pin its pods with
  nodeSelector/affinity; the provisioner then creates all its volumes on that node
  (WaitForFirstConsumer).
- Without node pinning, placement only decides which VG on the already-chosen node.

With `WaitForFirstConsumer`, Kubernetes chooses the pod's node before provisioning and
passes that topology to the CSI controller, so same-pod claims already use the same
node. With `Immediate` binding, the CSI controller chooses a node and provisions each
claim before the pod is scheduled, so same-group claims can otherwise land on different
nodes. Set `openebs.io/node-pinning: "true"` on the group's claims to make every
subsequent claim use the owner node of the group's first existing volume. The first
volume is not restricted. The controller uses a direct API lookup rather than its
informer cache and serializes same-group `CreateVolume` calls through creation of the
`LVMVolume` resource. Thus a just-created first volume is immediately visible to the
next claim, and concurrent first claims cannot independently choose different nodes.
If an older group already has volumes on multiple nodes, the earliest volume by
creation timestamp (with UID as the tie-breaker) supplies the pinning owner.

If the pinned node has no eligible VG or insufficient capacity, provisioning fails
with `ResourceExhausted` instead of falling back to another node. The annotation is
optional and defaults to off.

Pre-provisioned (static) PVs carry their own `nodeAffinity` (set at provision time or by
the administrator), which the scheduler honours; placement does not apply to them.

## Prerequisites

### One disk per volume group

The driver can only see VGs, not the physical disk behind a VG. Placement therefore
separates VGs; it cannot separate disks inside one VG. To get physical disk isolation,
create one VG per disk:

```bash
pvcreate /dev/sdb && vgcreate lvmpv-s0 /dev/sdb
pvcreate /dev/sdc && vgcreate lvmpv-s1 /dev/sdc
pvcreate /dev/sdd && vgcreate lvmpv-s2 /dev/sdd
```

Two VGs on one disk, or one VG spanning several disks, breaks the isolation guarantee:
two volumes placed on different VGs may still share a physical disk.

### PVC metadata on the provisioner

The controller reads the annotations from the PVC, which requires the
external-provisioner to pass the PVC name and namespace in the `CreateVolume`
request. This is enabled with `--extra-create-metadata`. The flag is already set in
the shipped YAML and Helm manifests.

If you run a customized provisioner without the flag, the request carries no PVC
identity. Placement annotations are then ignored, the volume is provisioned exactly as
before, and the driver logs a warning mentioning `--extra-create-metadata`.

## Annotations

To enable placement on a PVC, both annotations must be present:

| Annotation | Required | Value |
| --- | --- | --- |
| `openebs.io/placement-group` | Yes | Group name. DNS-1123 label: lowercase letters, digits and `-`, must start and end with a letter or digit, at most 63 characters (`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`). |
| `openebs.io/placement-policy` | Yes | One of `affinity-required`, `affinity-preferred`, `anti-affinity-required`, `anti-affinity-preferred`. Case-sensitive. |
| `openebs.io/node-pinning` | No (default off) | `true` or `false`, case-insensitive. Requires both placement annotations. When `true`, later group volumes are restricted to the first existing group volume's node. |

A PVC with neither placement annotation keeps the existing least-free order; the
placement ordering described below applies only to PVCs that set both annotations. A
PVC with only one of the two required annotations, node-pinning without the required
pair, or an empty or invalid value is rejected with `InvalidArgument` and stays Pending
until the PVC is fixed.

Groups are isolated per namespace. The driver keys a group by
`<pvc-namespace>/<group>`, so `default/rustfs-a` and `team-b/rustfs-a` are two
independent groups even though the name is the same.

Use separate group names when you want independent placement scopes. For example,
`rustfs-a-data` and `rustfs-a-wal` let data volumes spread over disks and log volumes
spread over disks independently. To place a volume next to an existing member, give it
the **same** group and an affinity policy.

The declaration is frozen into the `LVMVolume` resource when the volume is provisioned.
Editing the PVC annotations later does not move or re-place an existing volume. To
change the group, policy, or node-pinning setting, delete and re-create the PVC and its
volume.

## Policies

| Policy | VG selection | When it cannot be satisfied |
| --- | --- | --- |
| `affinity-required` | Only VGs that already host a same-group peer volume **on the same node**. | No candidate: the volume is marked Failed with `ResourceExhausted`, the controller reschedules it, and the PVC stays Pending. |
| `affinity-preferred` | Prefer VGs that host a same-group peer on the same node; otherwise any eligible VG. | Never fails because of placement. |
| `anti-affinity-required` | Only VGs with no same-group peer volume. | No candidate: the volume is marked Failed with `ResourceExhausted`, the controller reschedules it, and the PVC stays Pending while the provisioner backs off. |
| `anti-affinity-preferred` | Prefer the VG with the fewest same-group peers; otherwise any eligible VG. | Never fails because of placement. |

A "peer" is a volume in the same group that has already picked a VG. Volumes still
Pending or already Failed still count if their VG is set, because the logical volume
may already exist on disk. For the anti-affinity policies, a group member on another
node does not occupy a VG on this node: VG names are node-local, so it never blocks a
local VG.

### The first volume

The first volume of a group has no peer to be affine or anti-affine to. All four
policies therefore place it on any eligible VG, ordered by most free space. This
degradation applies **only** when the group has no members anywhere: no volume on any
node, and no peer waiting to be assigned a VG.

This ordering is specific to the placement path. With no placement annotations the
driver keeps the least-free order described above; once placement is active, first
volumes and ties between equally scored VGs prefer the VG with the most free space.

One exception applies to the anti-affinity policies: a group whose volumes have all
been deleted still has tombstones for 24 hours. `anti-affinity-required` keeps those
VGs excluded, while `anti-affinity-preferred` only deprioritizes them (it scores them
last but can still use them when no better VG exists). See
[Limitations](#limitations).

`affinity-required` is stricter once the group has members. If the group has peers only
on other nodes, the policy deliberately does not fall back to "any VG" on a peer-less
node, because that would silently break the affinity guarantee. Provisioning on that
node fails with `ResourceExhausted`; the controller reschedules the volume, and the PVC
stays Pending until it can be created next to a peer.

### Peers that have not picked a VG yet

If a same-group volume on the same node exists but has not selected a VG yet,
provisioning waits and retries instead of guessing. This applies to every policy. The
wait is visible as a Pending PVC and a retrying provisioner, not as a Failed volume.

## Example

### StorageClass

One StorageClass serves every policy. Only the PVC annotations change:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lvm-localpv
provisioner: local.csi.openebs.io
volumeBindingMode: WaitForFirstConsumer
parameters:
  vgpattern: "^lvmpv-s[0-9]+$"
```

The `vgpattern` parameter (lowercase) selects which VGs are eligible, exactly as it
does without placement. Placement never considers a VG that does not match the pattern
or does not have enough free space.

### PVCs

Two PVCs from the same StorageClass with different strategies:

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: rustfs-a-data-0
  annotations:
    openebs.io/placement-group: rustfs-a
    openebs.io/placement-policy: anti-affinity-required
spec:
  storageClassName: lvm-localpv
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 100Gi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: rustfs-a-wal-0
  annotations:
    openebs.io/placement-group: rustfs-a
    openebs.io/placement-policy: affinity-required
spec:
  storageClassName: lvm-localpv
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 20Gi
```

The second claim joins the `rustfs-a` group and is placed on a VG that already hosts a
data volume from the group, provided both volumes are on the same node. When several
VGs host peers, the one with the most free space is chosen. If the WAL claim should
have its own placement scope instead, give it a different group name such as
`rustfs-a-wal`.

### StatefulSet

For a StatefulSet, put the annotations on the `volumeClaimTemplates` metadata. The
annotations are copied to every PVC created from the template:

```yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: rustfs-a
spec:
  serviceName: rustfs-a
  replicas: 3
  selector:
    matchLabels:
      app: rustfs-a
  template:
    metadata:
      labels:
        app: rustfs-a
    spec:
      containers:
        - name: rustfs
          image: rustfs/rustfs:latest
          volumeMounts:
            - name: data
              mountPath: /data
  volumeClaimTemplates:
    - metadata:
        name: data
        annotations:
          openebs.io/placement-group: rustfs-a
          openebs.io/placement-policy: anti-affinity-required
      spec:
        storageClassName: lvm-localpv
        accessModes: [ReadWriteOnce]
        resources:
          requests:
            storage: 100Gi
```

With three replicas and `anti-affinity-required`, volumes created on the same node
land on different VGs. Anti-affinity is enforced per node: VG names are node-local, so
a replica on another node does not contend for the same VG. If the scheduler places all
three replicas on one node that has only two eligible VGs, the third claim stays
Pending until another VG is added or the replica is scheduled to another node; on a
multi-node cluster, replicas may land on different nodes and use the same VG name.
That is the intended behavior, not a bug.

## Verification

Inspect the placement that was frozen into the `LVMVolume` resources. They live in the
driver namespace, `openebs` by default; adjust `-n` if you installed the driver
elsewhere:

```bash
kubectl -n openebs get lvmvolume \
  -o custom-columns=NAME:.metadata.name,VG:.spec.volGroup,NODE:.spec.ownerNodeID,GROUP:.spec.placement.group,POLICY:.spec.placement.policy
```

A group with `anti-affinity-required` should show a different `VG` for every volume on
the same node. A group with `affinity-required` should show the same `VG` as its peers
on that node.

To see why a claim is Pending, check the claim and the failed volume:

```bash
kubectl describe pvc rustfs-a-data-3
kubectl -n openebs get lvmvolume <volume-name> -o yaml
```

The failed `LVMVolume` carries a status error such as:

```text
no volume group satisfies placement policy "anti-affinity-required" for group "rustfs-a" on node worker-2
```

## Common mistakes

| Mistake | Result |
| --- | --- |
| Putting the annotations on the Pod, the Pod template, or the PV. | No effect. Placement is read from the PVC only. For a StatefulSet, use `volumeClaimTemplates[].metadata.annotations`. |
| Setting only one of the two annotations. | `InvalidArgument`; the PVC stays Pending. |
| Using an uppercase or underscore group name, or a name longer than 63 characters. | `InvalidArgument`; the PVC stays Pending. |
| Creating a separate StorageClass per policy. | Unnecessary. One StorageClass serves all four policies. |
| Expecting disk isolation while running several disks in one VG. | Not guaranteed. Use one disk per VG. |
| Requesting more replicas than there are eligible VGs on the same node with `anti-affinity-required`. | Anti-affinity is enforced per node, so the extra PVCs stay Pending only while their replicas land on that node; add VGs, use `anti-affinity-preferred`, or let the scheduler spread the replicas across nodes. |
| Editing the annotations on an existing PVC to change placement. | No effect. The declaration is frozen at provisioning; delete and re-create the PVC. |
| Running a custom provisioner without `--extra-create-metadata`. | The annotations are ignored and a warning is logged. |

## Limitations

- **Concurrency is best effort.** On a single node agent, creation of volumes in the
  same group is serialized by a per-group lock that covers VG selection through LVM
  volume creation. Across node agents, and while the informer cache is catching up,
  placement is not a hard guarantee. Two volumes created at the same time on different
  nodes, or before a peer becomes visible, may not produce the ideal distribution.
  Placement is designed to converge through retries and tombstones, not to promise
  strict anti-affinity under concurrent creation.
- **Deleted volumes leave a 24-hour tombstone.** When a volume is deleted, its VG is
  remembered for 24 hours and counts as occupied for the two anti-affinity policies.
  This prevents a replacement volume from immediately reusing the just-freed VG.
  A practical consequence: if a group has N volumes on a node with exactly N eligible
  VGs, deleting one volume and creating a replacement with `anti-affinity-required`
  leaves the replacement Pending until the tombstone expires, because every VG on that
  node is either occupied or tombstoned (the controller may retry it on another node
  that still has a free VG). To recover sooner, add another VG/disk, wait for the
  24-hour expiry, or use `anti-affinity-preferred` for the replacement (it can reuse
  the freed VG). Tombstones never affect the affinity policies.
- **Placement memory is in-memory per node agent.** Reservations for volumes that are
  about to be created and tombstones for deleted volumes live in the node agent's
  memory. They are lost when the agent restarts. A volume deleted while its node agent
  was down, or force-deleted after the node was lost, is never recorded as a tombstone.
  Live peers always come from the informer cache, so losing this memory only weakens
  anti-affinity for recently deleted volumes and the cache-lag guard used while a
  volume is being created; it does not affect existing volumes.
- **Snapshot restores do not choose a VG.** A restored volume inherits the source
  volume's group, policy, and node-pinning setting, re-homed into the target PVC
  namespace, but its VG and node are fixed to the snapshot's source VG and owner node
  by the thin restore constraint. The policy is not used to pick a different VG for the
  restored volume. If the target PVC also declares placement, its group, policy, and
  node-pinning setting must match the source; an explicit conflict is rejected with
  `InvalidArgument`. To inherit the source declaration, omit the target's placement
  annotations. If the source volume has no placement, a declaration on the target PVC
  is used as-is.

  When the effective restore placement has node pinning enabled, the controller checks
  the target namespace's group with the same direct API lookup used for ordinary
  creates. An empty group may accept the restore on the snapshot's node. If any
  existing group volume has a different owner node, the restore is rejected with
  `InvalidArgument` before a new `LVMVolume` is created, because moving it to the
  group's pinned node would violate the thin restore constraint. Volumes in the source
  namespace's group do not constrain a cross-namespace restore; only the re-homed
  target group is checked.
- **Placement is frozen at provisioning time.** Group, policy, and node pinning cannot
  be changed on a bound volume. Change them by deleting and re-creating the PVC.
- **Placement is VG-level.** It cannot distinguish two VGs that share a physical disk,
  or two volumes in the same VG. One disk per VG is an operational requirement, not
  something the driver can verify.

## Upgrading and mixed versions

Volume placement adds new fields to the `LVMVolume` CRD, and the node agents enforce
the policy. Upgrade in this order:

1. Apply the new CRDs.
2. Roll **all** controller and node agent pods so that every component runs the new
   version.
3. Only then start using the placement annotations.

Do not use placement on a cluster with mixed versions. Older components, both node
agents and controllers, may ignore placement and can erase `spec.placement` when they
update the whole `LVMVolume` object. A downgrade stops enforcement of the policy for
new volumes. Existing volumes keep the placement recorded in their `LVMVolume`
resource, but it is no longer honored.

## Security model

Placement is controlled by whoever can write the PVC. There is no separate RBAC rule
for these annotations: a user who may create PVCs can choose any group and policy. In a
multi-tenant cluster:

- Restrict the two `openebs.io/placement-*` annotations and
  `openebs.io/node-pinning` with an admission policy if tenants should not choose their
  own placement.
- Use PVC count and capacity quotas to bound how much storage a tenant can consume
  through affinity or anti-affinity choices.
- Treat placement as a scheduling hint for isolation between workloads, not as a
  security boundary.

For hard tenant isolation, use separate StorageClasses with disjoint `vgpattern`
values and grant each tenant access only to its own StorageClass. Placement alone does
not isolate tenants from each other.
