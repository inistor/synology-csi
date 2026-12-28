# Changelog

Each release publishes the image `ghcr.io/inistor/synology-csi:<version>` and the chart
`oci://ghcr.io/inistor/charts/synology-csi` at the same version.

## v0.2.0

Several fixes are ported from the forks of Chris Guidry (chrisguidry/synology-csi) and dhkim
(walnutkim/synology-csi); each commit credits its source.

### Data safety

- An unstage whose iSCSI logout fails now fails, so the kubelet retries it, instead of reporting success with
  the session still logged in. A target or session that is already gone counts as logged out.
- A failed or timed-out iSCSI session listing is no longer read as "no sessions": login, logout, rescan,
  unstage and expansion stop with an error instead of acting on it.
- An `iscsiadm` that does not return is stopped after 3 minutes, instead of holding the node plugin's operation
  forever.

### Reliability

- After a kubelet restart, staging a volume whose staging path is already mounted answers at once, without a
  DSM lookup or an iSCSI login, so a slow or unreachable DSM no longer fails volumes already in use.
- A LUN already mapped to its target is not mapped again.
- iSCSI volumes are looked up with one LUN list instead of one DSM call per LUN.
- The DSM session id is locked, and only one re-login runs at a time when DSM ends the session.
- Logging in to a target that already has a session also sets it to manual startup.

### Chart

- `controller.podDisruptionBudget` adds a PodDisruptionBudget for the controller; values.yaml shows
  anti-affinity for more than one replica.
- The resizer runs with `--handle-volume-inuse-error=false`: the driver expands volumes online.
- The node-driver-registrar runs with a restricted security context.
- A VolumeSnapshotClass added without `deletionPolicy` now gets `Delete` instead of failing the install, and an
  entry with nothing under it is an empty class.

### Requirements

- The image moves to Alpine 3.25, whose btrfs-progs 7.3 creates btrfs filesystems with the block group tree.
  New btrfs volumes need Linux 6.1 or later to mount read-write; existing volumes are unchanged.
- The driver's DSM user must be in the administrators group (now stated in the README).

### Other

- Kubernetes client libraries 0.38, gRPC 1.86, golang.org/x/sys 0.51.
- `test/e2e/run.sh`: an end-to-end test against a real DSM, installed beside an existing driver. This release
  passed it against an RS422+ (DSM 7) on Kubernetes 1.38 with kernel 6.8.
- CI runs `go vet` and lints the chart with Helm 3 and Helm 4.

## v0.1.1

- `controller.extraArgs` passes extra arguments to each controller sidecar (`provisioner`, `attacher`,
  `resizer`, `snapshotter`), e.g. `--worker-threads` to cap how many volume operations run against DSM at once.
  Nothing is added unless set.

## v0.1.0

First release of the fork, branched from SynologyOpenSource/synology-csi v1.4.0 and run in production before
release. Upgrading an upstream release in place keeps existing volumes; see "Upgrading from the upstream chart" in
the README.

### Data safety

- An iSCSI target is no longer logged out while its device is still in use, which forced mounted btrfs
  filesystems read-only; a LUN's buffers are flushed before logout.
- ReadWriteMany is refused for iSCSI and NVMe volumes with a filesystem, which several nodes mounting at once
  corrupt. Use NFS or SMB for ReadWriteMany.
- Volumes are no longer deleted while still attached: the driver advertises `PUBLISH_UNPUBLISH_VOLUME`.
- A second controller call for a volume still being worked on is refused instead of run alongside the first.
- After a node plugin restart, unmounting a volume on the host now reaches the plugin, so its target can be
  logged out.

### Reliability

- A failed or incomplete DSM listing no longer reads as "volume gone" or "snapshot gone": the call fails with
  `Unavailable` and is retried, instead of leaking LUNs, targets or snapshots on DSM or creating duplicates.
- Deleting an iSCSI volume removes its target before its LUN, so a failure partway no longer leaves targets
  behind until DSM runs out of them.
- Attaching records only the target being attached instead of running a discovery that records every target
  on the DSM; detaching removes the target's node records.
- A panic in any request fails only that request, instead of killing the node plugin mid-operation.
- DSM requests time out, reuse connections and send parameters in the POST body; the driver exits when it can
  log in to no DSM.
- Volume stats come from the mount, with no DSM call.
- NodeUnpublishVolume says why a target path could not be removed.

### Features

- btrfs works again: the image is built on Alpine and ships `btrfs-progs`, `e2fsprogs`, `xfsprogs` and the NFS,
  CIFS and NVMe tools.
- NFS: `nfsClientAllowlist` StorageClass parameter; `mountPermissions` honours setuid, setgid and sticky digits;
  a pod's `fsGroup` applies to NFS and SMB volumes; new NFS shares are created without the Recycle Bin.
- `node.iscsiReplacementTimeout` sets how long an iSCSI session waits for a lost path before failing I/O.
- `driverName` lets a second copy of the driver run beside an existing one.

### Packaging

- The Helm chart is the only install path, for Kubernetes 1.35+, with current CSI sidecars, leader election and
  a non-root controller; the snapshotter runs inside the controller Deployment.
- Go module renamed to `github.com/inistor/synology-csi`; Go 1.27 and current dependencies.
- Multi-arch images (amd64, arm64, arm/v7) and the chart are published to GHCR.
