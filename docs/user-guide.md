# User guide

## Linking the two objects

You create two objects in the same namespace:

- the portable `virtualmachines.vm-api.io`, with `spec.infrastructureRef: {apiGroup: infrastructure.kubevirt.vm-api.io, kind: KubeVirtMachine, name: <name>}`;
- a `KubeVirtMachine` with the annotation `vm-api.io/virtual-machine: <name>`.

Until both name each other, the provider creates nothing. `InfrastructureReady` says which half is missing: `NotLinked`, `ParentMissing`, or `NotMutual`.

## What maps to what

| Portable field | KubeVirt | Not applied / blocked when |
|---|---|---|
| `powerState: PoweredOn` | `runStrategy` = `spec.runStrategy` (`Always` by default); a user-paused VMI is unpaused | — |
| `powerState: PoweredOff` | `runStrategy: Halted` | — |
| `powerState: Suspended` | VMI `pause`; the pod, its memory and the node reservation are **held** | From a machine that is off: stays off, `UpToDate=False/InvalidPowerTransition` |
| `powerOffMode: TrySoft` | ACPI shutdown, forced after `terminationGracePeriodSeconds` (180) | — |
| `powerOffMode: Hard` | `stop` subresource with `gracePeriod: 0` | — |
| `powerOffMode: Soft` | — | `UnsupportedByProvider`: KubeVirt always forces after the grace period, so the machine is **left running** |
| `instanceType.name` | `spec.instancetype` (kind from `spec.instancetypeKind`) | Missing instancetype: `ReferenceNotFound` |
| `instanceType.resources` | `domain.cpu.sockets`, `domain.memory.guest` | — |
| `instanceType` unset | instancetype from the boot DataSource's `instancetype.kubevirt.io/default-instancetype` label | No label: `InvalidConfiguration` |
| `firmware.type` | `bootloader.bios` / `bootloader.efi` (persistent NVRAM) | Set after creation and different from the running firmware: `UnsupportedByProvider` |
| `firmware.secureBoot` | `efi.secureBoot` + SMM (always written explicitly) | x86 only in KubeVirt |
| `firmware.tpm` | `devices.tpm.persistent: true` | Needs `vmStateStorageClass` in the KubeVirt CR |
| `bootDisk.source.image` | DataVolume `sourceRef` → `cdi.kubevirt.io/DataSource` | Another kind: `InvalidConfiguration`. Missing: `ReferenceNotFound`. Source namespace not allowed: `InvalidConfiguration` |
| `*.source.snapshot` | DataVolume `source.snapshot` (`snapshot.storage.k8s.io/VolumeSnapshot`) | Another kind: `InvalidConfiguration` |
| `*.source.blank` | DataVolume `source.blank` | — |
| `*.sizeGiB` | DataVolume request. On day 2, the PVC request is patched when it grows | StorageClass without expansion: `UnsupportedByProvider`. While growing: `Resizing` |
| `*.storageClassName` | DataVolume `storage.storageClassName` | — |
| `*.volumeAttributesClassName` | PVC `spec.volumeAttributesClassName` | Pruned by the server: `UnsupportedByProvider`. Changing: `Modifying` |
| `*.deleteOnTermination` | `false` gives the disk no owner reference, and it is kept with label `…/retained-from` | — |
| `disks[]` added / removed | Added: attached once provisioned (`DiskProvisioning`). Removed: detached and **kept** | Existing foreign DataVolume: `NameConflict` |
| `network.interfaces[]` with no `network` | the pod network, masquerade (only the first such interface) | Further such interfaces: `UnsupportedByProvider` |
| `network.interfaces[].network` | Multus `networkName: <ns>/<name>`, bridge binding | A kind other than `k8s.cni.cncf.io/NetworkAttachmentDefinition`: `InvalidConfiguration` |
| `addresses`, `gateway4/6`, `dhcp4/6`, `nameservers`, `searchDomains` | cloud-init network-config v2. NICs are matched by a deterministic MAC; gateways get metric `100+index` | Addresses, gateways or DHCPv6 on the pod network: `UnsupportedByProvider`. A bare IP on a bridge: `InvalidConfiguration` |
| `publicIP: true` | — | `UnsupportedByProvider` (use a Service) |
| `network.hostName` | VMI `hostname` = first label. An FQDN goes into generated cloud-config | FQDN plus your own `userData`: `UnsupportedByProvider` (set `fqdn` in your user-data) |
| `bootstrap.cloudInit.userData` / `networkData` | copied into Secret `<vm>-cloudinit` under the keys `userdata` / `networkdata` | Your `networkData` supersedes the rendered network fields, which are listed as not applied |
| `sshPublicKeys` | Secret `<vm>-ssh` + `accessCredentials` (NoCloud, ConfigDrive or guest agent) | — |
| `failureDomain` | `nodeSelector[failureDomainTopologyKey]` | No matching node: `WaitingForCapacity` |
| `scheduling.spot` | — | `UnsupportedByProvider` |
| `tags` | labels on the `kubevirt.io` VM, DataVolumes and PVCs | Invalid label or reserved prefix: `UnsupportedByProvider` |

## KubeVirtMachine spec

Every field is optional, and the controller never writes them.

| Field | Default | Meaning |
|---|---|---|
| `instancetypeKind` | `VirtualMachineClusterInstancetype` | The kind `instanceType.name` resolves to |
| `preference` | from DataSource labels | KubeVirt preference |
| `runStrategy` | `Always` | Used while the machine is on (`RerunOnFailure` keeps a guest-initiated shutdown down) |
| `terminationGracePeriodSeconds` | 180 | How long `TrySoft` waits |
| `evictionStrategy` | cluster default | Passed through |
| `failureDomainTopologyKey` | `topology.kubernetes.io/zone` | Node label for `failureDomain` |
| `nodeSelector`, `tolerations`, `priorityClassName` | — | Passed through |
| `interfaces[]` | — | Per interface: `binding` (`Masquerade`/`Bridge`), `model`, `macAddress` |
| `sshKeyPropagation` | follows `cloudInitDataSource` | `NoCloud`, `ConfigDrive`, or `QemuGuestAgent` with `users` |
| `cloudInitDataSource` | `NoCloud` | `NoCloud` or `ConfigDrive` |

## Status

| Field | Value |
|---|---|
| `providerID` | `kubevirt://<namespace>/<vm>` |
| `powerState` | `PoweredOn`, `PoweredOff`, `Suspended` |
| `addresses` | one `InternalIP` per VMI interface address, attributed to the portable interface; link-local addresses dropped |
| `providerMetadata` | `kubevirt.io/node`, `printable-status`, `guest-os`, `agent-connected`, `instancetype-revision`, `migration-target-node` |

`InfrastructureReady` means converged to the desired power state and healthy. A machine stopped on purpose is `True/Stopped`. While it is not converged, the reasons are:

- **Getting there:** `Provisioning`, `Starting`, `Stopping`, `Resuming`.
- **Running, but not usable:** `NotReady`, `PausedIOError`.
- **Platform problems:** `WaitingForCapacity`, `StorageNotReady`, `ProviderError`, `GuestShutdown`.

A ResourceQuota that refuses a disk, Secret or resize is reported in `UpToDate` as `WaitingForCapacity` and retried. A `KubeVirtMachine` name may be at most 63 characters, because it is written as a label value on every child object. The `vm-api.io` VM's name may be longer: its label value on the children is then shortened, keeping a prefix and adding a hash.
- **Blocking issues:** `DiskLost`, and the blocking reasons above, such as `ReferenceNotFound` and `NameConflict`.

## Retained disks

A retained disk keeps its DataVolume and PVC, labelled `infrastructure.kubevirt.vm-api.io/retained-from: <machine>`. To reattach it, create a machine of the same name whose disk has the same name, source and storage class. The disk is then re-adopted. A different source is reported as `NameConflict`, and old data is never attached under a new source.
