## StorageClass Parameters Conformance matrix

Following matrix shows standard storageclass parameters for lvm-localpv

### Standard StorageClass Parameters

<table>
  <tr>
    <th> Parameter </th>
    <th colspan=2> Values </th>
    <th> Development Status </th>
    <th> E2E Coverage </th>
  </tr>

  <tr>
    <td rowspan=2> <a href="#allowvolumeexpansion-optional"> allowVolumeExpansion </a> </td>
    <td> true </td>
    <td></td>
    <td> Supported </td>
    <td rowspan=2> <a href="https://github.com/openebs/lvm-localpv/tree/HEAD/e2e-tests/experiments/functional/lvm-volume-resize#about-this-experiment"> Yes </a> <br><i> (Test coverage exist for ext4 & xfs) </i></br> </td>
  </tr>
  <tr>
    <td> false </td>
    <td></td>
    <td> Supported </td>
  </tr>

  <tr>
    <td> <a href="#mountoptions-optional"> MountOptions </a> </td>
    <td> Options supported by filesystem </td>
    <td></td>
    <td> Supported </td>
    <td> Pending </td>
  </tr>

  <tr>
    <td rowspan=2> <a href="#volumebindingmode-optional"> VolumeBindingMode </a> </td>
    <td> Immediate </td>
    <td></td>
    <td> Supported </td>
    <td rowspan=2> <a href="https://github.com/openebs/lvm-localpv/tree/HEAD/e2e-tests/experiments/functional/lvmpv-custom-topology#readme"> Yes  </a> </td>
  </tr>
  <tr>
    <td> WaitForFirstConsumer </td>
    <td></td>
    <td> Supported </td>
  </tr>

  <tr>
    <td rowspan=2> <a href="#reclaim-policy-optional"> Reclaim Policy </a> </td>
    <td>  Retain </td>
    <td></td>
    <td> Supported </td>
    <td rowspan=2> <a href="https://github.com/openebs/lvm-localpv/blob/HEAD/e2e-tests/apps/percona/deployers/run_e2e_test.yml"> Yes </a> <br> <i> (Test coverage exist for Delete reclaim policy) </i> </br> </td>
  </tr>
  <tr>
    <td> Delete </td>
    <td></td>
    <td> Supported </td>
  </tr>

  <tr>
    <td> <a href="#storageclass-with-custom-node-labels"> allowedTopologies </a> </td>
    <td> - </td>
    <td></td>
    <td> Supported </td>
    <td> <a href="https://github.com/openebs/lvm-localpv/tree/HEAD/e2e-tests/experiments/functional/lvmpv-custom-topology#readme"> Yes </a> </td>
  </tr>

  <tr>
    <td rowspan=6> Parameters </td>
    <td> <a href="https://kubernetes-csi.github.io/docs/secrets-and-credentials-storage-class.html#examples"> Passing Secrets </td>
    <td></td>
    <td> No Use Case </td>
    <td> NA </td>
  </tr>
  <tr>
    <td rowspan=5> <a href="#fstype-optional"> fsType </a> </td>
    <td>ext2</td>
    <td rowspan=5> Supported </td>
    <td rowspan=5> <a href="https://github.com/openebs/lvm-localpv/tree/HEAD/e2e-tests/experiments/functional/lvm-controller-high-availability#readme"> Yes </a> <br> <i> (Test coverage exist for ext4 & xfs) </i></br> </td>
  </tr>
  <tr> <td> ext3 </td> </tr>
  <tr> <td> ext4 </td> </tr>
  <tr> <td> xfs </td> </tr>
  <tr> <td> btrfs </td> </tr>
</table>

### LVM Supported StorageClass Parameters

<table>
  <tr>
    <th> Parameter </th>
    <th colspan=2> Values </th>
    <th> Development Status </th>
    <th> E2E Coverage </th>
  </tr>

  <tr>
    <td rowspan=6> Parameters </td>
    <td> <a href="#shared-optional"> shared </td>
    <td> yes </td>
    <td> Supported </td>
    <td> <a href="https://github.com/openebs/lvm-localpv/tree/HEAD/e2e-tests/experiments/functional/lvmpv-shared-mount#readme"> Yes </a> </td>
  </tr>

  <tr>
    <td> <a href="#vgpattern-must-parameter-if-volgroup-is-not-provided-otherwise-optional"> vgpattern </td>
    <td> Regular expression of volume group name </td>
    <td> Supported </td>
    <td> Pending </td>
  </tr>

  <tr>
    <td> <a href="#volgroup-must-parameter-if-vgpattern-is-not-provided-otherwise-optional"> volgroup </td>
    <td> Name of volume group </td>
    <td> Supported </td>
    <td> <a href="https://github.com/openebs/lvm-localpv/blob/HEAD/e2e-tests/experiments/lvm-localpv-provisioner/openebs-lvmsc.j2"> Yes </a> </td>
  </tr>

  <tr>
    <td> <a href="#thinprovision-optional"> thinProvision </td>
    <td> yes </td>
    <td> Supported </td>
    <td> Pending </td>
  </tr>

  <tr>
    <td> <a href="https://github.com/openebs/lvm-localpv/blob/HEAD/docs/thin_provision.md#using-an-existing-thin-pool"> thinPoolName </td>
    <td> yes </td>
    <td> Supported </td>
    <td> Pending </td>
  </tr>

  <tr>
    <td> <a href="#wipeondelete-optional"> wipeOnDelete </td>
    <td> none, discard, zero </td>
    <td> Supported </td>
    <td> Pending </td>
  </tr>

  <tr>
    <td> <a href="#formatoptions-optional"> formatOptions </td>
    <td> yes </td>
    <td> Supported </td>
    <td> Yes (Only `ext4`) </td>
  </tr>

</table>


## StorageClass Options

### AllowVolumeExpansion (Optional)

Users can expand the volumes only when `allowVolumeExpansion` field is set to true in storageclass. If a field is unspecified, then volume expansion is not supported. For more information about expansion workflow click [here](https://github.com/openebs/lvm-localpv/blob/HEAD/design/lvm/resize_workflow.md#lvm-localpv-volume-expansion).
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: openebs-lvm
allowVolumeExpansion: true     ## If set to true then dynamically it allows expansion of volume
provisioner: local.csi.openebs.io
parameters:
  storage: "lvm"
  vgpattern: "lvmvg.*"
```

### MountOptions (Optional)

Volumes that are provisioned via LocalPV-LVM will use the mount options specified in storageclass during volume mounting time inside an application. If a field is unspecified/specified, `-o default` option will be added to mount the volume. For more information about mount options workflow click [here](../design/lvm/storageclass-parameters/mount_options.md).

**Note**: Mount options are not validated. If mount options are invalid, then volume mount fails.
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: openebs-lvm
provisioner: local.csi.openebs.io
parameters:
  storage: "lvm"
  vgpattern: "lvmvg.*"
mountOptions:    ## Various mount options of volume can be specified here
  - debug
```

### Parameters

LocalPV-LVM storageclass supports various parameters for different use cases. Following are the supported parameters

- #### FsType (Optional)

  Admin can specify filesystem in storageclass. LocalPV-LVM CSI-Driver will format block device with specified filesystem and mount in application pod. If fsType is not specified defaults to `ext4` filesystem. For more information about filesystem type workflow click [here](../design/lvm/storageclass-parameters/fs_type.md).
  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: StorageClass
  metadata:
    name: openebs-lvm
  allowVolumeExpansion: true
  provisioner: local.csi.openebs.io
  parameters:
    storage: "lvm"
    vgpattern: "lvmvg.*"
    fsType: xfs               ## Supported filesystems are ext2, ext3, ext4, xfs & btrfs
  ```

- #### Shared (Optional)

  lvm-localpv volume mount point can be shared among the multiple pods on the same node. Applications that can share the volume can set value of `shared` parameter to yes defaults to no. For more information about workflow of share volume click [here](../design/lvm/storageclass-parameters/shared.md).
  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: StorageClass
  metadata:
    name: nvme-lvmsc
  allowVolumeExpansion: true
  provisioner: local.csi.openebs.io
  parameters:
    volgroup: "lvmvg"
    shared: "yes"             ## Parameter that states volume can be shared among multiple pods
  ```

- #### vgpattern (*must* parameter if volgroup is not provided, otherwise optional)

  vgpattern specifies the regular expression for the volume groups on node from which the volumes can be created. The *vgpattern* is the must argument if `volgroup` parameter is not provided in the storageclass. Here, in this case the driver will pick the volume groups matching the vgpattern with enough free capacity to accommodate the volume and will use the one with the least free space that can still accommodate the volume (bin-packing), so that larger volume groups stay available for larger volumes. This ordering applies to the volume groups within the chosen node. Choosing the node works the other way round: with `volumeBindingMode: Immediate`, the default `SpaceWeighted` scheduler picks the node whose matching volume group has the most free space. With `WaitForFirstConsumer`, the node is the one the pod was scheduled to. More information about vgpattern workflow
  is available [here](../design/lvm/storageclass-parameters/vg_pattern.md).

  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: StorageClass
  metadata:
    name: openebs-lvm
  provisioner: local.csi.openebs.io
  parameters:
    storage: "lvm"
    vgpattern: "lvmvg.*"     ## vgpattern specifies pattern of lvm volume group name
  ```

  if `volgroup` and `vgpattern` both the paramaters are defined in the storageclass then `volgroup` will get higher priority and the driver will use that to provision to the volume.

  **Note:** Please note that either volgroup or vgpattern should be present in the storageclass parameters to make the provisioning successful.

- #### volgroup (*must* parameter if vgpattern is not provided, otherwise optional)

  volgroup specifies the name of the volume group on nodes from which the volumes will be created. The *volgroup* is the must argument if `vgpattern` is not provided in the storageclass.

  **Note**: Recommended to use vgpattern since volumegroup will be depricated in future.

  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: StorageClass
  metadata:
    name: openebs-lvm
  provisioner: local.csi.openebs.io
  parameters:
    storage: "lvm"
    volgroup: "lvmvg"       ## volgroup specifies name of lvm volume group
  ```

- #### thinProvision (Optional)

  For creating thin-provisioned volume, use thinProvision parameter in storage class. It's allowed values are: "yes" and "no". If we don't set thinProvision parameter by default it's value will be `no` and it will work as thick provisioned volumes. More details about thinProvisioned workflow is available [here](../design/lvm/storageclass-parameters/thin_provision.md). Thick volumes are not cleared when they are deleted, see [data of deleted volumes](raw-block-volume.md#data-of-deleted-volumes) before you share a volume group between tenants.

  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: StorageClass
  metadata:
    name: openebs-lvm
  provisioner: local.csi.openebs.io
  parameters:
    storage: "lvm"
    volgroup: "lvmvg"
    thinProvision: "yes"      ## Parameter that enables thinprovisioning
  ```
  Before creating thin provision volume, make ensure that required thin provisioning kernel module `dm_thin_pool` is loaded on all the nodes.

  To verify if the modules are loaded, run:
  ```sh
  $ lsmod | grep dm_thin_pool
  ```

  If modules are not loaded, then execute the following command to load the modules:
  ```sh
  $ modprobe dm_thin_pool
  ```

- #### wipeOnDelete (Optional)

  A thick volume keeps its data blocks when it is deleted, and a volume created later on the same extents can read them through a `volumeMode: Block` claim. Use the wipeOnDelete parameter to clear a thick volume when it is deleted. Its allowed values are:

  - `none`: the default, the blocks are not cleared.
  - `discard`: `lvremove` discards the blocks of the volume. This is fast, but it clears the data only on devices that return zeroes after a discard. Check that for your devices before you rely on it.
  - `zero`: the driver zeroes the volume with `blkdiscard -z` before it removes it. This works on every device, and it takes as long as writing the whole volume on devices that have no fast way to write zeroes.

  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: StorageClass
  metadata:
    name: openebs-lvm
  provisioner: local.csi.openebs.io
  parameters:
    storage: "lvm"
    volgroup: "lvmvg"
    wipeOnDelete: "zero"      ## Parameter that clears the volume when it is deleted
  ```

  The storage class parameter applies to the volumes created after it is set. It can't be combined with `thinProvision: "yes"`, a thin volume gives its blocks back to the thin pool.

  To set or change wipeOnDelete on an existing volume, use a VolumeAttributesClass with the same parameter and set its name in `volumeAttributesClassName` of the claim. The VolumeAttributesClass value overrides the storage class value for that volume.

  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: VolumeAttributesClass
  metadata:
    name: openebs-lvm-zero
  driverName: local.csi.openebs.io
  parameters:
    wipeOnDelete: "zero"
  ```

  A snapshot of a thick volume keeps the old blocks of the volume on its own extents, so a snapshot takes the wipeOnDelete value of its volume and is cleared in the same way when it is deleted. With `zero`, delete the snapshots of a volume before the volume. The driver does not remove the volume while it has snapshots, because they would be removed with it without being zeroed.

- #### formatOptions (Optional)

  To add extra format options for filesystem volumes, use formatOptions parameter in storage class. It will use the options while formatting the volume with the your chosen filesystem.

  ```yaml
  apiVersion: storage.k8s.io/v1
  kind: StorageClass
  metadata:
    name: openebs-lvm
  provisioner: local.csi.openebs.io
  parameters:
    storage: "lvm"
    volgroup: "lvmvg"
    formatOptions: "-b 4096 -N 5000000"      ## Parameter that adds extra format options for filesystem volumes
  ```

  Refer to the documentation of the filesystem you are using to know more about the format options.

  If a StorageClass does not set formatOptions, the node agent uses the default of that filesystem, given to it with the `--default-format-options=<fstype>=<options>` argument, `lvmNode.defaultFormatOptions` in the helm chart. The value of a StorageClass replaces the default of its filesystem, the two are not merged.

  The chart sets no default. One case where an option is needed is xfs on an older kernel:

  ```yaml
  lvmNode:
    defaultFormatOptions:
      xfs: "-i nrext64=0"
  ```

  `mkfs.xfs` 6.5 and above, which the driver image ships, set nrext64 (64 bit extent counters) on a new filesystem, and only kernel 5.19 and above can mount one. Without that option, an xfs volume created on a node running an older kernel, such as RHEL 8 and 9, Ubuntu 20.04 and 22.04 or SLES 15, fails to mount with:

  ```
  XFS (dm-0): Superblock has unknown incompatible features (0x20) enabled.
  ```

  A default only applies when a volume is formatted, on first use, so changing it does not affect the volumes that already exist.

### VolumeBindingMode (Optional)

lvm-localpv supports two type volume binding modes that are `Immediate` & `late binding`.
- Immediate: Indicates that volume binding and dynamic provisioning occurs once the PersistentVolumeClaim is created.
- WaitForFirstConsumer: It is also known as late binding which will delay binding & provisioning of a PersistentVolumeClaim until a pod using the PersistentVolumeClaim is created.
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: openebs-lvm
provisioner: local.csi.openebs.io
parameters:
  storage: "lvm"
  vgpattern: "lvmvg.*"
volumeBindingMode: WaitForFirstConsumer     ## It can also replaced by Immediate volume binding mode depends on use case.
```
**Note**: More details about VolumeBindingMode is available [here](../design/lvm/storageclass-parameters/volume_binding_mode.md).

### Reclaim Policy (Optional)

lvm-localpv supports both types of reclaim policy that are `Delete` & `Retain`. If not specified defaults to `Delete`.
- Delete: Indicates that backend volume resources(PV, LVMVolume) will be delete as soon as after deleting PVC.
- Retain: Indicates backend volume resources can be recalimed by PVCs or retained the cluster.
```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: openebs-lvm
provisioner: local.csi.openebs.io
parameters:
  storage: "lvm"
  vgpattern: "lvmvg.*"
reclaimPolicy: Delete          ## Reclaim policy can be specified here. It also accepts Retain
```

**Note**: More details about recalim policy is available [here](../design/lvm/storageclass-parameters/reclaim_policy.md).


### StorageClass With Custom Node Labels

There can be a use case where we have certain kinds of Volume Groups present on certain nodes only, and we want a particular type of application to use that VG. We can create a storage class with `allowedTopologies` and mention all the nodes there where that vg is present:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
 name: lvm-sc
allowVolumeExpansion: true
parameters:
  volgroup: "lvmvg"
provisioner: local.csi.openebs.io
allowedTopologies:
- matchLabelExpressions:
 - key: openebs.io/nodename
   values:
     - node-1
     - node-2
```

At the same time, you must set env variables in the LocalPV-LVM CSI driver daemon sets (openebs-lvm-localpv-node) so that it can pick the node label as the supported topology. It add "openebs.io/nodename" as default topology key. If the key doesn't exist in the node labels when the CSI LVM driver register, the key will not add to the topologyKeys. Set more than one keys separated by commas.

```yaml
env:
  - name: OPENEBS_NODE_ID
    valueFrom:
      fieldRef:
        fieldPath: spec.nodeName
  - name: OPENEBS_CSI_ENDPOINT
    value: unix:///plugin/csi.sock
  - name: OPENEBS_NODE_DRIVER
    value: agent
  - name: OPENEBS_NAMESPACE
    value: openebs
  - name: ALLOWED_TOPOLOGIES
    value: "test1,test2"
```

We can verify that key has been registered successfully with the LVM LocalPV CSI Driver by checking the CSI node object yaml :-

```yaml
$ kubectl get csinodes pawan-node-1 -oyaml
apiVersion: storage.k8s.io/v1
kind: CSINode
metadata:
  creationTimestamp: "2020-04-13T14:49:59Z"
  name: k8s-node-1
  ownerReferences:
  - apiVersion: v1
    kind: Node
    name: k8s-node-1
    uid: fe268f4b-d9a9-490a-a999-8cde20c4dadb
  resourceVersion: "4586341"
  selfLink: /apis/storage.k8s.io/v1/csinodes/k8s-node-1
  uid: 522c2110-9d75-4bca-9879-098eb8b44e5d
spec:
  drivers:
  - name: local.csi.openebs.io
    nodeID: k8s-node-1
    topologyKeys:
    - openebs.io/nodename
    - test1
    - test2
```

If you want to change topology keys, just set new env(ALLOWED_TOPOLOGIES) .Check [faq](./faq.md#1-how-to-add-custom-topology-key) for more details.

```
$ kubectl edit ds -n openebs openebs-lvm-localpv-node
```

Here we can have volume group of name “lvmvg” created on the nvme disks and want to use this high performing LVM volume group for the applications that need higher IOPS. We can use the above SorageClass to create the PVC and deploy the application using that.

The LocalPV-LVM driver will create the Volume in the volume group “lvmvg” present on the node with fewer of volumes provisioned among the given node list. In the above StorageClass, if there provisioned volumes on node-1 are less, it will create the volume on node-1 only. Alternatively, we can use `volumeBindingMode: WaitForFirstConsumer` to let the k8s select the node where the volume should be provisioned.

The problem with the above StorageClass is that it works fine if the number of nodes is less, but if the number of nodes is huge, it is cumbersome to list all the nodes like this. In that case, what we can do is, we can label all the similar nodes using the same key value and use that label to create the StorageClass.

```
user@k8s-master:~ $ kubectl label node k8s-node-2 openebs.io/lvmvg=nvme
node/k8s-node-2 labeled
user@k8s-master:~ $ kubectl label node k8s-node-1 openebs.io/lvmvg=nvme
node/k8s-node-1 labeled
```

Add "openebs.io/lvmvg" to the LocalPV-LVM CSI driver daemon sets env(ALLOWED_TOPOLOGIES). Now, we can create the StorageClass like this:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
 name: nvme-lvmsc
allowVolumeExpansion: true
parameters:
 volgroup: "lvmvg"
provisioner: local.csi.openebs.io
allowedTopologies:
- matchLabelExpressions:
 - key: openebs.io/lvmvg
   values:
     - nvme
```

Here, the volumes will be provisioned on the nodes which has label “openebs.io/lvmvg” set as “nvme”.

**Note**: More details about topology is available [here](../design/lvm/storageclass-parameters/allowed_topologies.md).
