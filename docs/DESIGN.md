# sharedfs design (v1alpha1)

## Problem

LLM workloads share one large file system in a few fixed shapes:

| Use | What is needed |
|---|---|
| Training data | One tree, read-only, to many training namespaces |
| Model weights for inference | One tree, read-only, to many serving namespaces |
| Checkpoints | A directory per team, read-write for that team only |
| Shared scratch | One tree, read-write, for a group of namespaces |

The FSx for Lustre CSI driver provisions a new file system per claim. A static PersistentVolume of an existing file system binds to one claim and exposes the whole file system. The work by hand is one static PersistentVolume per namespace and directory: copy the mount attributes, append the directory to the mount name, reserve the volume with `claimRef`, create the directory with the right owner, and remember to remove all of it when the team leaves. sharedfs does this as an external provisioner.

## Measured

On EKS 1.35 with the FSx CSI drivers named below, FSx for Lustre file systems of Lustre 2.12 (PERSISTENT_2) and 2.15 (SCRATCH_2) and an FSx for OpenZFS file system, on Amazon Linux 2023 CPU and GPU nodes. Gaps in the numbering are observations of an earlier design that no longer apply.

| # | Observation | How |
|---|---|---|
| M1 | Both drivers build the mount source from `volumeAttributes`; `volumeHandle` is an identifier only | driver source, `pkg/driver/node.go` (aws-fsx-csi-driver 5ede23e, aws-fsx-openzfs-csi-driver 93c640d) |
| M2 | Both drivers accept only `SINGLE_NODE_WRITER` and `MULTI_NODE_MULTI_WRITER`; `ReadOnlyMany` as the first access mode is refused | a real mount, and `controller.go` `volumeCaps` |
| M3 | `ReadWriteMany` with the `ro` mount option mounts read-only, while a read-write mount of the same file system on the same node keeps writing | two pods on one node |
| M8 | Both CSIDrivers have `fsGroupPolicy: ReadWriteOnceWithFSType` and only the `Persistent` lifecycle mode | `kubectl get csidriver` |
| M9 | `volumeAttributes.mountname: <mountname>/<dir>` mounts only that directory: its content appears at the mount root | a real mount |
| M10 | A missing directory fails the mount; the pod stays ContainerCreating | a real mount |
| M11 | A symlink as the last path component fails the mount (relative and absolute targets) | a real mount |
| M12 | A symlink as an intermediate component also fails the mount | a real mount |
| M13 | The OpenZFS driver refuses any `VolumePath` other than the root for `ResourceType: filesystem` | a real mount |
| M14 | A claim of a class with `allowVolumeExpansion: false` cannot be resized; the API server refuses the request | e2e |
| M15 | The Lustre driver's CreateVolume always creates a file system; there is no mode for a directory of an existing one | driver source |
| M16 | `nosuid` and `nodev` given as mount options did not appear on the FSx for Lustre mount | `/proc/mounts` in a pod |
| M17 | A PersistentVolume annotated `pv.kubernetes.io/provisioned-by` with another provisioner gets no finalizer from the FSx provisioner, and once its claim is gone it waits Released until that provisioner deletes it; deleting it leaves the directory and its files in place | e2e: finalizers of a provisioned PV are `[kubernetes.io/pv-protection]`; files written through deleted volumes are read again later |
| M18 | As UID 0 with only `CAP_CHOWN`, a directory created with mode 0000 cannot be opened (no `CAP_DAC_OVERRIDE`); one created with mode 0700 can be given its mode and then its owner through its file descriptor | the preparer's tests, run in a container with `--cap-drop ALL --cap-add CHOWN` |
| M19 | In that container, setting setgid on a directory whose group is not root's is silently dropped (no `CAP_FSETID`); handing it to root:root first keeps it | the preparer's tests, with and without the hand-over |
| M20 | From inside a directory mount, on Lustre 2.12 and 2.15, `.lustre/fid` is not visible and `lfs fid2path` of a file outside the directory is refused (`Operation not permitted`), as root with Pod Security baseline capabilities and as uid 1000 | probe pods on a read-only share |
| M21 | On Lustre 2.15, a directory's project ID with inheritance can be set by its owner with `CAP_CHOWN` only; a non-root owner cannot change it; `lfs setquota -p` needs `CAP_SYS_ADMIN` and a read-write mount (`Read-only file system` otherwise), and a directory mount is enough | probe pods with the bounding set narrowed by `setpriv` |
| M22 | A 50 MiB project limit stops a tenant's write at 53 to 76 MiB with `Disk quota exceeded` (the overshoot varies between runs); raising it applies to the same project | `test/e2e-eks/quota.sh` |
| M23 | 1,000 claims in 40 namespaces are all Bound 259 s after they are created, with the leader killed at 111; exactly one volume per claim. The leader's memory is about 45 MiB with 800 PersistentVolumes and claims cached | `test/e2e-eks/scale.sh`, kubelet stats |
| M24 | On Lustre 2.15, a root process in a tenant pod at Pod Security baseline changes the project ID of files and directories it does not own, also with `CAP_FOWNER` dropped; a non-root owner is refused | probe pods |
| M25 | Renaming a directory with its own project ID into a parent that carries a project ID with inheritance fails with `EXDEV` | the preparer on a tagged parent |
| M26 | With root squash on and only one node exempt, a root process in a tenant pod on another node cannot list a 2770 directory of another owner, change a project ID, chown or write; preparer and quota pods on the exempt node work, and the quota e2e passes with the tenant on the squashed node | probe pod; `test/e2e-eks/quota.sh` with `TENANT_NODE` |
| M27 | 100 pods on one node, each with its own sharedfs volume, are all Running 35 s after they are created and all read their mount; the node's memory grows by 544 MiB, pods included; transient FailedMount events (11) resolve by themselves; deleting the pods reclaims every volume in 51 s | `test/e2e-eks/density.sh` |
| M28 | A pod with `CAP_DAC_READ_SEARCH` opens, by handle, a file outside the directory it mounts | probe pod on a directory mount |
| M29 | S3 Files through access points (EFS CSI driver 4.0.1, EKS 1.37, amd64): a volume with `volumeHandle: s3files:<fs>::<ap>` and no attributes mounts; a second access point on the same root with the `ro` mount option reads what the first wrote and refuses writes | plain PersistentVolumes shaped like the rendered ones |
| M30 | From such a mount, `..` at the root and symlinks written to point outside stay in the Pod's own file system | pods on two access points |
| M31 | Volumes with one `volumeHandle` work in two Pods on one node, and as two PersistentVolumes in one Pod; removing one Pod leaves the other's mount working. Across nodes: not yet measured | pods |
| M32 | The access point's POSIX user decides ownership: root, another UID and `fsGroup` all write as 1000:1000, and root cannot `chown`. `ClientRootAccess` was not granted and was not needed | pods as uid 0, 4242, and 4242 with fsGroup 5555 |
| M33 | An access point whose root does not exist and has no creation permissions fails to mount (`access denied by server`); one with creation permissions creates the root on first mount | pods |
| M34 | A Pod without a volume (EKS Auto Mode) cannot reach IMDS and gets 403 from the backing bucket, but can open TCP 2049 on a mount target: the NetworkPolicy and file system policy preconditions are needed. A userspace NFS client was not tried | probe pod |

## API

Group `sharedfs.io`, version `v1alpha1`.

**FilesystemShare** (cluster-scoped, created by the admin) is one path on one file system:

| Field | Meaning |
|---|---|
| `spec.persistentVolumeRef` | The existing PersistentVolume of the file system. It must be bound or reserved |
| `spec.source` | Instead of it: an S3 Files file system (`s3Files`), with access points that exist (fixed path, nothing provisioned) or made by the access-point controller |
| `spec.path` | `"/"`, or relative segments of `[A-Za-z0-9._-]` (not starting with `.` or `-`), or `{namespace}` as a whole segment. At most 32 segments of 255 bytes, 1024 bytes in all |
| `spec.grants[]` | `{namespaceSelector, access}`. A claim needs one grant that selects its namespace and allows the access of its class. Selectors must not be empty |
| `spec.provision` | Optional `{uid, gid, mode, quota}`: create the directory on first use, and limit it with a project quota (`quota: {storage, inodes}`, the only part that may change) |
| `status.storageClasses` | `<name>-rw` and `<name>-ro`, owned by the share |
| `status.volumes` | Provisioned volumes |
| `status.readWriteSince` | When a ReadWrite grant was first seen, for the overlap order |

Everything but the grants and the quota limits is immutable (CEL), so a share's path and source reference never change under the volumes it has provisioned. To change a path, create another share. `provision` requires a path other than `"/"`.

**FilesystemShareDirectory** (cluster-scoped, created by the controller) records one directory of a share: which share (name and UID), which namespace and namespace UID, which expanded path, its project ID for a share with a quota, and, with `provision`, whether it is Prepared and whether its limit holds. Its spec is immutable, except that a project ID can be set once. An admin deletes it to let a recreated namespace take the directory.

**FilesystemShareAccessPoint** (cluster-scoped, spec created by the core, status written by the optional access-point controller) is one access point: share, namespace, expanded path and access. The request carries nothing that could widen the share: the controller reads the file system, root and user from the share, recomputes the path, and refuses a request that differs.

**Backends** (`internal/backend`) are what differs between kinds of source: the attributes read, how a file system is identified, its capabilities and its CSI volume source. A `mounted` source (the FSx drivers) comes from a PersistentVolume and mounts from `volumeAttributes`, with a handle that only identifies the volume. An access-point source comes from `spec.source`; its driver mounts from `volumeHandle` (`s3files:<file system>::<access point>`, aws-efs-csi-driver `pkg/driver/node.go`), so volumes of one share and access have the same handle. Two such volumes work on one node and in one Pod (M31); across nodes is not yet measured.

The path rules are implemented twice, in CEL for admission and in Go (`internal/sharepath`) for the controller and the preparer. One list of examples (`ValidExamples` and `InvalidExamples` in `internal/sharepath/examples.go`) is run against both.

## Reconcilers

| Reconciler | Keyed on | Writes | Responsibility |
|---|---|---|---|
| Share | FilesystemShare | its status and finalizer; its StorageClasses (create) | Decide whether the share is safe to provision from; own the classes; hold the share while volumes remain |
| Provisioner | PersistentVolumeClaim | tenant PersistentVolumes; directory records (create); deadline annotation; claim deletion | Provision Pending claims of its classes; withdraw bound claims whose grant is gone |
| Directory | FilesystemShareDirectory | its `Prepared` status; preparer pod, claim and volume | Prepare the directory once, report the result, clean up |
| Quota | FilesystemShareDirectory | its project ID (once) and `QuotaApplied` status; quota pod, claim and volume | Keep the share's limits set on the directory's project |
| Reclaim | PersistentVolume | deletes tenant PersistentVolumes | Delete Released volumes provisioned by sharedfs |

Each field has one writer. The PV controller does the binding: a provisioned volume carries a `claimRef` with the claim's UID, as any dynamically provisioned volume does.

## Decisions

| Decision | Alternatives considered | Why |
|---|---|---|
| Tenants claim with plain PVCs of the share's StorageClasses | a namespaced claim kind | Charts, StatefulSets, ephemeral volumes and training operators take a `storageClassName`. A later in-driver mode is a StorageClass swap |
| One share is one path | one share with many paths and per-grant paths | Grants never compose across paths; the list of shares is the catalogue |
| Two classes per share, always created | classes only for the access levels granted | A claim of a share that is not Ready, or of an access no grant allows, is told why (`ShareNotReady`, `NotGranted`) instead of waiting on a class that does not exist |
| Class parameters name the share and its UID; the class must be controlled by the share | trust the parameters | Anyone who can create StorageClasses could otherwise point a class with this provisioner name at a share |
| PV name `sfs-<claim UID>`, handle `sharedfs:<claim UID>` | the source handle | Names are deterministic, so a retry finds the volume it created. A handle that is not a file system ID cannot be mistaken for one by any controller of the driver. S3 Files handles do name the file system and access point, so there the `provisioned-by` annotation alone says whose the volume is, and the guard requires it |
| PV `reclaimPolicy: Delete`, annotated `provisioned-by` sharedfs | `Retain` | Released volumes are removed by sharedfs alone (M17); the file system is never asked for anything |
| PV access modes: `ReadWriteMany` first, then the claim's | the claim's modes | kubelet passes the first mode to the driver, which refuses `ReadOnlyMany` (M2); the PV controller requires the PV to include every mode the claim asks for |
| No `fsType` on provisioned volumes | copy it from the source | With `ReadWriteOnceWithFSType` (M8), a claim asking for RWO plus an fsType would let kubelet chown the shared tree for a pod's `fsGroup` |
| Refuse `selector`, `Block`, `dataSource`, `ReadWriteOncePod`, `volumeAttributesClassName` | ignore them | The PV controller leaves selectors to the provisioner; ignoring a field binds a volume the claim did not ask for |
| Refuse CSIDrivers with `fsGroupPolicy: File` or the `Ephemeral` lifecycle | trust the driver | The first chowns the shared tree for any pod; the second lets pods mount the file system inline without a claim |
| Require the source to be bound or reserved, for every path | only for sub-paths | An unreserved source can be bound by any namespace by name, which gives it the whole file system |
| Overlap guard: a share whose directory may strictly contain another's, granting ReadWrite, is in conflict; the share that brought the conflict later gives way, judged by the outer share's `status.readWriteSince` and the inner share's creation time, then by UID | stop the outer share; order by creation; order by which has volumes | A writer of the outer path can rename the inner directory and plant files. Grants are the only mutable field, so the time an outer share gained ReadWrite is recorded: adding ReadWrite to an old outer share stops that share, not the inner one in use. Both shares reach the same verdict from recorded times, not from earlier verdicts or volume counts that tenants move. `{namespace}` compares as any segment; paths are compared from the file system root, including a source's own `mountname` directory; DNS names are compared case-insensitively. The same directory in two shares is allowed (a read-write and a read-only share of one dataset); paths that may coincide for some namespace warn. Existing volumes are not withdrawn |
| Revocation deadline on the PersistentVolume | on the claim | Tenants can edit their claims; only admins can edit PersistentVolumes |
| Revocation guard rails: 15-minute default grace, a cluster-wide rate limit, a pause annotation, and holding (not revoking) when the share is gone or was recreated | a 30-second grace; revoke on any missing grant | A deleted claim is not recreated when the grant returns, so a mistaken label change must be undoable. The finalizer keeps a share while it has volumes, so a missing or replaced share means someone forced it, and judging all its claims ungranted would delete them all |
| Quotas: the preparer tags a new directory with a project ID; a separate quota pod with only `CAP_SYS_ADMIN`, running with the share's group, sets the limit; existing directories are never tagged; read-write claims only from Pod Security restricted namespaces by default | give the preparer `CAP_SYS_ADMIN`; tag existing directories recursively | Tagging needs only ownership (M21), so the preparer keeps `CAP_CHOWN` alone. Setting limits needs `CAP_SYS_ADMIN`, which baseline forbids, so it runs in its own namespace and mounts only the directory it limits. Retagging an existing tree changes files sharedfs did not create. A root process can move files between projects (M24), so by default a quota is offered only to namespaces where pods cannot run as root |
| Project IDs from a high-water mark in a ConfigMap, raised before a record takes an ID, under a lock in the leader | the highest ID among the records; a hash of the path | Deleting a record must not free its ID while the directory still carries it (measured: the highest-record rule handed the same ID out again). Hashes collide. A first-apply check refuses a project that already counts files, for a range another cluster also uses |
| An admission policy on the controller's own requests | trust the ClusterRole | The ClusterRole needs PersistentVolume create and claim delete cluster-wide; the policy narrows them to the controller's own objects |
| A share that is not Ready stops new claims only | withdraw existing volumes | A source that is briefly unreadable must not take every tenant's volume away. Only a removed grant withdraws |
| Directory records as a cluster-scoped kind | a list in the share's status | A record is a decision an admin may need to revoke, and deleting an object is that action. Records are named from and owned by the share's UID: deleting a share, or restoring it under a new UID, discards them, and the next namespace of that name then takes the directory |
| Preparer: a pod per directory, UID 0 with only `CAP_CHOWN`, no token, mounting the parent | a Job; the controller mounting Lustre | The controller stays free of file system access. Kubernetes sets no ambient capabilities, so a non-root process loses an added capability at exec; the pod is therefore root without any other capability, which Pod Security `baseline` allows. A failed attempt is retried with backoff from the last failure (30s doubling to an hour), and each pod's outcome is counted once |
| Create under a temporary name derived from the final one, hand it to root:root, `fchmod`, `fchown`, check, then rename without replacing | `mkdir` with the final mode; mode 0000 as a marker; a random temporary name | No half-made directory is ever visible under its final name (M18). A crash leaves only an empty temporary directory, which the next run for that name removes, while preparers of other names in the same parent leave it alone. Root's group first keeps setgid in a setgid parent (M19); mode before owner needs no `CAP_FOWNER`. An existing directory is never touched. `renameat2(RENAME_NOREPLACE)` is used where supported; otherwise the parent, writable only by root, leaves only preparers as writers |
| The controller trusts only the preparer's JSON report, with a known outcome | the exit code | A pod that ends without a report failed; a report from a pod the record does not control is ignored |
| No admission webhook for tenants' objects | a webhook for cross-object rules | Per-object rules are in the schema. Rules that depend on other objects change after admission, so they are evaluated in reconcile and shown in conditions. Internal volumes are reserved by claim UID, so no other claim can bind them |
| Driver table in code | configuration | Each row asserts how the driver mounts, checked against its source; making it configurable invites a driver that mounts from `volumeHandle` |

## Threat model

The boundary is the mount: a volume from sharedfs mounts only its share's directory. It does not stand against:

- pods that are privileged, use `hostPath`, or hold capabilities beyond Pod Security `baseline`;
- anyone who can create PersistentVolumes;
- anyone who can set the namespace labels the grants select on;
- writers of the same path. Readers trust them: `nosuid` and `nodev` did not take effect (M16), so a writer can leave setuid binaries. Tenants should run at Pod Security `restricted`, with root squash on;
- access by means other than the mount path: the directory restriction is applied by the Lustre client on the node; file-identifier paths are refused for pods at Pod Security baseline (M20), but a pod with `CAP_DAC_READ_SEARCH` reaches files outside its directory (M28), so no sharedfs pod has that capability, and nodes and pods above baseline are trusted;
- `uid`, `gid` and `mode`, which hold only when tenants cannot pick `runAsUser` and root squash is on.

The controller namespace runs only the controller and its preparer pods; nothing else should run there or be granted pod access there. Exhausting capacity or inodes is not prevented.

## Not in v1alpha1

Paths deeper than the share, a directory per claim, csi-driver-nfs, EFS, eviction of running pods on revocation, and conversion between versions. An explicit sub-path volume attribute in aws-fsx-csi-driver would let sharedfs stop relying on how the driver joins `mountname`.
