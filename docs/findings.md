# Findings

This file records where satisfying the VM API contract on KubeVirt took a real design decision, and what real runs found. Read it before changing the provider.

Verified against KubeVirt v1.10.0, CDI v1.66.1, Kubernetes v1.34 (kind), and the VM API at `feature/kubevirt-provider`.

## F1. The core did not see provider changes after readiness (fixed in the core)

The VM API core watched only `VirtualMachine`, and it stopped polling once the provider reported ready with an address. After that point, a power-off finishing or an address changing never reached the portable object until a full resync. The Proxmox provider worked around this with a "nudge" annotation.

This provider needs no workaround. The core now adds a metadata-only watch on each provider kind it adopts, and maps events through its owner reference. The core still imports no provider types. That is VM API commit `3beff36`, and its envtest fails before the fix and passes after it. The e2e power transitions are asserted on the portable object, with no edits to it.

## F2. A mistyped `infrastructureRef` was destructive (fixed in the core)

Deleting a portable VM used to delete whatever object its `infrastructureRef` named. The core now deletes a provider object only when one of these holds:

- it controls the object by UID, or
- the object is mutually linked and not yet controlled by anything.

That is the same commit as F1.

## F3. Host names must be DNS labels, so an FQDN is split

The KubeVirt VMI `hostname` field is validated as a DNS-1123 label (`vmi-create-admitter.go`). So:

- The first label of `network.hostName` becomes the VMI host name, which cloud-init receives as `local-hostname`.
- The full name is written as cloud-config `fqdn` (with `manage_etc_hosts`), but only when the provider generates the user-data.
- With user-supplied user-data, the domain part is reported as `UnsupportedByProvider`, because rewriting a user's cloud-config is not this provider's call.

## F4. A cloud-init volume must carry user-data, and network-data needs its own reference

KubeVirt rejects a NoCloud or ConfigDrive volume that has neither user-data nor network-data. It also reads network-data only when `networkDataSecretRef` is set. So:

- The derived Secret always has a `userdata` key, holding `#cloud-config {}` when nothing else is needed.
- Both references point at that Secret.

KubeVirt reads only fixed key names (`userdata`/`userData`, `networkdata`/`networkData`), so the user's Secret is copied into the derived one rather than referenced.

## F5. `inferFromVolume` and server-side apply do not mix

KubeVirt clears `instancetype.inferFromVolume` after applying it, so an SSA would re-assert the field on every reconcile. The provider instead reads the boot DataSource's `instancetype.kubevirt.io/default-instancetype` and `default-preference` labels itself, and writes explicit matchers.

## F6. `Soft` power-off cannot be expressed

KubeVirt always forces a stop after the grace period. A request to "fail if the guest refuses" therefore leaves the machine running, with `UpToDate=False/UnsupportedByProvider`. A hard kill the user ruled out would be worse. The AWS provider approximated `Soft` as `TrySoft`; this provider deliberately does not.

## F7. Suspend is pause

`Suspended` maps to the VMI pause subresource, which freezes the vCPUs but keeps the virt-launcher pod, its memory, and the node reservation. Only a `PausedByUser` pause is ever undone. `PausedIOError` is reported as such, and `PausedByMigrationMonitor` as `Migrating`. From a machine that is off, `Suspended` does not boot the guest just to freeze it.

## F8. Data must not be lost to garbage collection or re-creation

- **No `dataVolumeTemplates`.** Disks are standalone DataVolumes, because `dataVolumeTemplates` are deleted with the `kubevirt.io` VM.
- **No owner reference on a disk that must survive.** A disk with `deleteOnTermination: false` carries none, so `kubectl delete --cascade=foreground` on the `KubeVirtMachine` cannot reach it. The UID annotation still marks the disk as the machine's.
- **Removed disks are kept.** A disk removed from the spec is detached and retained. A list edit never destroys data.
- **Pinned PVC UID.** The PVC's UID is pinned once bound (later narrowed: pinned only once the DataVolume has `Succeeded`, F15). A replaced PVC, which CDI re-creates from a live DataVolume, is `DiskLost`, never silently a fresh copy of the image.

## F9. Hard stop ordering

Applying `runStrategy: Halted` first starts a graceful stop with the VMI's 180 s grace period. A later `stop{gracePeriod: 0}` guarded on "not terminating" would then be skipped. So the hard stop is issued before the apply, and the guard is "VMI active and its grace period is not already 0".

## F10. CDI authorizes clones as the provider

A tenant who can create a DataSource could point it at any PVC the provider can clone. The provider therefore refuses a DataSource whose data lives outside the machine's namespace, unless that namespace is listed in `--image-source-namespaces`. The e2e harness exercises this for real: the golden image lives in `golden-images`, and the provider holds `datavolumes/source` only there.

## F11. Environment: TLS-intercepting networks

On a network with a TLS-intercepting proxy, the Mac trusts the proxy's CA, but the kind node and CDI's importer do not. Image pulls then fail with `x509: certificate signed by unknown authority`. The harness installs an optional `EXTRA_CA_FILE` into the node, restarts containerd, and passes the CA to CDI through `certConfigMap`.

## F12. envtest has no garbage collector and no PVC-protection controller

Foreground deletion and the `kubernetes.io/pvc-protection` finalizer never complete in envtest, so the tests play those controllers explicitly. Do not read a stuck deletion in envtest as a provider bug.

## F13. CDI needs a StorageProfile that names an access mode

The portable API has no access-mode field, and it should not have one, so the provider creates DataVolumes through CDI's `storage` API and leaves the claim shape to CDI. CDI takes that shape from the StorageProfile of the StorageClass. For a provisioner CDI does not recognize, such as kind's local-path, the profile is empty, and every DataVolume is rejected with `ErrClaimNotValid: no accessMode specified in StorageProfile`.

That is an administrator's setting, and the e2e harness sets it:

```sh
kubectl patch storageprofile standard --type merge \
  -p '{"spec":{"claimPropertySets":[{"accessModes":["ReadWriteOnce"],"volumeMode":"Filesystem"}]}}'
```

The provider now copies CDI's condition message into `InfrastructureReady=False/Provisioning`, so the reason appears on the portable VM and not only on the DataVolume.

## F14. The readiness gate must not need leadership

The runnable that waits for the KubeVirt and CDI APIs also backs the readiness probe. As a leader-only runnable, it never ran on a standby replica, so a rolling update never completed: the new pod stayed not-ready forever. It now runs on every replica. Only the controller it registers needs leadership.

## F15. A PVC may be legitimately replaced while it is provisioning

Found on the first real clone. A cross-namespace clone, here from `golden-images` into `team-a`, is finished by CDI in the source namespace and then handed over by **re-creating** the target PVC (ObjectTransfer), so the PVC's UID changes once. The provider had pinned the UID as soon as the PVC was `Bound`, and it reported that normal hand-over as `DiskLost`. The UID is now pinned only after the DataVolume has `Succeeded`. From then on, a replaced PVC really is a lost disk. Regression test: `TestPVCReplacedWhileProvisioningIsNotLost`.

## F16. KubeVirt on Podman needs a rootful machine

Found on the first boot. virt-handler creates and chowns a tap device for each guest NIC. On a rootless Podman machine that fails with `failed to set up tun device, chown /proc/self/fd/N: operation not permitted`, and the VMI crashes on every start. The provider reported it correctly as `InfrastructureReady=False/ProviderError`, along with KubeVirt's start-failure count. `hack/e2e/up.sh` now refuses a rootless machine and says how to switch.

## F17. No vTPM on arm64

Found on the first rootful boot. KubeVirt's admission accepts `devices.tpm` on arm64, but arm64 QEMU has no TPM device model, so libvirt refuses the domain: `The QEMU executable /usr/libexec/qemu-kvm does not support TPM model tpm-crb`. The VMI crash-loops. Two changes followed:

- The provider now reports virt-handler's own sync-failure message, so the portable VM reads `ProviderError: KubeVirt cannot start the machine: ... tpm-crb`, instead of only a restart count.
- On arm64, `firmware.tpm`, like `firmware.secureBoot`, can only be verified in the `full` (x86) profile.

A future improvement would be to report `UnsupportedByProvider` up front from the cluster's default architecture (`KubeVirt.status.defaultArchitecture`).

## F18. Emulated arm64 needs a named CPU model

KubeVirt's arm64 default CPU mode is `host-passthrough`, which libvirt cannot offer under TCG: `CPU mode 'host-passthrough' for aarch64 qemu domain on aarch64 host is not supported by hypervisor`. The provider's new sync-failure reporting (F17) named this error on the portable VM on the first attempt.

The cluster-wide `cpuModel` setting does not help. KubeVirt v1.10 forces `host-passthrough` on arm64 (`pkg/defaults/arm64.go`), and admission rejects any other model ("currently, host-passthrough is the only model supported on Arm64"). **Stock KubeVirt therefore cannot run an arm64 guest without hardware virtualization**, which rules out every M1 and M2 Mac.

The e2e harness gets around this with a supported KubeVirt mechanism, scoped to the test environment:

- An `onDefineDomain` hook sidecar (feature gate `Sidecar`, `hack/e2e/manifests/tcg-cpu-hook.yaml`) rewrites `cpu mode="host-passthrough"` to `mode="maximum"` (QEMU `-cpu max`).
- Machines opt in through the new KubeVirt-only field `KubeVirtMachine.spec.templateAnnotations`.

Production clusters with KVM need none of this.

## F19. A condition message must not hide gaps behind a count

The first full e2e run showed that "first item (and N more)", as the AWS provider writes it, hid exactly the gap the test was looking for: "the storage class does not allow expansion" sat behind the FQDN note. `UpToDate` now lists every issue, most important first, separated by `; ` and capped at 2000 characters. The same run also showed a VMI being torn down reporting `Unknown`; it now reports `PoweredOn/Stopping`.

## F20. KubeVirt's `observedGeneration` is not "observed by the controller"

Found while verifying the architecture document against the live cluster. On the `kubevirt.io` VM, `status.observedGeneration` is "the generation observed by the vmi when started" (`kubevirt.io/api` v1.10 `core/v1/types.go`). It stays behind after any change that needs a restart, until the next power cycle. The provider read it as "KubeVirt has not caught up". So after a disk was added to a running machine, `UpToDate` reported `Pending` alongside the correct `RequiresPowerOff`. It also stayed `Pending` after an out-of-band edit that the provider had already reverted: `generation=6 observed=1 desired=6`.

The provider now reads `status.desiredGeneration`, which virt-controller sets when it syncs a generation. `RestartRequired` alone reports changes that wait for a restart. Regression test: `TestKubeVirtLagging`.

The live check also confirmed the day-2 disk path on a default KubeVirt v1.10 configuration, without the `DeclarativeHotplugVolumes` gate:

1. The DataVolume is provisioned.
2. Its volume is written into the VM template.
3. KubeVirt sets `RestartRequired` ("a non-live-updatable field was changed"), reported as `UpToDate=False/RequiresPowerOff`.
4. After `PoweredOff` and then `PoweredOn` on the portable object, the disk is attached and the status is `UpToDate=True/Applied`.

## F21. A disk or Secret name conflict did not stop the VM apply

Found by fact-checking `docs/architecture.md` against the code. Whether a reconcile was blocked was decided before disk reconciliation, and only `DiskLost` updated it afterwards. These were reported, but the `kubevirt.io` VM was still applied, naming the object it did not control:
- a foreign DataVolume under a child's name;
- a DataVolume create refused as unauthorized;
- a foreign Secret under the derived cloud-init name.

The rule is now narrower than "any blocking issue":
- A disk this machine cannot use (a foreign DataVolume, or a refused create) is never attached.
- It blocks the apply only when the VM must name it: at creation, or when it is already attached.
- After `ensureSecrets`, only the Secrets' own issues are checked.

A first version of the fix re-ran the blocking check over every issue. That froze the whole machine, power included, on a day-2 refusal such as a foreign DataVolume under a newly added disk, or a refused PVC growth. Regression tests:
- `TestForeignDiskOrSecretBlocksTheVM`, which fails without the fix;
- `TestDayTwoRefusalsDoNotFreezePower`, which caught the over-broad first version.

The same review found that, under `--watch-namespaces`, a DataSource that hops to another namespace was read through the cache. If the hop's namespace was not watched, the reconcile retried forever. That read is now live.

## F22. Direct edits to the derived VM are refused; force ownership stays

Edits that the provider then silently reverts are surprising, so `config/policy` adds a ValidatingAdmissionPolicy. It refuses spec changes, and removal of the machine label, on a provider-managed `kubevirt.io` VM, except from the provider and KubeVirt's own service accounts.

Two things found on the live cluster shaped it:
- **`virtctl` cannot be blocked at admission.** `virtctl start`, `stop` and `addvolume` are served by virt-api, an aggregated API server. Kube-apiserver admission sees only virt-api's resulting write, under virt-api's identity, and the provider's own hard stop takes the same path. Those edits pass and are reverted by the next reconcile, as verified with `virtctl stop`.
- **Force ownership is still required.** After a stop, `runStrategy` is co-owned by `vm-api-provider-kubevirt` (Apply), `virt-api` (Update) and `virt-controller` (Update). Without `ForceOwnership`, the provider's next apply changing `runStrategy` would be a conflict.

## F23. `desiredGeneration` stays behind while the machine is stopped

Found by an adversarial fact-check of `docs/architecture.md`, and confirmed on the e2e cluster (KubeVirt v1.10). virt-controller syncs `desiredGeneration` only while a VMI exists. Running a VM, stopping it and then editing its spec left `generation=5 desiredGeneration=4`. The F20 check would therefore report `UpToDate=Pending` for as long as the machine stayed off, after any change made while it was stopped. A stopped machine takes its whole spec at the next start, so this is not lag. `kubevirtLagging` now applies only while a VMI exists. Regression case: "edited while stopped" in `TestKubeVirtLagging`.

## F24. Long names and quota refusals

Found by the 2026-11-29 design review (architecture §13.1, R9 and R12).

- **Long names.** Object names may be 253 characters, but the provider wrote the `KubeVirtMachine` and portable VM names raw as label values, which are limited to 63. Every apply failed with `InvalidConfiguration`.
  - The `KubeVirtMachine` CRD now refuses a name longer than 63 characters. Its label is used to map child events back to the machine, so it cannot be hashed.
  - A longer portable VM name is written as a prefix plus a hash (`naming.go:labelValue`).
  - Regression tests: `TestLongNames` (envtest, which fails without the fix) and `TestLabelValue`.
- **Quota refusals.** ResourceQuota admission refuses with 403, which was classified as `Unauthorized`, a blocking reason. `exceeded quota` is now `WaitingForCapacity`: retried, and non-blocking, except for a derived Secret, which still blocks the apply. `failed quota` (requests or limits missing) is `InvalidConfiguration`. Regression test: `TestClassify`. The Secret case has no test, because envtest does not compute quota usage.

## Real-run result

On 2026-11-20, `make e2e` ran on kind with Podman (rootful, 5 CPUs, 7.5 GiB) on an M1 Pro, with KubeVirt v1.10.0 in emulation, CDI v1.66.1, Multus v4.3.2, and a Fedora 44 arm64 guest. All 8 scenarios passed in 170 s. (A ninth, the admission-policy check, was added with F22; the latest run, at `3c9e3b1` on 2026-11-29, passed all 9 in 206 s.)

- Ready with addresses
- guest configuration over SSH
- bridge reachability
- suspend and resume
- graceful power off and on
- reported growth limit
- hard power off
- deletion with retention
