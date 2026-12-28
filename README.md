# Synology CSI Driver for Kubernetes

A [Container Storage Interface](https://github.com/container-storage-interface/spec) driver for Synology NAS.

This is an independently maintained **fork** of the official
[SynologyOpenSource/synology-csi](https://github.com/SynologyOpenSource/synology-csi), branched from its v1.4.0.
It is not affiliated with, endorsed by or supported by Synology Inc.; "Synology" and "DSM" are Synology's trademarks.

> **No warranty.** This software is provided "as is", without warranty of any kind, express or implied, as set out
> in sections 7 and 8 of the [Apache License 2.0](LICENSE). A storage driver can lose or corrupt data: test it
> against your own workloads and keep backups. You use it entirely at your own risk.

## How this fork differs from upstream

- **btrfs works.** Upstream v1.4.0 moved its image to Red Hat UBI 9, which dropped `btrfs-progs` and with it
  `fsType: btrfs`. This fork builds on Alpine and ships `btrfs-progs`, `e2fsprogs`, `xfsprogs`, NFS, CIFS and NVMe tools.
- **Reliability fixes**, several of them found in production:
  - a panic parsing `iscsiadm` output during concurrent teardown, which killed the node plugin mid-unstage;
    any panic in a request now fails only that request;
  - NodeUnpublishVolume reports *why* it could not remove a target path (still mounted vs. files left behind);
  - ReadWriteMany is refused for iSCSI/NVMe volumes with a filesystem, which several nodes mounting at once
    would corrupt; use NFS or SMB for ReadWriteMany;
  - DSM requests time out instead of hanging, reuse connections, and the driver exits when it can log in to no DSM;
  - volume stats come from the mount instead of a DSM listing per volume per minute;
  - NFS: an explicit client allowlist (`nfsClientAllowlist`) and `mountPermissions` setgid/sticky bits honoured;
    a pod's `fsGroup` applies to NFS and SMB volumes too, so pods running as non-root can use them.
- **A maintained Helm chart** as the single install path, for Kubernetes 1.35+, with current CSI sidecars,
  leader election and a non-root, unprivileged controller.
- **Current toolchain:** Go 1.27 and current releases of all dependencies.
- **Its own versions**, starting at 0.1.0 and unrelated to upstream's v1.x numbers.

Fixes are picked from upstream and other forks when they make sense, credited in the commit messages.

## Status

Released as `v0.1.0` onwards; see [CHANGELOG.md](CHANGELOG.md) and the
[releases](https://github.com/inistor/synology-csi/releases). Each release publishes the image
`ghcr.io/inistor/synology-csi:<version>` and the chart `oci://ghcr.io/inistor/charts/synology-csi` at the same
version. Every push to `main` also publishes an image tagged `main` and `sha-<commit>`.

## Features

| Protocol | Volume mode         | Access modes                     |
| -------- | ------------------- | -------------------------------- |
| iSCSI    | Filesystem, Block   | ReadWriteOnce (ReadWriteMany for Block only) |
| NVMe/TCP | Filesystem, Block   | ReadWriteOnce (ReadWriteMany for Block only) |
| NFS      | Filesystem          | ReadWriteOnce, ReadWriteMany     |
| SMB/CIFS | Filesystem          | ReadWriteOnce, ReadWriteMany     |

Plus dynamic provisioning, expansion, snapshots and cloning.
Driver name: `csi.san.synology.com`.

## Requirements

- Kubernetes 1.35 or later.
- DSM 7.0 or later (or DSM UC 3.1+, DSME 1.0+), with at least one storage pool and volume, and a dedicated DSM
  user for the driver in the administrators group (DSM refuses others' logins to its storage API).
- Every node can reach the DSM. Depending on the protocols you use, nodes need:
  - iSCSI: `open-iscsi` with `iscsid` running;
  - NVMe/TCP: the `nvme-tcp` kernel module;
  - btrfs/xfs volumes: kernel support for that filesystem. New btrfs volumes use the block group tree, which
    needs Linux 6.1 or later to mount read-write.
- For snapshots: the [external-snapshotter](https://github.com/kubernetes-csi/external-snapshotter) CRDs and
  snapshot-controller installed in the cluster, at the same version as the chart's `images.snapshotter.tag`.
  Upstream's install manifest at each tag runs the previous release's snapshot-controller image, so override its
  image to match.

## Installation

The node plugin needs privileged pods, so its namespace must allow them:

```sh
kubectl create namespace synology-csi
kubectl label namespace synology-csi pod-security.kubernetes.io/enforce=privileged
```

Create the DSM connection Secret from a `client-info.yml` (see [Connecting to DSM](#connecting-to-dsm)):

```sh
cp config/client-info-template.yml config/client-info.yml   # then edit it
kubectl create secret generic client-info-secret -n synology-csi --from-file=config/client-info.yml
```

Alternatively, let the chart create it from `clientInfoSecret.clients` with `clientInfoSecret.create: true`.

Install the chart with your values (StorageClasses, snapshot classes, node settings; see
[deploy/helm/values.yaml](deploy/helm/values.yaml)):

```sh
helm install synology-csi oci://ghcr.io/inistor/charts/synology-csi --version <version> \
  --namespace synology-csi --values my-values.yaml
```

Check that the controller and one node pod per node are running with `kubectl get pods -n synology-csi`, and run
`helm test synology-csi -n synology-csi` to provision and write a test volume.

### Upgrading from the upstream chart

The chart keeps upstream's resource names and the node DaemonSet's selector, so `helm upgrade` works on an
existing upstream release. Before upgrading:

- Remove any `images:` overrides from your values, or they will pin the old sidecars and upstream's image.
- The controller and snapshotter StatefulSets are replaced by a single controller Deployment.
- The controller no longer uses the host network: it must reach the DSM, and resolve its name, from the pod network.
- Snapshot RBAC changed with the newer snapshotter; make sure the external-snapshotter CRDs and controller are v8.x.

Uninstall with `helm uninstall`, but only once nothing uses volumes from this driver.

### Running a second copy beside an existing driver

To try a build next to a driver that must keep running, install it as another release with its own
`driverName`, and give its StorageClasses and VolumeSnapshotClasses names the existing driver doesn't use:

```yaml
driverName: csi.synology.example.dev   # anything but csi.san.synology.com
storageClasses:
  synology-iscsi-storage:
    disabled: true                     # the existing driver's class keeps this name
  synology-iscsi-trial:
    reclaimPolicy: Delete
    parameters:
      fsType: btrfs
volumeSnapshotClasses:
  synology-snapshotclass:
    disabled: true
  synology-snapshotclass-trial: { }
```

```sh
helm install synology-csi-trial oci://ghcr.io/inistor/charts/synology-csi --version <version> \
  --namespace synology-csi-trial --values trial-values.yaml
```

Each copy then serves only the PVs and classes that name it, with its own kubelet socket. Both see every
`k8s-csi-*` LUN and target on a shared DSM, and both count against its iSCSI target limit. Existing volumes stay
with the driver that created them: a PV's driver name cannot change, so moving them to this fork means upgrading
the existing release in place under `csi.san.synology.com`.

## Configuration

### Connecting to DSM

`client-info.yml` lists one or more DSMs:

```yaml
clients:
  - host: nas.example.com
    port: 5001
    https: true
    username: csi
    password: <password>
    tlsCACert: |
      -----BEGIN CERTIFICATE-----
      <DSM certificate or its CA, if not publicly trusted>
      -----END CERTIFICATE-----
```

- *host*: the DSM's hostname or IP address.
- *port*: 5000 for HTTP, 5001 for HTTPS by default.
- *https*: `true` to use HTTPS; set *port* to match.
- *username*, *password*: the DSM user the driver logs in as.
- *tlsCACert* (optional): PEM CA certificate for a DSM with a self-signed certificate. The system CA pool is always
  included, so publicly trusted certificates need nothing here.
- *tlsServerName* (optional): the name to verify the certificate against, e.g. when *host* is an IP address.
- *insecureSkipVerify* (optional): disables certificate verification. **Not recommended**: it exposes the DSM
  credentials to anyone in the middle. Use *tlsCACert* instead.

### iSCSI path outages

When the path to DSM drops (a switch reboot, a cable), an iSCSI session waits for it to come back for its
*replacement timeout*, then fails I/O, and a btrfs or ext4 filesystem on the volume goes read-only until its pod
is recreated. The node's default is usually 120 seconds (`node.session.timeo.replacement_timeout` in
`/etc/iscsi/iscsid.conf`). Set the chart's `node.iscsiReplacementTimeout` to give the driver's own sessions a
longer one, e.g. `300`, without touching the node's default for anything else. It takes effect for sessions
logged in from then on: volumes already attached keep their timeout until they next attach.

### StorageClasses

Define them in the chart's `storageClasses` value or apply your own; [deploy/example](deploy/example) has one per
protocol. Parameters, all optional:

| Name | Description | Default | Protocols |
| ---- | ----------- | ------- | --------- |
| *protocol* | `iscsi` or `nvme` for LUNs/namespaces, `nfs` or `smb` for shared folders | `iscsi` | all |
| *dsm* | Which DSM to use, as its *host* in `client-info.yml` | any | all |
| *location* | The DSM volume (`/volume1`, ...) to create volumes on | any with space | all |
| *fsType* | Filesystem to format the volume with: `ext4`, `xfs` or `btrfs` | `ext4` | iSCSI, NVMe |
| *formatOptions* | Extra arguments for `mkfs.<fsType>` | - | iSCSI, NVMe |
| *enableSpaceReclamation* | Space reclamation for thin-provisioned LUNs on Btrfs DSM volumes; may cost performance | `false` | iSCSI |
| *enableFuaSyncCache* | FUA and Sync Cache SCSI commands for the LUN | `false` | iSCSI |
| *mountPermissions* | Mode to `chmod` the mounted folder to; `0` skips the chmod | `0750` | NFS |
| *nfsClientAllowlist* | Comma-separated IPs, CIDRs, hostnames or `*` for the share's NFS rule, instead of every node's InternalIP; for when the DSM sees different source IPs (NAT, routed subnets) | node IPs | NFS |
| *csi.storage.k8s.io/node-stage-secret-name*, *-namespace* | Secret with the DSM `username`/`password` used to mount the share; **required** for SMB | - | SMB |

Notes:

- iSCSI LUNs are thin-provisioned, which is what allows snapshots.
- NFS and SMB versions and options go in the StorageClass `mountOptions`, e.g. `nfsvers=4.1`.
- Parameters cannot be changed on an existing StorageClass; create a new one instead.

### VolumeSnapshotClasses

Define them in the chart's `volumeSnapshotClasses` value. Parameters, all optional:

| Name | Description | Default | Protocols |
| ---- | ----------- | ------- | --------- |
| *description* | Description of the snapshot on DSM | `""` | iSCSI |
| *is_locked* | Whether to lock the snapshot on DSM | `false` | iSCSI, SMB, NFS |

A volume restored from an iSCSI or NVMe snapshot is a copy of the source, filesystem UUID included. btrfs refuses
to mount two filesystems with the same UUID on one node before Linux 6.7 (`temp-fsid`), so on older kernels keep
the restored volume off the node that has the source mounted.

### How volumes appear on DSM

For auditing DSM against the cluster, e.g. hunting leftovers. `<pv>` is the PV name, `pvc-<uuid>`.

| Protocol | DSM objects | Names | PV `volumeHandle` |
| -------- | ----------- | ----- | ----------------- |
| iSCSI | a LUN and a target | LUN and target `k8s-csi-<pv>`; target IQN `iqn.2000-01.com.synology:<dsm hostname>.<pv>` | the LUN's UUID |
| NVMe-oF | a namespace and a subsystem | both `k8s-csi-<pv>`; NQN `nqn.2000-01.com.synology:<dsm hostname>.<pv>` | the namespace's UUID |
| NFS, SMB | a shared folder | `k8s-csi-<pv>` cut to 32 characters, e.g. `k8s-csi-pvc-a97354a8-c4df-4b63-b` | the shared folder's UUID |

- A share name keeps only part of the PV's UUID, so match it against the first 32 characters of `k8s-csi-<pv>`.
  The full share name, with its DSM path, is in the PV's `volumeAttributes` (`baseDir` for NFS, `source` for both).
- An NFS or SMB volume has no LUN or target: an audit of LUNs and targets alone reports every one of them as
  missing. List shared folders separately.
- An iSCSI LUN's description is the PVC's `<namespace>/<name>`.
- To get the LUNs a target maps from `SYNO.Core.ISCSI.Target` `list`, ask for `additional=["mapped_lun"]`; the
  answer has them under `mapped_luns`. DSM silently ignores unknown names, so asking for `mapped_luns` returns
  targets that look unmapped.

## Development

- `make build`: the driver and the `synocli` tool, in `bin/`. `VERSION` defaults to `git describe`.
- `make test`: unit tests.
- `make docker-build`: a local image.
- `make sanity`: the CSI sanity suite against a real DSM. Needs root, `config/client-info.yml`, and
  `test/sanity/sanity-test-secret-file.yaml` copied from its template; `SANITY_PROTOCOL` picks the protocol
  (default `smb`).
- `test/e2e/run.sh install|test|uninstall`: an end-to-end test of a CI-built image against a real DSM and
  cluster, installed as a second copy beside production ([test/e2e/values.yaml](test/e2e/values.yaml): its own
  driver name, classes and namespace, volumes on `/volume2`). `test` provisions, writes, restarts the node
  plugin, expands, snapshots and restores, runs NFS, kills the controller leader mid-provision, then deletes
  everything and checks that nothing is left on the nodes or DSM. Needs a DSM user in the administrators group;
  the script's header lists its environment. Run it before a release.

CI checks formatting, vets, builds, runs the unit tests and lints the chart on every push and pull request, and
publishes images for pushes.

To release, on `main`: add a `## vX.Y.Z` section to [CHANGELOG.md](CHANGELOG.md), set `version` and
`appVersion` in [deploy/helm/Chart.yaml](deploy/helm/Chart.yaml), commit, then tag `vX.Y.Z` and push the tag. CI
publishes the image and the chart, and creates the GitHub release with that CHANGELOG section as its notes.

## License

[Apache License 2.0](LICENSE). Original work copyright Synology Inc.; their copyright notices are kept in the
files they wrote.
