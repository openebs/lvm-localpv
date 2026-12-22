There are some specialized applications that require direct access to a block device because, for example, the file system layer introduces unneeded overhead. The most common case is databases, which prefer to organize their data directly on the underlying storage. Raw block devices are also commonly used by any software which itself implements some kind of storage service (software defined storage systems).

As it becomes more common to run database software and storage infrastructure software inside of Kubernetes, the need for raw block device support in Kubernetes becomes more important.

To provisione the Raw Block volume, we should create a storageclass without any fstype as Raw block volume does not have any fstype.

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: lvmpv-block
  allowVolumeExpansion: true
  parameters:
    volgroup: "lvmpv-vg"
    provisioner: local.csi.openebs.io
```

Now we can create a pvc with volumeMode as Block to request for a Raw Block Volume :-

```yaml
kind: PersistentVolumeClaim
apiVersion: v1
metadata:
  name: block-claim
spec:
  volumeMode: Block
  storageClassName: lvmpv-block
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 5Gi
```

Now we can deploy the application using the above PVC, the LocalPV-LVM driver will attach a Raw block device at the given mount path. We can provide the device path using volumeDevices in the application yaml :-

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fiob
spec:
  replicas: 1
  selector:
    matchLabels:
      name: fiob
  template:
    metadata:
      labels:
        name: fiob
    spec:
      containers:
        - resources:
          name: perfrunner
          image: openebs/tests-fio
          imagePullPolicy: IfNotPresent
          command: ["/bin/bash"]
          args: ["-c", "while true ;do sleep 50; done"]
          volumeDevices:
            - devicePath: /dev/xvda
              name: storage
      volumes:
        - name: storage
          persistentVolumeClaim:
            claimName: block-claim
```

As requested by application, a Raw block volume will be visible to it at the path /dev/xvda inside the pod.

```
volumeDevices:
  - devicePath: /dev/xvda
  name: storage
```

## Data of deleted volumes

When a volume is deleted, the driver removes the filesystem signatures with `wipefs` and then removes the logical volume. It does not overwrite or discard the data blocks. A new thick volume can get the extents of a deleted volume, with the old content still on them.

With `volumeMode: Filesystem` the application sees a new, empty filesystem. With `volumeMode: Block` the application gets the device itself and can read whatever the previous volume left on those extents. The previous volume may have belonged to another namespace.

Keep this in mind when a volume group is used by tenants that do not trust each other. Options to avoid it:

- Use thin provisioned volumes, see [thin provisioning](thin_provision.md). LVM zeroes the blocks of a thin pool when they are first provisioned, unless zeroing is turned off for the pool.
- Give each tenant its own volume group and StorageClass.
- Encrypt the data, in the application or on the device, so that leftover blocks are not readable.
- Do not allow `volumeMode: Block` claims for tenants that do not need them, for example with an admission policy.
