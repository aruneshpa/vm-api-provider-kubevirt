# Architecture: the VM API provider for KubeVirt

| | |
|---|---|
| **Status** | `v1alpha1` prototype, for review. It has not been released or run in production. |
| **Verified against** | KubeVirt v1.10.0, CDI v1.66.1, Multus v4.3.2, Kubernetes v1.34 (kind), VM API `feature/kubevirt-provider` |
| **Provider commit** | `3c9e3b1` (code); see git log for doc-only updates. `make e2e` passed all 9 scenarios at this commit on 2026-11-29. |
| **Proposed changes** | §16: a KubeVirt VM template on `KubeVirtMachine`, and a portable-precedence rule for the VM API contract. Spec `002-kubevirtmachine-template`. **Not implemented.** Everything not marked *Proposed* describes the code as it is. |
| **Audience** | KubeVirt maintainers and reviewers, and anyone evaluating where this sits relative to KubeVirt |

This document describes what the provider does and how it does it. It also lists what the provider does not do, and how far each claim has been tested. Every non-obvious claim names the function or the finding (`docs/findings.md`, F1–F24) that supports it, so it can be checked. Where something has not been verified, the document says so.

## 1. Summary

**This is not a fork of KubeVirt, and it does not replace any part of it.** The provider is a translator that sits above KubeVirt, in the same place an infrastructure provider sits in Cluster API.

```mermaid
flowchart TB
    U["User, GitOps, or a higher-level controller"]
    subgraph VMAPI["VM API: portable and platform-neutral"]
        P["vm-api.io VirtualMachine"]
        CORE["VM API core controller"]
    end
    subgraph PROV["This provider: translation only"]
        KVM["KubeVirtMachine CRD"]
        CTRL["KubeVirtMachine controller"]
    end
    subgraph KV["Upstream KubeVirt and CDI, unmodified"]
        VM["kubevirt.io VirtualMachine"]
        VMI["VirtualMachineInstance"]
        DV["CDI DataVolume and PVC"]
        VL["virt-controller, virt-handler, virt-launcher, libvirt, QEMU"]
    end
    U --> P
    U --> KVM
    CORE -. "adopts, mirrors status, coordinates delete" .-> KVM
    CTRL -- "reads spec" --> P
    CTRL -- "server-side apply, subresources" --> VM
    CTRL -- "create" --> DV
    VM --> VMI --> VL
```

- **It uses upstream KubeVirt as is.** The e2e harness installs the KubeVirt v1.10.0 and CDI v1.66.1 release manifests from GitHub releases (`hack/e2e/up.sh`). It does not patch, rebuild, or reconfigure them beyond ordinary administrator settings:
  - in the KubeVirt CR: `vmStateStorageClass`, plus `useEmulation: true` and the `Sidecar` feature gate for the laptop profile;
  - in CDI: `claimPropertySets` on the StorageProfile of kind's `local-path` class, which CDI does not recognize (F13).
- **It only consumes KubeVirt's public API.** It imports the Go types `kubevirt.io/api` and `kubevirt.io/containerized-data-importer-api`. It contains:
  - no virt-handler, virt-launcher, libvirt, or QEMU code;
  - no admission webhooks;
  - no CRDs in KubeVirt's API groups;
  - no node agents.

  The whole provider is about 2,900 non-blank, non-comment lines of Go, including its CRD types but excluding tests and generated deepcopy code.
- **Its imperative calls are three KubeVirt subresources:** `virtualmachines/stop` (for a hard stop), `virtualmachineinstances/pause`, and `virtualmachineinstances/unpause` (`internal/kubevirt/client.go`). Everything else goes through ordinary objects: server-side apply of a `kubevirt.io` VirtualMachine, creation of CDI DataVolumes and Secrets, and metadata and size patches on those DataVolumes and their PVCs.
- **KubeVirt does all the virtualization:** scheduling, the virt-launcher pod, the domain, devices, live migration, instancetypes and preferences, cloud-init delivery, and so on. CDI does all the disk provisioning: import, clone, and the snapshot source.

**How this differs from the vSphere case.** On vSphere, VM Operator already was the Kubernetes controller for VMs, and it was adapted, with small changes, to serve the VM API contract itself. Here KubeVirt was not changed at all. A separate translator does that job, on top of KubeVirt's public API. The VM Operator-equivalent path for KubeVirt would be KubeVirt serving the contract natively, which §14 discusses as the first alternative. This provider exists because KubeVirt does not serve the contract today, not because it re-implements KubeVirt. §16.6 explains why native support is the goal and this shim is a transition path.

### 1.1 Where it makes decisions of its own

A reviewer should know where the provider does more than pass a value through. Each of these was a deliberate choice, with a reason:

| What | Why | Reference |
|---|---|---|
| It reads the DataSource labels `instancetype.kubevirt.io/default-instancetype` and `default-preference` itself, instead of setting `inferFromVolume`. | KubeVirt clears `inferFromVolume` after applying it, so a server-side apply would re-assert it on every reconcile. | F5, `resolve.go:defaultsFromImage` |
| It renders cloud-init `network-config` v2 from the portable network fields. | The portable API expresses static addresses, gateways, DHCP and DNS. KubeVirt delivers network-data but does not author it. | `cloudinit.go:renderNetworkData` |
| It copies the user's cloud-init Secret into a derived Secret. | KubeVirt reads only fixed key names (`userdata`/`userData`, `networkdata`/`networkData`), and the portable API lets users choose the key. | F4, `controller.go:ensureSecrets` |
| Unless `KubeVirtMachine.spec.interfaces[].macAddress` overrides it, it derives a MAC address for each NIC: `02:` plus 40 bits of SHA-256 over the machine UID and the interface name. | The rendered network-config matches NICs by MAC, because the order in which a guest enumerates NICs is not under the provider's control. | `intent.go:deterministicMAC` |
| It maps VMI phase and conditions onto its own reason vocabulary. | The VM API status contract has a fixed shape. The mapping is a first-match table (§8.1). | `observe.go:observe` |
| It uses standalone DataVolumes, not `dataVolumeTemplates`. | Templates are deleted with the VM, which cannot honor `deleteOnTermination: false`. | F8, `disks.go` |

None of these replaces a KubeVirt mechanism for KubeVirt users. They exist only on the path from the portable object to KubeVirt.

## 2. Context: VM API in one paragraph

VM API (`vm-api.io/v1alpha1`) defines a portable `VirtualMachine`:
- compute sizing and firmware;
- a boot disk and data disks;
- network interfaces with addressing, and DNS;
- cloud-init bootstrap and SSH keys;
- desired power state, failure domain, scheduling hints, and tags.

The VM API core controller is generic and never imports provider types. It adopts a provider object named by `spec.infrastructureRef`, mirrors a fixed set of status paths (the "status contract") back onto the portable object, and coordinates deletion. Providers for vSphere (VM Operator), AWS and Proxmox are referenced in `docs/findings.md` (F1, F6, F19) as prior art; this is the KubeVirt one. In the vocabulary of Cluster API, the portable object is the `Machine`, the core is the Machine controller, and `KubeVirtMachine` is the infrastructure machine.

## 3. Components and deployment

```mermaid
flowchart LR
    subgraph POD["Deployment vm-api-provider-kubevirt, one replica, leader election"]
        direction TB
        CORE["core controller: vm-api-virtualmachine, optional, --enable-vm-api-core"]
        WAIT["API waiter: runs on every replica, backs readyz"]
        PC["controller: kubevirtmachine"]
        WAIT -- "registers once KubeVirt and CDI APIs are served" --> PC
    end
    POD -- "watch and list" --> API[("kube-apiserver")]
```

| Piece | Code | Notes |
|---|---|---|
| Manager binary | `cmd/manager/main.go` | Flags: `--leader-elect`, `--enable-vm-api-core` (default true), `--watch-namespaces`, `--image-source-namespaces`, `--max-concurrent-reconciles` (default 4), `--sync-period` (default 10m). |
| VM API core controller | `vmcore.AddToManager`, from the VM API module | **Optional.** By default it is bundled into the provider's process (`config/default`), for a one-step install. With `--enable-vm-api-core=false` (`config/provider-only`), the provider runs alone, alongside a core deployed on its own. Either way, exactly one core must run against a cluster's `vm-api.io` objects. See §3.1. |
| API waiter | `controllers/controllers.go:waiter` | Polls discovery every 10 s for `virtualmachines.kubevirt.io`, `virtualmachineinstances.kubevirt.io` and `datavolumes.cdi.kubevirt.io`, then registers the provider controller. Until then, `/readyz` fails and names what is missing. It runs on every replica, so a standby becomes ready (F14). |
| KubeVirtMachine controller | `controllers/kubevirtmachine/` | Code layout: `intent` reads, `resolve` checks references, `disks`, `render` (a pure function), `cloudinit`, `naming`, `controller` (apply and power), `observe`, `conditions`, `delete`. |
| CRD | `config/crd/bases/infrastructure.kubevirt.vm-api.io_kubevirtmachines.yaml` | `KubeVirtMachine`, short name `kvm`, category `vm-api` |

### 3.1 Where the core runs

The VM API core is a separate controller with its own binary in the VM API repository. Nothing in its design ties it to a provider's process. This repository offers two packagings:

| Packaging | Install | Use when |
|---|---|---|
| Bundled, the default | `kubectl apply -k config/default`: the provider, the core, and both CRDs | This is the only provider in the cluster. |
| Provider only | `kubectl apply -k config/provider-only`: the provider with `--enable-vm-api-core=false`, and only the `KubeVirtMachine` CRD | The core, and with it the `vm-api.io` CRD, is installed separately, for example because several providers share a cluster. |

The core and the provider can run in different pods. The objects they act on cannot be split, though:
- `infrastructureRef` has no namespace or cluster field, so the portable VM and its `KubeVirtMachine` must be in one namespace on one API server.
- The `KubeVirtMachine` and the `kubevirt.io` VM it owns must also share a namespace.

Running the portable objects in one cluster and the VMs in another would need either a provider that writes to a remote cluster, or a cross-cluster reference in the core's contract. Neither exists today (§13).

Watches set up by the provider controller (`controller.go:SetupWithManager`):

| Kind | How it is mapped | Predicate |
|---|---|---|
| `KubeVirtMachine` | itself | The generation or annotations changed. Status writes do not retrigger. |
| `kubevirt.io` VirtualMachine | through its controller owner reference | none |
| `VirtualMachineInstance`, `DataVolume`, `PersistentVolumeClaim` | through the label `infrastructure.kubevirt.vm-api.io/machine` | none |
| `vm-api.io` VirtualMachine | through `spec.infrastructureRef`, when it names a `KubeVirtMachine` | The generation changed. |

The core adds a metadata-only watch on each provider kind it adopts, mapped through the owner reference it sets. That is how provider status changes reach the portable object without the core importing provider types (F1).

## 4. Object model

### 4.1 What the user creates, and what the provider creates

The user creates two objects in one namespace, and **each must name the other**:

```yaml
apiVersion: vm-api.io/v1alpha1
kind: VirtualMachine
metadata: {name: web, namespace: team-a}
spec:
  infrastructureRef: {apiGroup: infrastructure.kubevirt.vm-api.io, kind: KubeVirtMachine, name: web}
  # ... portable fields ...
---
apiVersion: infrastructure.kubevirt.vm-api.io/v1alpha1
kind: KubeVirtMachine
metadata:
  name: web
  namespace: team-a
  annotations: {vm-api.io/virtual-machine: web}
spec: {}   # KubeVirt-only settings, all optional
```

A one-sided reference creates nothing (`controller.go:parent`). The `InfrastructureReady` condition then reports `NotLinked`, `ParentMissing` or `NotMutual`. A reference by itself is not consent to be taken over.

The provider then creates these objects:

```mermaid
flowchart LR
    P["vm-api.io VirtualMachine web"]
    K["KubeVirtMachine web"]
    V["kubevirt.io VirtualMachine web"]
    I["VirtualMachineInstance web"]
    B["DataVolume web-boot"]
    D1["DataVolume web-disk-data"]
    PB["PVC web-boot"]
    PD["PVC web-disk-data"]
    S1["Secret web-cloudinit"]
    S2["Secret web-ssh"]
    P -- "controller owner ref, set by core" --> K
    K -- "controller owner ref" --> V
    V -- "KubeVirt" --> I
    K -- "controller owner ref, only if deleteOnTermination" --> B
    K -. "no owner ref when deleteOnTermination is false; the UID annotation, on every disk, still marks it" .-> D1
    B -- "CDI" --> PB
    D1 -- "CDI" --> PD
    K -- "controller owner ref" --> S1
    K -- "controller owner ref" --> S2
    V -. "references" .-> B
    V -. "references" .-> D1
    V -. "references" .-> S1
    V -. "references" .-> S2
```

An arrow from an owner to a dependent means a controller owner reference. Dotted arrows are references or deliberate non-ownership.

### 4.2 Names, labels and annotations

Child names are computed only from the `KubeVirtMachine` name and UID, plus the portable disk or interface name, so a reconcile whose status write was lost finds the same objects again (`naming.go`). A portable name that is not a valid DNS label is sanitized and given a hash suffix.

| Object | Name | Notes |
|---|---|---|
| `kubevirt.io` VirtualMachine | the `KubeVirtMachine` name, if that is a DNS-1123 label | Otherwise the name is sanitized, truncated, and given `-<5 hex chars of hash(UID)>`. Any child name below that would exceed 63 characters is shortened the same way. A portable disk or interface name that has to be sanitized gets a hash of the portable name, not of the UID (`naming.go:componentName`). |
| Boot DataVolume and PVC | `<vm>-boot` | |
| Data DataVolume and PVC | `<vm>-disk-<disk>` | The `disk-` infix keeps a data disk named `boot` distinct. |
| Secrets | `<vm>-cloudinit`, `<vm>-ssh` | |
| VM volumes | `boot`, `disk-<disk>`, `cloudinit` | |

The VM, its VMI template, the DataVolumes and the Secrets carry the label `infrastructure.kubevirt.vm-api.io/machine=<KubeVirtMachine>` and the label `vm-api.io/virtual-machine=<portable VM>`. The provider labels PVCs with the machine label and the tags only (`disks.go`); whether CDI copies the other DataVolume labels onto the PVC was not checked. Disks also carry these annotations:
- `…/machine-uid`, which records ownership even when there is no owner reference;
- `…/source-fingerprint`, a hash of the source kind, source name and storage class;
- `cdi.kubevirt.io/storage.bind.immediate.requested: "true"`.

A retained disk gets the label `…/retained-from=<machine>` on both its DataVolume and its PVC.

> **Note on naming collisions.** The portable kind and KubeVirt's kind are both called `VirtualMachine`, and they usually share a name in the same namespace. Both CRDs currently declare the short names `vm` and `vms`. On the test cluster, `kubectl get vm` resolves to `kubevirt.io` and prints `Warning: short name "vm" could also match lower priority resource virtualmachines.vm-api.io`. See §13.1.

## 5. Integration points with KubeVirt

This is the complete list of what the provider reads or writes in KubeVirt, CDI and the storage and network APIs. It comes from the RBAC markers in `controller.go` and the code paths that use them, except `datavolumes/source`, which an administrator grants (see its row). The ClusterRole also covers `events`, the leader-election `leases`, `KubeVirtMachines`, and the `vm-api.io` VirtualMachines, including the permissions the bundled core needs (§10.1).

| API | Verbs | Used for |
|---|---|---|
| `kubevirt.io` `virtualmachines` | get, list, watch, create, patch, delete | Server-side apply of the desired VM (field manager `vm-api-provider-kubevirt`, `ForceOwnership`), and a foreground delete on teardown |
| `kubevirt.io` `virtualmachineinstances` | get, list, watch | Observation only. The provider never writes a VMI. |
| `subresources.kubevirt.io` `virtualmachines/stop` | update | Hard power-off: `{gracePeriod: 0}` |
| `subresources.kubevirt.io` `virtualmachineinstances/pause`, `/unpause` | update | `Suspended`, and resume |
| `cdi.kubevirt.io` `datavolumes` | get, list, watch, create, patch, delete | One DataVolume per disk. Patches touch only labels, annotations and owner references. |
| `cdi.kubevirt.io` `datasources` | get, list, watch | Resolve the boot image, its default-instancetype and default-preference labels, and the namespace its data lives in |
| `cdi.kubevirt.io` `datavolumes/source` | create, **only in allowlisted namespaces, granted by the administrator** | CDI's clone authorization (§10.2) |
| `instancetype.kubevirt.io`, all four kinds | get, list, watch | Existence check for `instanceType.name` and the preference |
| `""` `persistentvolumeclaims` | get, list, watch, patch | Read the UID, which is pinned in `KubeVirtMachine.status.disks[].pvcUID`. Patch labels, grow the request (day 2), and set `volumeAttributesClassName`. |
| `snapshot.storage.k8s.io` `volumesnapshots` | get | Existence check for a snapshot source |
| `k8s.cni.cncf.io` `network-attachment-definitions` | get | Existence check for a Multus network |
| `storage.k8s.io` `storageclasses` | get, list, watch | `allowVolumeExpansion` before growing a disk |
| `""` `secrets` | get, create, update, patch, delete | Read the user's cloud-init Secrets (uncached), and write the derived Secrets |

What it does **not** use:
- `dataVolumeTemplates`
- `inferFromVolume`
- `spec.running`, which is deprecated; it uses `runStrategy`
- the `start`, `restart`, `migrate`, `addvolume` and `removevolume` subresources
- VirtualMachineSnapshot, VirtualMachineRestore, VirtualMachineClone and VirtualMachineExport
- VMI presets
- any KubeVirt webhook or KubeVirt configuration write

### 5.1 What the provider writes on the `kubevirt.io` VM

`render.go:renderVM` is a pure function: the same inputs always produce the same object, and it is golden-tested in `testdata/golden/`. It sets these fields:

| Field | Value |
|---|---|
| `metadata.labels` | the child labels, plus the portable `tags` |
| `metadata.ownerReferences` | the `KubeVirtMachine`, as controller |
| `spec.runStrategy` | `Halted`, or `KubeVirtMachine.spec.runStrategy` (`Always` by default) |
| `spec.instancetype`, `spec.preference` | when sized by name, or from the DataSource labels |
| `template.metadata.labels`, `.annotations` | the child labels, plus `KubeVirtMachine.spec.templateAnnotations` |
| `template.spec.hostname` | the first DNS label of `network.hostName` (F3) |
| `template.spec.terminationGracePeriodSeconds` | 180, or the `KubeVirtMachine` override |
| `template.spec.nodeSelector`, `tolerations`, `priorityClassName`, `evictionStrategy` | the failure domain plus the passthroughs |
| `template.spec.domain.cpu` (`sockets=N`, `cores=1`, `threads=1`), `domain.memory.guest` | when sized by `resources` |
| `template.spec.domain.firmware`, `features.smm`, `devices.tpm` | from `firmware` |
| `template.spec.domain.devices.disks`, `template.spec.volumes` | the attached disks, plus the `cloudinit` volume |
| `template.spec.domain.devices.interfaces`, `template.spec.networks` | from `network.interfaces` |
| `template.spec.accessCredentials` | when `sshPublicKeys` is set |

Rows not shown above, but also written: `bootOrder` (1 on the boot disk; or, when the boot disk is blank, 2 on the boot disk and 1 on the first NIC), the empty `disk: {}` target on each disk, an empty `domain.resources: {}`, and `domain.features` written whole, which includes `acpi: {}`, when Secure Boot is on (`testdata/golden/`). Beyond these, the provider sets nothing else. Fields it does not set are not owned by its field manager, and other writers keep them. That was verified on the live cluster: an out-of-band `autoattachSerialConsole: false` survived reconciles.

**The KubeVirt CRD lists are atomic.** `volumes`, `networks`, `domain.devices.disks` and `domain.devices.interfaces` have no `x-kubernetes-list-type`, so server-side apply treats each as atomic. Because the provider applies with `ForceOwnership`, **it is the sole writer of those four lists**. Verified live: a volume and disk added with `kubectl patch` were removed within seconds, and the VM's generation went up by 2. This is intended, since the portable object is the source of truth. It also means some KubeVirt workflows that edit these lists on the VM conflict with the provider (§12.3). Direct user edits to the spec are now refused up front by an admission policy, rather than accepted and then reverted (§10.4).

## 6. Reconcile loop

Each reconcile of a `KubeVirtMachine` (`controller.go:reconcileNormal`) runs these steps:

```mermaid
flowchart TD
    A["Get KubeVirtMachine; if deleting, run the delete path"] --> B["Ensure finalizer"]
    B --> C{"Mutually linked?"}
    C -- no --> C1["InfrastructureReady=False; stop"]
    C -- yes --> D["readIntent: Invalid and Unsupported recorded, never fails"]
    D --> E["Get kubevirt.io VM and VMI; foreign VM is a NameConflict"]
    E --> F["applyObservedPower"]
    F --> G["resolve references"]
    G --> H["reconcileDisks"]
    H --> H2["Attach rule, see below"]
    H2 --> I{"Blocked?"}
    I -- no --> J["ensureSecrets"]
    J --> J2{"Secret conflict?"}
    J2 -- no --> K["renderVM, a pure function"]
    K --> L["powerBeforeApply"]
    L --> M["server-side apply of the kubevirt.io VM"]
    M --> N["powerAfterApply"]
    I -- yes --> O
    J2 -- yes --> O
    N --> O["Lag checks: desiredGeneration, RestartRequired, backoff"]
    O --> P["observe, then write status"]
    P --> Q["Requeue"]
```

The steps in more detail:
- **Stop when not linked.** Without a mutual link, `InfrastructureReady=False` reports `NotLinked`, `ParentMissing` or `NotMutual`, and nothing else happens.
- **`readIntent`** combines the portable spec and the `KubeVirtMachine` spec into an intent.
- **`applyObservedPower`** settles two cases that depend on the running state: a Soft power-off is refused while the VM runs, and `Suspended` is blocked while it is off.
- **`resolve`** checks the DataSource and the namespace allowlist, the snapshot, the NAD, the instancetype and preference, the StorageClass, and the user's Secrets.
- **`reconcileDisks`** creates missing DataVolumes, adopts its own or reports a conflict, pins PVC UIDs, grows disks, sets the VAC, and retains removed disks.
- **Attach rule.** A disk this machine cannot use is never attached. That is a disk whose DataVolume belongs to someone else, or whose create was refused. It blocks the apply only if the VM must name it: before the first boot, or when it is already attached. A day-2 disk is just left out.
- **Blocked** means one of:
  - a blocking issue from intent or resolve (`InvalidConfiguration`, `Unauthorized`, `ReferenceNotFound`, or a `NameConflict` on the VM);
  - an unusable disk the VM must name;
  - `DiskLost`.
- **Secret conflict** means `ensureSecrets` itself found a blocking issue, for example a foreign Secret under the derived name.
- **On a block, the provider writes nothing to the VM**, but status is still observed and written.
- **`powerBeforeApply`** issues a hard stop, or unpauses before a graceful stop. **`powerAfterApply`** pauses or unpauses.
- **Requeue** happens at `nextAttempt` while backing off, after 30 s while not `Ready` or not `UpToDate`, and otherwise only on events.

The loop has these properties:
- **Level-triggered and idempotent.** Every imperative operation is decided from observed state, so a lost status write never repeats it (`powerBeforeApply`).
- **No silent drops, with one known exception.** A portable field the provider cannot honor goes into `UpToDate=False/UnsupportedByProvider`, with the field path and the reason (`intent.go`). The exception is in §13, item 12.
- **Rejections are not hammered.** If KubeVirt rejects the payload as invalid (`422`, `400`, or a webhook denial), its hash is recorded. The same payload is not re-sent for 15 minutes, or until it changes (`applyVM`).
- **Imperative operations back off.** A failed stop, pause or unpause backs off exponentially from 30 s to 15 min, and the backoff is recorded in status (`recordOp`).

## 7. End-to-end workflows

### 7.1 Create

```mermaid
sequenceDiagram
    autonumber
    actor U as User
    participant API as kube-apiserver
    participant C as VM API core
    participant P as KubeVirt provider
    participant CDI as CDI
    participant KV as KubeVirt

    U->>API: create vm-api.io VirtualMachine and KubeVirtMachine
    C->>API: add finalizer to the portable VM
    C->>API: set controller owner ref on KubeVirtMachine, add metadata watch for its kind
    P->>API: add finalizer to KubeVirtMachine
    P->>API: create DataVolumes, boot from DataSource and data blank
    CDI->>API: clone or import into the PVCs
    P->>API: create the cloudinit and ssh Secrets
    P->>API: server-side apply of kubevirt.io VM, runStrategy Always, volumes referencing the DataVolumes
    Note over P: status Provisioning while the boot DataVolume is not Succeeded, with CDI's progress and messages
    KV->>API: VMI scheduled, virt-launcher pod started, guest boots
    P->>API: status powerState PoweredOn, addresses, providerID, InfrastructureReady True Running, UpToDate True Applied
    C->>API: mirror onto portable VM status Ready, InfrastructureReady, UpToDate, powerState, addresses
```

Every disk listed before the first boot is attached from the start. The VMI waits for its DataVolumes in the usual KubeVirt way.

### 7.2 Day 2

| Change on the portable object | What happens | Verified |
|---|---|---|
| `powerState` set to `PoweredOff`, with `TrySoft` | `runStrategy: Halted`. KubeVirt shuts the guest down through ACPI and forces it off after `terminationGracePeriodSeconds`. | e2e |
| `powerState` set to `PoweredOff`, with `Hard` | `stop{gracePeriod: 0}` **before** the apply, then `Halted` (F9) | e2e (outcome and timing). The zero grace period: envtest. The ordering: **none** |
| `powerState: Suspended` | `pause` after the apply | e2e |
| `powerState` back to `PoweredOn` | `runStrategy` from the `KubeVirtMachine` (`Always` by default), and `unpause` for a `PausedByUser` VMI | e2e |
| a disk added to `disks[]` | The DataVolume is created and attached once it has `Succeeded`. On a default KubeVirt v1.10 configuration, KubeVirt sets `RestartRequired`, which is reported as `UpToDate=False/RequiresPowerOff`. A power cycle attaches the disk. | live (F20) |
| a disk removed from `disks[]` | The disk is detached and **retained**, even when `deleteOnTermination` is true. A list edit never destroys data. | envtest |
| `sizeGiB` increased | The PVC request is patched (it is never shrunk), and `Resizing` is shown until capacity catches up. A StorageClass without `allowVolumeExpansion` gives `UnsupportedByProvider`. | envtest for growth. In e2e, the assertion accepts either the refusal or `growing`, so it does not prove the refusal path. The refusal: **none** |
| `volumeAttributesClassName` | The PVC's `volumeAttributesClassName` is patched, and `Modifying` is shown until it is current. Pruning by the server is detected. | **not tested** |
| CPU or memory | written to the VM template. KubeVirt decides between a live update and `RestartRequired`. | **not verified** |

### 7.3 Delete

Two finalizers are involved. The core acts first, by deleting the `KubeVirtMachine`. Its own finalizer is removed last, once the `KubeVirtMachine` is gone.

```mermaid
sequenceDiagram
    autonumber
    actor U as User
    participant C as VM API core
    participant P as KubeVirt provider
    participant KV as KubeVirt and CDI

    U->>C: delete the vm-api.io VirtualMachine
    Note over C: mayDeleteProvider: it controls the KubeVirtMachine by UID,<br/>or they are mutually linked and it has no controller
    C->>P: delete KubeVirtMachine, held by the provider's finalizer
    P->>KV: foreground-delete the kubevirt.io VM
    loop every 2 s until the VM and VMI are gone
        P->>KV: get the VM and VMI
    end
    P->>KV: delete owned DataVolumes, which are deleteOnTermination true and not retained
    P->>KV: retain the others: drop owner ref and UID annotation,<br/>label retained-from on DataVolume and PVC
    P->>P: delete the cloudinit and ssh Secrets, remove the finalizer
    C->>C: KubeVirtMachine gone: remove the finalizer
```

These rules hold during deletion:
- **No guest writes to a disk that is being deleted.** The VM is deleted first and waited for.
- **A mistyped `infrastructureRef` is never destructive.** The core deletes only a provider object it controls, or one that is mutually linked and has no controller yet (F2). Anything else is left alone, and the core records a `ProviderNotOwned` warning event.
- **Retained disks can be re-adopted.** A new machine whose disk computes the same DataVolume name and has the same source fingerprint re-adopts the disk. The fingerprint covers the source kind, source name and storage class. A different source is reported as `NameConflict`, so old data is never attached under a new source. Two caveats:
  - Re-adoption keys on name and fingerprint only. `adoptOrConflict` does not check the UID annotation for a retained disk, whether it was retained on day 2 (annotation kept) or at delete (annotation stripped). Any `KubeVirtMachine` in that namespace that computes the same name can therefore re-adopt the disk.
  - Names long enough to get a UID-hash suffix never match again (§4.2).

### 7.4 Out-of-band events

| Event | Behavior | Verified |
|---|---|---|
| The `kubevirt.io` VM is deleted directly | It is re-created against the same standalone DataVolumes, and data survives. | envtest |
| The `KubeVirtMachine` is deleted directly | Normal teardown (§7.3). The portable VM stays, reporting `NotAdopted: provider object not found`. | code path only |
| A provisioned PVC is deleted or replaced | `DiskLost` blocks further writes. The provider never re-creates the disk from its image (F8). | envtest |
| A PVC is re-created by CDI during a cross-namespace clone (ObjectTransfer) | Not a loss. The UID is pinned only after the DataVolume has `Succeeded` (F15). | e2e and envtest |
| The VM's spec is edited directly by a user | Refused at admission (§10.4). Before the policy existed, the four atomic lists were reverted on the next reconcile (§5.1). | live, and e2e for the refusal |
| The VM's spec is changed through `virtctl` (`start`, `stop`, `addvolume --persist`) | Allowed at admission, because the write arrives as KubeVirt's virt-api. The provider reverts it on the next reconcile. | live (`virtctl stop`) |
| The guest shuts itself down | With `Always`, KubeVirt restarts it (KubeVirt behavior, not tested here). With `RerunOnFailure`, it stays down and is reported as `GuestShutdown`. | unit (the `GuestShutdown` mapping) |
| The provider is down | KubeVirt keeps running the guests. Only reconciliation and status reporting pause. | by design |

## 8. Status and conditions

The provider writes the contract paths on `KubeVirtMachine.status`, and the core copies them onto the portable object (`contract.ReadStatus`):

| Contract path | Value |
|---|---|
| `providerID` | `kubevirt://<namespace>/<vm>` |
| `powerState` | `PoweredOn`, `PoweredOff`, `Suspended`, or empty while provisioning |
| `addresses[]` | One `InternalIP` for each address on each VMI interface, attributed to its portable interface. Link-local addresses (IPv6 `fe80::/10` and IPv4 `169.254.0.0/16`) are skipped, and addresses are reported only while the VMI runs. |
| `providerMetadata` | `kubevirt.io/node`, `printable-status`, `agent-connected`, `guest-os`, `instancetype-revision`, `migration-target-node` |
| condition `InfrastructureReady` | Converged to the desired power state and healthy (§8.1) |
| condition `UpToDate` | Everything requested has been applied (§8.2) |

On the portable object, **both `Ready` and `InfrastructureReady` mirror the provider's `InfrastructureReady`**. `Ready` means "converged to what was asked", so a machine stopped on purpose reads `Ready=True/Stopped`. That is the contract's meaning of the condition, not a statement that the guest is up.

### 8.1 `InfrastructureReady`: first match wins

`observe.go:observe` evaluates these rows top-down:

| # | Observed | powerState | Ready | Reason |
|---|---|---|---|---|
| 1 | The VM has a deletion timestamp | last value | False | `Deleting` |
| 2 | Never booted, not running, and there is no VM, or the boot DataVolume has not succeeded, or the VM is `WaitingForVolumeBinding` | — | False | `Provisioning` (with CDI's progress and condition message) |
| 3 | Not running, and the VM is `PvcNotFound` or `DataVolumeError` | Off | False | `StorageNotReady` |
| 4 | The VMI is terminating and not yet final | On | False | `Stopping` |
| 5 | The VMI is paused with `PausedIOError` | Suspended | False | `PausedIOError` |
| 6 | Running and migrating, or paused by the migration monitor | On | True | `Migrating` |
| 7 | Paused, and `Suspended` is desired | Suspended | True | `Suspended` |
| 7′ | Paused, and `Suspended` is not desired | Suspended | False | `Resuming` |
| 8 | Running, Off desired, Soft withheld | On | True | `Running` |
| 9 | Running, Off desired | On | False | `Stopping` |
| 10 | Running, and the VMI is `Ready` | On | True | `Running` |
| 10′ | Running, and the VMI is not `Ready` | On | False | `NotReady` |
| 11 | No VMI, or a final VMI, with Off desired, or `Suspended` desired with no active VMI | Off | True | `Stopped` |
| 12 | VMI `Synchronized=False` with a message | Off | False | `ProviderError` (virt-handler's message, F17) |
| 13 | No VMI, and the VM is `CrashLoopBackOff` | Off | False | `ProviderError` (fail count and retry time) |
| 14 | VMI `Succeeded` under `RerunOnFailure` | Off | False | `GuestShutdown` |
| 15 | The VM is `Unschedulable`, or the VMI has `PodScheduled=False/Unschedulable` | Off | False | `WaitingForCapacity` |
| 16 | No VMI, a final VMI not matched above (for example under `Always`), or a VMI in Pending, Scheduling, Scheduled or an unset phase | Off | False | `Starting` |
| — | anything else | — | Unknown | `Unknown` |

Decisions use the VMI's phase and conditions. The VM's `printableStatus` is used only among not-ready outcomes, to choose a reason and whether `powerState` is empty or `PoweredOff`. It is never used to decide that the machine is running or ready, because it is a lagging summary. The most important blocking issue (§6) replaces this result in two cases: when no VM exists yet, and whenever that issue is `DiskLost` (`controller.go:setStatus`).

### 8.2 `UpToDate`

`UpToDate=True/Applied` means that nothing is outstanding. Otherwise the reason is the most important issue, in this order:

`Unauthorized` > `InvalidConfiguration` > `ReferenceNotFound` > `NameConflict` > `UnsupportedByProvider` > `InvalidPowerTransition` > `WaitingForCapacity` > `RequiresPowerOff` > `DiskProvisioning` > `Resizing` > `Modifying` > `Pending`

The message lists **every** issue, most important first, separated by `; ` and capped at 2000 characters (F19). It is not "first item and N more", because a count would hide the gap a user is looking for.

Two reasons sit outside that order:
- `ProviderError`, from a failed imperative operation (a stop, pause or unpause);
- `DiskLost`.

Either one becomes the reason only when nothing in the ordered list applies (`conditions.go:upToDateCondition`).

Before the machine has been compared with the portable object, the condition is `UpToDate=Unknown/NotObserved`. That happens when the two objects are not mutually linked, or when no VM exists yet and there are no issues.

How the outstanding issues are detected:
- `RequiresPowerOff` comes from the VM's `RestartRequired=True` condition, with KubeVirt's message appended.
- `WaitingForCapacity` in `UpToDate` comes from a ResourceQuota refusal (`exceeded quota`) of a child create or patch. It is retried and does not block the machine, except for a derived Secret, which blocks the apply so the VM never names a Secret that does not exist (F24). A quota that demands requests or limits the object does not set (`failed quota`) is `InvalidConfiguration`.
- `Pending` means `status.desiredGeneration < metadata.generation` on the VM while a VMI exists: virt-controller has not synced the latest change yet. With no VMI, KubeVirt does not sync generations at all, and a stopped machine takes its whole spec at the next start, so nothing is pending (F23). `observedGeneration` is deliberately not used. In KubeVirt it is the generation the running VMI was started from, and it stays behind after any change that needs a restart (F20).

## 9. Field mapping and support

How far each row has been verified:

- **e2e**: `make e2e` or the recorded demo, on kind with rootful Podman and KubeVirt in emulation on Apple Silicon (arm64, no KVM), with a Fedora 44 guest. The guest checks run inside it over SSH.
- **live**: checked by hand on that same cluster.
- **envtest**: a real API server with the KubeVirt and CDI CRDs, but no KubeVirt or CDI controllers.
- **unit**: Go tests with no API server: rendering (golden files), intent reading, naming, and the observation tables. The recorded demo asserts nothing, so no row relies on it.
- **none**: not exercised.

| Portable field | KubeVirt mapping | Not applied, or blocked, when | Verified |
|---|---|---|---|
| `instanceType.resources` | `domain.cpu.sockets`, `domain.memory.guest` | — | e2e (boots). The rendered values: envtest and golden |
| `instanceType.name` | `spec.instancetype`, with the kind from `KubeVirtMachine.spec.instancetypeKind` | The instancetype is missing: `ReferenceNotFound` | **none** |
| `instanceType` unset | the instancetype from the DataSource label `default-instancetype` | The label is absent: `InvalidConfiguration` | unit (rendering, with the instancetype injected). The `default-instancetype` label lookup and the missing-label error: **none** |
| preference | `KubeVirtMachine.spec.preference`, or the DataSource label `default-preference` | — | envtest (the DataSource label). `spec.preference`: **none** |
| `firmware.type: UEFI` | `bootloader.efi`, `persistent: true` (needs `vmStateStorageClass`) | A change of `type` is refused at admission by the VM API CRD. A `type` first set after creation that disagrees with what the machine runs: `UnsupportedByProvider` | e2e (`/sys/firmware/efi`). The refusals: **none** |
| `firmware.type: BIOS` | `bootloader.bios` | the same | unit |
| `firmware.secureBoot` | `efi.secureBoot`, `features.smm` | x86 only in KubeVirt | unit (**not on a cluster**) |
| `firmware.tpm` | `devices.tpm.persistent: true` | arm64 QEMU has no TPM model (F17) | unit (**not on a cluster**) |
| `bootDisk.source.image` | a DataVolume `sourceRef` to `cdi.kubevirt.io/DataSource`, which must be in the machine's namespace | Another kind: `InvalidConfiguration`. Source namespace not allowed: `InvalidConfiguration` | e2e (cross-namespace clone) |
| `*.source.snapshot` | a DataVolume `source.snapshot` in the same namespace | Another kind: `InvalidConfiguration` | unit (wrong-kind rejection only). Rendering: **none** |
| `*.source.blank` | a DataVolume `source.blank`. A blank boot disk puts the first NIC first in the boot order. | — | e2e (data disk). The boot order: golden only |
| `*.sizeGiB` | the DataVolume `storage.resources.requests`; grown on the PVC on day 2 | No expansion: `UnsupportedByProvider` | e2e (initial size). Growth: envtest. The refusal: **none** |
| `*.storageClassName` | the DataVolume `storage.storageClassName`. CDI's StorageProfile supplies access and volume modes (F13). | — | e2e |
| `*.volumeAttributesClassName` | the PVC's `spec.volumeAttributesClassName` | Pruned by the server: `UnsupportedByProvider` | **none** |
| `*.deleteOnTermination: false` | no owner reference, and retained on delete | — | e2e |
| first interface with no `network` | the pod network, masquerade | Further such interfaces: `UnsupportedByProvider`. Addresses, gateways or DHCPv6 on it: `UnsupportedByProvider` | e2e |
| `interfaces[].network` | Multus `networkName: <ns>/<name>`, bridge binding | Kinds other than `k8s.cni.cncf.io/NetworkAttachmentDefinition`: `InvalidConfiguration` | e2e |
| `addresses`, `gateway4/6`, `dhcp4/6` | cloud-init network-config v2, matched by MAC. Gateway route metrics are `100+index`. | A bare IP without a prefix on a bridge: `InvalidConfiguration` | e2e (IPv4 static, route). IPv6: unit |
| `nameservers`, `searchDomains` | network-config `nameservers` | — | e2e (search domain) |
| `publicIP: true` | — | `UnsupportedByProvider` ("expose the VM with a Service") | unit |
| `network.hostName` | VMI `hostname` = the first label. An FQDN goes into generated cloud-config. | An FQDN together with user-supplied `userData`: `UnsupportedByProvider` | e2e |
| `bootstrap.cloudInit.userData` | copied to the `userdata` key of `<vm>-cloudinit`, NoCloud by default | — | e2e |
| `bootstrap.cloudInit.networkData` | copied to the `networkdata` key. It supersedes the rendered network-config, and `UpToDate` notes it (naming categories of field, not each field set). | — | unit |
| `sshPublicKeys` | `<vm>-ssh` and `accessCredentials`, propagated by NoCloud (default), ConfigDrive, or QEMU guest agent | — | e2e (NoCloud). ConfigDrive: unit (intent only). Guest agent: **none** |
| `failureDomain` | `nodeSelector[topology.kubernetes.io/zone]`, with the key overridable | No node matches: `WaitingForCapacity` | e2e (single node). The key override: **none**. `WaitingForCapacity`: unit |
| `scheduling.spot` | — | `UnsupportedByProvider` | unit |
| `tags` | labels on the VM, DataVolumes and PVCs | Not a valid label, or a reserved prefix: `UnsupportedByProvider` | unit (rejection; labels on the VM and DataVolumes, through golden files). PVC labels: **none** |
| `powerState`, `powerOffMode` | §7.2 | `Soft` while running: withheld, `UnsupportedByProvider` (F6). `Suspended` from off: `InvalidPowerTransition` | e2e (TrySoft, Hard, suspend). Soft withheld: envtest. Suspend from off: unit (the intent flag; the `InvalidPowerTransition` reason: **none**) |

`KubeVirtMachine.spec` settings, which have no portable equivalent:
- `instancetypeKind`
- `preference`
- `runStrategy`: `Always` or `RerunOnFailure`
- `terminationGracePeriodSeconds`
- `evictionStrategy`
- `failureDomainTopologyKey`
- `nodeSelector`, `tolerations`, `priorityClassName`
- `interfaces[]`: per-interface `binding`, `model` and `macAddress`
- `sshKeyPropagation`
- `cloudInitDataSource`
- `templateAnnotations`

The controller never writes any of these. The resolved desired state is the `kubevirt.io` VM itself, which is fully inspectable.

## 10. Security model

### 10.1 RBAC

The provider runs under one ClusterRole (`config/rbac/role.yaml`). Two points need a reviewer's attention:

- **Secrets, cluster-wide:** get, create, update, patch and delete. The provider creates derived Secrets in every namespace it manages, and they hold a copy of the user's cloud-init data. Secrets are read **uncached** (`cmd/manager/main.go`), so the provider needs only `get` on them, not list or watch. `--watch-namespaces` narrows the caches, **but not the ClusterRole**. An administrator who wants namespace-scoped RBAC must swap in Roles by hand; no manifest does that today.
- **The ClusterRole includes the VM API core's permissions**, for the bundled core. That covers writes to `vm-api.io` VirtualMachines, and `delete` on `KubeVirtMachines`. `config/provider-only` still carries them; trimming them for that mode is a follow-up. The provider controller itself needs only get, list and watch on `vm-api.io` VirtualMachines.

The provider never creates pods, and it needs no `pods` access.

### 10.2 Cloning: the confused-deputy guard

CDI authorizes a clone as the identity that creates the DataVolume, which is this provider. Without a check, anyone able to create a DataSource could clone a PVC out of any namespace the provider can reach. `resolve.go:checkImageNamespace` therefore refuses an image whose data lives outside the machine's namespace, unless that namespace is listed in `--image-source-namespaces`. The check follows one DataSource-to-DataSource hop, which is CDI's own limit.

The administrator also grants `create` on `datavolumes/source` **only** in those namespaces (F10). The e2e harness does exactly this for `golden-images`.

CDI also accepts `create pods` in the source namespace as clone permission for a PVC source (for a snapshot source it needs `create` on both pods and PVCs; `authorize_utils.go` in the CDI API module), so the provider must not be given pods access elsewhere.

### 10.3 Other guards

- Tags cannot set labels with the prefix `kubevirt.io/` or `vm-api.io/`, or keys containing `.kubevirt.vm-api.io/` (`intent.go:readPlacement`).
- No object the provider did not create is ever adopted. A `kubevirt.io` VM, DataVolume or Secret with a colliding name is reported as `NameConflict`. The VM is not applied if it would have to name that object. A foreign DataVolume under a disk added on day 2 is only left out of the VM, so the rest of the machine, including power, stays controllable (F21). Before its first apply, the provider re-reads the live object, so server-side apply cannot silently adopt one (`applyVM`). The one deliberate exception is re-adopting a retained disk (§7.3).

### 10.4 Admission policy: the derived VM cannot be edited directly

`config/policy/provider-owned-vm.yaml` is a ValidatingAdmissionPolicy. It is in-tree (Kubernetes 1.30 or newer), runs no webhook server, and does not depend on the provider being up. Both `config/default` and `config/provider-only` install it.

It matches UPDATEs of `kubevirt.io` VirtualMachines that carry the label `infrastructure.kubevirt.vm-api.io/machine`. For a request from anyone other than the exempt identities:
- **A change to `spec` is denied.** The message names the portable VM to edit instead.
- **Removing the machine label is denied**, because that would take the VM out of the policy's scope.
- **Metadata and status changes are allowed:** finalizers, garbage collection, other labels, and KubeVirt's status writes.

Exempt from the policy:
- **The provider's service account.**
- **Every service account in the `kubevirt` namespace** (`system:serviceaccount:kubevirt:*`), which is where KubeVirt's components run. Status writes never reach the policy at all, because it matches `virtualmachines`, not `virtualmachines/status`. `virtctl start`, `stop` and `addvolume` are served by KubeVirt's aggregated API server, virt-api. Kube-apiserver admission does not see those subresource calls; it sees only virt-api's resulting write, under virt-api's own identity. That write cannot be told apart from KubeVirt's internal writes. The provider's own hard stop takes this path too.

So `virtctl` changes to the VM are still accepted, then reverted by the provider. On OpenShift Virtualization, KubeVirt runs in `openshift-cnv`; edit the policy's `kubevirtServiceAccounts` variable to match.

The policy does not cover the VMI. KubeVirt already rejects most VMI spec changes, and it changes the VMI spec itself for live updates and hotplug, so a rule there would break KubeVirt's own behavior. The provider never writes VMIs.

The policy does not let the provider drop `ForceOwnership`. Verified live: after a stop, `runStrategy` is co-owned by `vm-api-provider-kubevirt` (Apply), `virt-api` (Update) and `virt-controller` (Update). An apply without force would then fail with a conflict on the next power-on (F22).

## 11. Scale and performance characteristics

These are design facts, not measurements. **No load testing has been done.**

- **Caches, cluster-wide unless `--watch-namespaces` is set:** typed informers for `KubeVirtMachine`, `vm-api.io` VirtualMachine, `kubevirt.io` VirtualMachine, VMI, DataVolume, **all PVCs**, DataSource, the four instancetype and preference kinds, and StorageClass. On clusters with many unrelated PVCs, the PVC informer dominates memory.
- **Live reads, never cached:** Secrets, NetworkAttachmentDefinitions and VolumeSnapshots, which are read as unstructured objects.
- **The core** reads the `KubeVirtMachine` live as unstructured, plus a metadata-only informer for it.
- **Concurrency:** 4 `KubeVirtMachine` reconciles in parallel by default.
- **Polling:**
  - the provider: every 30 s while a machine is not `Ready` or not `UpToDate`;
  - the core: every 10 s while the portable VM is not ready and has no address;
  - a full resync every 10 min.
- **Write amplification:** on a reconcile with no change, the server-side apply is a no-op, and status is written only if it changed (`writeStatus`).

## 12. What you give up, and what keeps working

### 12.1 What the portable API cannot express

The portable API is a common denominator across vSphere, AWS, Proxmox and KubeVirt. Much of KubeVirt is unreachable through it:

- Reachable through `KubeVirtMachine.spec`: run strategy, eviction strategy, tolerations, priority class, NIC model and binding, MAC, cloud-init datasource, SSH propagation, and VMI-template annotations (for example hook sidecars).
- **Reachable only through a named instancetype or preference (`instanceType.name`):** GPUs, host devices, hugepages, dedicated CPU placement, IO threads, and launch security. These are fields of `VirtualMachineInstancetype` in `kubevirt.io/api` v1.10 (`instancetype/v1beta1/types.go`). This is the intended escape hatch: KubeVirt's own instancetype mechanism, not a provider field. **Not exercised in any test.**
- **Not reachable:**
  - containerDisk, CD-ROM, LUN and hostDisk volumes;
  - virtiofs and filesystem devices;
  - SR-IOV and other non-bridge or non-masquerade bindings (passt, for example);
  - more than one pod-network interface;
  - watchdogs, input devices, and graphics settings beyond KubeVirt's defaults;
  - CPU models and features (except through an instancetype or preference);
  - a NUMA topology.

**Proposed (§16):** a KubeVirt VM template on `KubeVirtMachine` would make most of the "not reachable" list reachable: containerDisk, configMap and similar volumes, virtiofs, CPU model and pinning, NUMA, hugepages, GPUs and host devices without an instancetype, and watchdogs and other devices. Three things would stay out of reach. NIC kinds other than Masquerade and Bridge, and a second pod-network interface, would stay unreachable because NICs remain portable-owned. A CD-ROM backed by a containerDisk would become reachable, but LUN disks and anything else that needs a PVC-backed volume would not, because PVC and DataVolume volumes stay portable-owned.

### 12.2 What keeps working on the `kubevirt.io` VM directly

These act on the VMI, or are read-only, and do not edit the provider-owned VM fields:
- `virtctl console`, `vnc`, `ssh`, `scp` and `port-forward`;
- live migration (`VirtualMachineInstanceMigration`). It is observed and reported as `Migrating`. **Unit-tested only**; the test cluster has one node.
- `kubectl get` and `describe`, metrics, and events.

### 12.3 What conflicts with the provider

- **Direct edits to the VM's spec** are refused by the admission policy (§10.4). **Persistent volume hotplug** (`virtctl addvolume --persist`) passes admission as virt-api, and is then reverted (§5.1). Add disks through the portable `disks[]` instead.
- **`VirtualMachineRestore`** rewrites the VM's volumes to point at restored PVCs. The provider would re-apply its own DataVolume names. **This is unverified**: no test has been run. It is expected to conflict, so treat restore as unsupported.
- **`VirtualMachineClone`** produces a new VM that the provider does not own. It does not interfere, but the clone is not portable.
- **`virtctl start` and `stop`** change `runStrategy` through virt-api. They are reverted to the portable intent on the next reconcile; verified live for `virtctl stop`. Use the portable `powerState` instead.

## 13. Known issues and open questions

These are listed so that reviewers do not have to find them.

1. **The `vm` and `vms` short names collide.** Both CRDs declare them, the kinds share the name `VirtualMachine`, and the objects usually share a name. `kubectl get vm` resolves to KubeVirt with a warning. Proposal: drop the short names from the `vm-api.io` CRD. That is a one-marker change in the VM API core (`virtualmachine_types.go`), plus regenerating its CRD and the copy in `config/crd/vm-api/`. Not yet made.
2. **Core packaging.** The core is bundled by default, which is a packaging choice, not a requirement (§3.1). To run several providers in one cluster, deploy the core on its own and every provider with `--enable-vm-api-core=false`. The VM API repository ships the core binary (`controller/main.go`) but no deployment manifests yet, and that binary has no leader election, so it should run as a single replica for now.
3. **The ClusterRole is cluster-wide even with `--watch-namespaces`**, and it includes Secret writes (§10.1).
4. **The provider is the sole writer of the VM's spec.** The admission policy refuses direct user edits, but `virtctl` edits arrive as virt-api and can only be reverted afterwards (§10.4). That still rules out persistent hotplug, and probably restore (§12.3). Two KubeVirt-side improvements would help:
   - Keyed lists (`listType=map` by `name`), so other writers could own their own entries.
   - virt-api passing through the original user's identity, so admission could tell a user's `virtctl` from KubeVirt.
5. **arm64:**
   - KubeVirt accepts `devices.tpm` on arm64, but libvirt then refuses the domain (F17). The provider could report `UnsupportedByProvider` up front from `KubeVirt.status.defaultArchitecture`; today it surfaces virt-handler's error instead.
   - Stock KubeVirt v1.10 cannot run an arm64 guest without KVM (F18). The laptop profile uses an `onDefineDomain` hook sidecar, which production clusters do not need.
6. **It has never run on x86 or KVM.** The `full` profile has not run: `hack/e2e/up.sh` then installs KubeVirt without emulation, and `test/e2e/e2e_test.go` adds Secure Boot and TPM. Nor have multi-node failure domains, live migration, VolumeAttributesClass, snapshot sources, ConfigDrive, guest-agent SSH, instancetype names, or tag labels on PVCs. §9 has the per-row status.
7. **Retained-disk re-adoption keys on name and fingerprint only** (§7.3).
8. **The portable API has no restart operation.** A reboot is a power-off followed by a power-on.
9. **No cross-cluster placement.** The portable VM, its `KubeVirtMachine` and the KubeVirt VM must all live in one cluster (§3.1). There are two possible future designs:
   - The provider object stays local and the provider writes to a remote KubeVirt cluster, using a kubeconfig the provider holds. That keeps the core unchanged.
   - The contract gains a cross-cluster reference, which the core would need a client for.
10. **A blocking issue also freezes power.** The blocking reasons (`Unauthorized`, `InvalidConfiguration`, `ReferenceNotFound`, `NameConflict`, `DiskLost`), together with an unusable disk the VM must name and a derived-Secret name conflict, skip the whole apply of the KubeVirt VM (`controller.go`, the `if !blocked` block). `runStrategy` is part of that apply, and the stop, pause and unpause calls (`powerBeforeApply`, `powerAfterApply`) are inside the same block. On an existing VM, a blocking issue therefore also stops `powerState` changes from taking effect, for example a bare IP with no prefix on a bridge network, or a `failureDomain` that contradicts `nodeSelector`. `UnsupportedByProvider` does not block, and does not freeze power. F21 narrowed which disk and Secret conflicts block, but did not separate power. §16.4 proposes a separate apply for power.
11. **The rule for overlapping settings is the provider's own, not the contract's.** There are two overlaps today, both refused rather than resolved silently:
    - `KubeVirtMachine.spec.nodeSelector` against the portable `failureDomain`. A disagreement is reported as `InvalidConfiguration` (`intent.go`).
    - Portable `tags` against the provider's own labels. Tag keys starting with `kubevirt.io/` or `vm-api.io/`, or containing `.kubevirt.vm-api.io/`, are not applied, and are reported as `UnsupportedByProvider`.

    The VM API contract says nothing about such overlaps, so another provider could resolve them differently. §16.1 proposes a contract rule.
12. **A `firmware.type` set after creation is dropped silently until the first boot.** If the VM exists without a bootloader and has never booted (`status.effectiveFirmware` is empty), `firmwareToRender` clears the type without adding an issue (`controller.go`). After the first boot, a disagreeing type is reported as `UnsupportedByProvider`. Fix: report it as `RequiresPowerOff` or `UnsupportedByProvider` in that window too.

### 13.1 Open findings from the design review (2026-11-29)

An adversarial review of both repositories found these. R9 and R12 are fixed; the rest are open. R1–R4 are scheduled as a follow-up; R1 and R2 need a VM API contract and core change, so they will get their own spec. **Confirmed** means it was checked against the code; **plausible** means it follows from KubeVirt or Kubernetes semantics but was not reproduced. Several assume tenants can write `vm-api.io` VMs and `KubeVirtMachines` but not `kubevirt.io` VMs or Secrets, which is the model the admission policy implies. Where tenants hold both, the security impact is lower.

| # | Severity | Finding | Status |
|---|---|---|---|
| R1 | High | **`UpToDate` and `Ready` can briefly report a stale result as current.** The core stamps mirrored conditions with the generic VM's `generation` (`virtualmachine_controller.go`, `setCondition(..., vm.Generation, ...)`), but nothing says which generic generation the provider acted on. After an edit, the core can mirror the provider's previous `UpToDate=True` under the new generation, so `kubectl wait --for=condition=UpToDate` succeeds early. The provider also reads `RestartRequired` and the lag check from the VM as it was before its own apply. A contract change is needed: providers report the generic generation they acted on, and the core reports `Unknown` until it catches up. | Confirmed; follow-up |
| R2 | High | **`kubectl delete <vm-api VM> --cascade=orphan` still deletes the `KubeVirtMachine`, and with it the backend VM and any `deleteOnTermination` disks.** The orphan finalizer strips the owner reference, and `mayDeleteProvider` then sees "mutually linked, no controller", the pre-adoption case, and deletes. Fix in the core: record adoption durably, and honor orphan propagation. | Confirmed; follow-up |
| R3 | High | **References are re-resolved on every reconcile, so losing one after provisioning blocks the machine, power included** (§13 item 10). Examples: a deleted userData Secret, a removed golden DataSource, a namespace dropped from `--image-source-namespaces`, or a deleted VolumeSnapshot. The DataSource's `default-instancetype` label is also re-read every time, so a catalog change re-sizes existing VMs at their next restart. Fix: freeze what was resolved once a disk is pinned or the machine has booted, and never let a missing one-shot source block power. | Confirmed; follow-up |
| R4 | High | **The admission policy leaves `ownerReferences` and the machine label's value editable.** Removing the controller reference from the `kubevirt.io` VM turns it into a `NameConflict`, which blocks the machine. Deletion then waits forever on the VMI, or, if the VM was stopped, orphans it while its DataVolumes are deleted. Fix: refuse those metadata changes in the policy, and identify the VM in `delete.go` by label and machine UID rather than by owner reference alone. | Confirmed; follow-up |
| R5 | Medium | **The provider does not bind its parent by UID.** `parent()` checks the annotation's name and the `infrastructureRef`, but not that the parent is the one holding the controller reference. Re-pointing the annotation of an adopted `KubeVirtMachine` to another `vm-api.io` VM that references it renders that VM's cloud-init and SSH keys onto the first VM's disks. | Confirmed |
| R6 | Medium | **`DiskLost` does not stop KubeVirt from booting the replaced disk.** It only skips the apply. Under `runStrategy: Always`, virt-controller restarts the VMI by itself after a crash or eviction. Fix: actively apply `Halted` on `DiskLost`. | Plausible |
| R7 | Medium | **Durable decisions live only in status:** the PVC pin, `firstBootTime`, `effectiveFirmware` and the rejected-inputs hash. A backup restore or a GitOps re-create loses them, so a replaced PVC would be accepted. | Confirmed |
| R8 | Medium | **Retained disks are re-adopted by name and fingerprint only** (§13 item 7). All blank disks on one StorageClass share a fingerprint, so a new machine with the same name and a blank disk of the same name attaches the old machine's data. Fix: require an explicit opt-in. | Confirmed |
| R9 | Medium | **Names longer than 63 characters break the machine.** They are written raw as label values (`render.go:childLabels`), so every apply fails with `InvalidConfiguration`. Fix: hash long label values, or limit the name length in the CRDs. | **Fixed** (F24): the CRD limits a `KubeVirtMachine` name to 63 characters, and a longer portable VM name is hashed into its label. |
| R10 | Medium | **The admission policy covers only UPDATE.** A user with `kubevirt.io` rights can delete the derived VM and quickly create one with an owner reference to the machine and extra fields. The provider adopts it, and server-side apply keeps fields it never set. Separately, a `virtctl` memory-dump or persistent hotplug volume is removed by the next apply, because `volumes` is atomic. | Plausible |
| R11 | Medium | **The cloud-init Secret is read with the provider's identity.** A user who can create a `vm-api.io` VM but cannot read Secrets can name any Secret in the namespace and read it from inside the guest. Either check the requester's access, or document that creating a VM implies Secret read. | Confirmed |
| R12 | Low | **A ResourceQuota refusal is classified as `Unauthorized`** (`controller.go:classify`, any 403 that is not a webhook denial), and it blocks. | **Fixed** (F24): quota refusals are `WaitingForCapacity` or `InvalidConfiguration`. |
| R13 | Low | **Other findings:**<ul><li>The policy hard-codes the `kubevirt` namespace. On other installs it denies virt-controller's own spec writes, such as start-paused and hotplug.</li><li>The standalone core's RBAC markers lack `virtualmachines/finalizers`, which OwnerReferencesPermissionEnforcement (on by default in OpenShift) requires for `blockOwnerDeletion`.</li><li>Every reconcile sends a server-side apply, with no change predicate.</li><li>A permanent `UpToDate=False` means a 30 s poll forever.</li><li>`templateAnnotations` passes straight through to the virt-launcher pod. Whether a Multus annotation there can widen network attachments was not checked.</li></ul> | Mixed |

Spec 002 was also reviewed; its corrections are in the spec itself.

## 14. Design alternatives considered

| Alternative | Why not, for now |
|---|---|
| **KubeVirt implements the VM API contract natively.** `infrastructureRef` would point straight at a `kubevirt.io` VirtualMachine, with no shim CRD. | The contract needs `status.powerState`, `status.addresses[]` with `{interface, type, address}`, `status.providerID`, `providerMetadata`, and the conditions `InfrastructureReady` and `UpToDate` on the referenced object. The `kubevirt.io` VM's status has none of these in that shape, and a provider must also translate the portable **spec**, which KubeVirt would have to read. This is the cleanest long-term option, and the main reason this document exists. It would make KubeVirt the provider, with no translator in between. |
| **Embed a full `kubevirt.io` VM spec in `KubeVirtMachine`**, the template approach common in Cluster API providers | **Rejected for the first version, now proposed (§16).** The first design avoided it for two reasons: it would copy KubeVirt's schema, and it would let the template and the portable spec disagree. §16 keeps KubeVirt's schema out of our CRD (the template's schema is left open, and KubeVirt validates it). It also refuses disagreement instead of resolving it: the portable fields own the KubeVirt paths they map to. The curated-fields design couldn't scale, because every KubeVirt feature would need a new field. |
| `dataVolumeTemplates` | They are deleted with the VM, so `deleteOnTermination: false` and "a removed disk is kept" are impossible (F8). |
| `instancetype.inferFromVolume` | KubeVirt clears it after use, so server-side apply would re-assert it forever (F5). |
| Referencing the user's cloud-init Secret directly | KubeVirt reads only fixed key names (F4). |
| Mapping `Soft` to `TrySoft`, as the AWS provider does | It would silently force a stop the user ruled out (F6). |

## 15. How to verify this document

```sh
make test        # unit and envtest
make e2e-up      # kind, KubeVirt, CDI, Multus, provider (docs/testing.md)
make e2e         # 9 scenarios against a real guest
hack/demo.sh     # the narrated walkthrough recorded in docs/demo/
```

`make e2e` (9 scenarios) last passed at `3c9e3b1`, on 2026-11-29, in 206 s. The behaviors marked **live** in this document were checked by hand on the e2e cluster at two earlier commits:

- At `c15ef97`, before the F21 fixes. These were not repeated afterwards, and F21 rewrote the attach loop that the day-2-disk check exercised:
  - the atomic-list revert, before the admission policy existed;
  - the preserved non-owned field;
  - the day-2 disk with `RestartRequired`, attached after a power cycle;
  - the `vm` short-name warning.
- At `dbc4043`:
  - the admission policy: a direct spec edit and a label removal are refused, other metadata edits are allowed, and `virtctl stop` passes and is reverted;
  - the co-ownership of `runStrategy` by virt-api and virt-controller after a stop.

`docs/findings.md` records every place where a real run changed the design.

## 16. Proposed: a KubeVirt VM template, and a precedence rule

> **Status: proposed, not implemented.** The design is in spec `002-kubevirtmachine-template`, in the VM API repository under `.sdd/specs/`. KubeVirt source citations in this section were read at commit `f9f998835d`, which is older than v1.10. The probes quoted here ran on the e2e cluster (Kubernetes v1.34.11, KubeVirt v1.10) on 2026-11-28, against throwaway objects. Nothing in §1–§15 changes until the code does.

Today `KubeVirtMachine` exposes a curated set of fields, so most of KubeVirt is unreachable (§12.1), and each new KubeVirt feature would need a new field. The proposal lets `KubeVirtMachine` carry **KubeVirt's own `VirtualMachineSpec`** as a template, and adds a rule, at the VM API contract level, for the fields both objects can set.

### 16.1 The precedence rule

When two objects can both set a value, something has to decide which one counts. This is not a shim problem:

- **KubeVirt** has it between `spec.instancetype` and `domain.cpu`/`memory`. It refuses the combination with `"VM field(s) %s conflicts with selected instance type"` (`pkg/instancetype/conflict/conflicts.go`).
- **VM Operator** has a VM class alongside per-VM settings. The same question arises there, but its exact fields were not checked for this document.
- **A native KubeVirt integration** would have it between the portable VM and the `kubevirt.io` VM's own spec.

So the rule belongs in the VM API provider contract (`docs/implementing-a-provider.md` in the VM API repository), and providers follow it:

- The portable field is authoritative for the platform paths it maps to. The provider documents those paths, **per leaf**, not per struct, so that provider-only settings next to them stay reachable.
- A provider-resource value on an owned path is **refused**, never silently overridden or dropped:
  - rejected at admission if the conflict is visible from the provider resource alone;
  - otherwise reported as `UpToDate=False/InvalidConfiguration`, naming both fields.
- A key or name collision in a map or list that both sides contribute to is refused in the same way.
- Power should keep working while other changes are refused (a "should" in the proposed contract text, not a "must"). The one exception is powering **on** when that could harm data, for example after `DiskLost`.

### 16.2 The template

```yaml
apiVersion: infrastructure.kubevirt.vm-api.io/v1alpha1
kind: KubeVirtMachine
metadata:
  name: web
  annotations: {vm-api.io/virtual-machine: web}
spec:
  virtualMachineTemplate:          # modeled on CAPK's virtualMachineTemplate (typed there; open here)
    metadata: {labels: {app: web}}
    spec:                          # a KubeVirt VirtualMachineSpec
      preference: {name: fedora}
      template:
        spec:
          domain:
            cpu: {model: host-model, dedicatedCpuPlacement: true}   # cores, sockets, threads: portable. Sized by resources, not by a named instancetype (§16.3)
            devices:
              disks: [{name: cfg, disk: {bus: virtio}}]
          volumes: [{name: cfg, configMap: {name: web-config}}]
  disks:                           # tuning for portable disks, by portable name
    - {name: boot, bus: virtio, cache: none, dedicatedIOThread: true}
```

**The template's schema is left open** (`x-kubernetes-preserve-unknown-fields`). It is not a typed copy of KubeVirt's, for three reasons:

- **Size.** KubeVirt's `VirtualMachineSpec` schema is about 161 KB per served version (`template.spec` alone is 133 KB), and its VM CRD is 374 KB. Our CRD's schema is about 12 KB. One typed copy fits, but two served versions would exceed the 256 KiB annotation that client-side `kubectl apply` writes.
- **Version skew.** An open schema keeps the version pin out of the CRD, so an older provider's CRD never prunes a newer field. The controller keeps the template unstructured and writes the owned fields onto it, so it never needs to know a newer field; the cluster's KubeVirt validates the result.
- **Required fields.** It would also inherit `required: [template]`, and `required: [domain]` under `template.spec`.

**An open schema doesn't let typos through.** Server-side apply on a `kubevirt.io` VM rejects an unknown field (`field not declared in schema`) under every `fieldValidation` mode (`Strict`, `Warn`, `Ignore`); this was measured.

### 16.3 Who owns what

Every path under the template falls into one of three classes:

- **S (static):** owned by the portable VM, or by power, and checkable from the `KubeVirtMachine` alone. Refused at admission.
- **X (cross-object):** needs the portable VM to check. Reported as `InvalidConfiguration`.
- **T (template):** owned by the template.

Where today's renderer owns a path only conditionally, for example `accessCredentials` only when SSH keys are set, the proposal makes it always owned, so the check stays static.

Examples (the full table is in the spec, and would move to `docs/ownership.md`):

| Path under `virtualMachineTemplate.spec` | Class | Use instead |
|---|---|---|
| `runStrategy`, `running`, `template.spec.startStrategy` | S | `powerState` |
| `instancetype`, `dataVolumeTemplates` | S | `instanceType`, `bootDisk`, `disks` |
| `template.spec.domain.cpu.sockets`/`cores`/`threads`, `memory.guest`, memory in `resources` | S | `instanceType` |
| `template.spec.domain.cpu.model`, `dedicatedCpuPlacement`, `numa`, `isolateEmulatorThread`, `realtime`; `memory.hugepages` | T, with a caveat | KubeVirt's rule, which the provider does not change: when the KubeVirt VM has an instancetype (from `instanceType.name`, or from the DataSource's `default-instancetype` label), KubeVirt refuses any `domain.memory` field and CPU or memory in `domain.resources`, and refuses these CPU fields if the instancetype also sets them (`pkg/instancetype/apply/cpu.go`, `memory.go`, read at KubeVirt `f9f998835d`, which is older than v1.10). An admission refusal is reported asynchronously as `InvalidConfiguration`. A conflict virt-controller finds later is not an apply error, so it shows only on the KubeVirt VM's status; surfacing it is an open item. Sized by `resources`, they apply. |
| `template.spec.domain.firmware.bootloader`, `features.smm`, `devices.tpm` | S | `firmware` |
| `template.spec.domain.firmware.serial`/`uuid`, `features.hyperv`/`acpi` | T | — |
| `template.spec.networks`, `devices.interfaces`, `autoattachPodInterface` | S | `network.interfaces`, plus `KubeVirtMachine.spec.interfaces[]` |
| `template.spec.volumes` and `disks` named `boot`, `cloudinit` or `disk-*`; PVC, DataVolume and cloud-init sources; any `bootOrder` | S | `bootDisk`, `disks`, `bootstrap`, plus `KubeVirtMachine.spec.disks[]` |
| other volumes and disks (configMap, secret, containerDisk, …), `gpus`, `hostDevices`, `filesystems`, probes, `tolerations`, `affinity` | T | — |
| VM labels whose key equals a portable `tags` key | X | `tags` |

The renderer starts from the template, kept as unstructured data, and writes only the owned leaves on top. Today it builds the VM from scratch and replaces whole structs, such as `domain.features`. In `volumes` and `disks`, the portable items come first, in today's order, and the template's items follow. `networks` and `interfaces` take no template items. Template disks and interfaces may not set `bootOrder`; the provider keeps setting it as it does today (§5.1).

### 16.4 Validation and reporting

```mermaid
sequenceDiagram
    autonumber
    participant U as User
    participant API as kube-apiserver
    participant VAP as Admission policy (CEL)
    participant P as Provider
    participant KV as virt-api and KubeVirt schema
    U->>API: write KubeVirtMachine
    API->>VAP: S rows: owned paths, reserved names
    VAP-->>U: refused, with the path and the field to use instead
    Note over U,VAP: synchronous
    P->>P: re-check S rows, and check X rows against the portable VM
    P->>API: power apply: runStrategy only (on create, the spec apply carries it instead)
    P->>KV: spec apply of the rendered VM
    KV-->>P: 422 or webhook denial
    P-->>U: UpToDate=False/InvalidConfiguration, with KubeVirt's message
    Note over P,U: asynchronous, and power is unaffected
```

- **Admission uses a ValidatingAdmissionPolicy, not CRD rules and not a webhook.** CRD validation rules cannot read fields under an open schema: a test rule failed to compile with `undefined field`. A policy can, at leaf level. In a probe with the real nesting:
  - **allowed:** `cpu.model` plus `dedicatedCpuPlacement`, and a `configMap` volume;
  - **refused:** `cpu.cores`, a volume named `disk-a`, a PVC volume, and `runStrategy`;
  - **malformed:** `volumes` given as a string made the expression error, and `failurePolicy: Fail` turned that into a refusal.
- **The controller repeats the static checks.** That covers clusters without `config/policy` and objects admitted before the policy existed.
- **Cross-object conflicts and KubeVirt's own validation can only be asynchronous.** The two objects change independently, so no admission check on one can see a later edit to the other. KubeVirt behaves the same way: its instancetype admitter refuses conflicts when it can resolve the instancetype, and its controller catches the rest (`pkg/instancetype/controller/vm/controller.go`).
- **Power gets its own server-side-apply field manager,** `vm-api-provider-kubevirt-power`, which applies only `runStrategy`. The stop, pause and unpause calls move outside the blocked path too, and while `DiskLost` stands, neither a start nor an unpause is done (a conservative choice; resuming after an out-of-band PVC replacement has not been tested). A refused spec change, from the template or from the portable VM, then no longer freezes power (§13, item 10), except on a VM the machine does not control, which is never touched. `ForceOwnership` stays, because virt-api and virt-controller co-own `runStrategy` (F22).

### 16.5 What changes for users

- These fields move into the template:

  | Was | Becomes |
  |---|---|
  | `preference` | `virtualMachineTemplate.spec.preference` |
  | `terminationGracePeriodSeconds`, still defaulting to 180 | `virtualMachineTemplate.spec.template.spec.terminationGracePeriodSeconds` |
  | `evictionStrategy` | `virtualMachineTemplate.spec.template.spec.evictionStrategy` |
  | `nodeSelector` | `virtualMachineTemplate.spec.template.spec.nodeSelector` |
  | `tolerations` | `virtualMachineTemplate.spec.template.spec.tolerations` |
  | `priorityClassName` | `virtualMachineTemplate.spec.template.spec.priorityClassName` |
  | `templateAnnotations` | `virtualMachineTemplate.spec.template.metadata.annotations` |

  `v1alpha1` is unreleased, so they are removed, not deprecated.
- `nodeSelector` keeps the failure-domain key reserved for `failureDomain`, and with no `preference` in the template, the DataSource's `default-preference` label still applies.
- These fields stay, because they carry provider semantics: `instancetypeKind`, `failureDomainTopologyKey`, `runStrategy` (the "on" strategy), `interfaces[]`, `sshKeyPropagation` and `cloudInitDataSource`. `disks[]` is new.
- `kubectl explain` cannot describe the template. KubeVirt's own `kubectl explain virtualmachines.kubevirt.io.spec` covers it on the same cluster.
- Volumes the template adds, such as `secret` and `configMap`, are read by virt-launcher, not by the provider. That is the same trust model as creating a Pod or a KubeVirt VM in the namespace.

### 16.6 The path for providers: native first, a shim for the meantime

The tenet is the **contract**, not the shape of the provider resource:

> A provider resource is any object that links back, publishes the status contract, and follows the precedence rule (§16.1).

There are three shapes that satisfy it:

| Shape | Example | The provider resource is | Where the platform-only fields live |
|---|---|---|---|
| **Native** | VM Operator; the goal for KubeVirt (§14, first row) | the platform's own VM object | its own spec |
| **Template shim** | this provider, with §16 | a translator object that renders the platform's VM | `spec.virtualMachineTemplate`, which is the platform's own spec type |
| **Cloud machine** | AWS (prior art, F1) | a machine object, with the controller calling the cloud API | its own spec. There is no Kubernetes VM object below it, so a template would add nothing. |

**Native integration is the goal for any platform that already has a Kubernetes VM object.** One resource serves two modes:

- **Standalone:** no `vm-api.io` VM links to it, so its own fields are authoritative.
- **VM API:** a `vm-api.io` VM links to it, the portable fields win their leaves, and the platform's fields hold everything else.

Linking an existing standalone VM is then adoption, with conflicts reported rather than overwritten. There is no third object and no translator that owns the platform's VM.

**The cost falls on the platform project.** For KubeVirt, the `kubevirt.io` VM would need:
- the contract's status fields (its status schema does not preserve unknown fields today);
- a controller path that reads the portable VM;
- the precedence rule itself.

**The template shim is a transition path, and it converges on native.** The template already is KubeVirt's `VirtualMachineSpec`, and the precedence rule is the same, so moving to native means the template becomes the real VM's spec, and template content carries over unchanged. Provider-specific settings outside the template (`instancetypeKind`, `interfaces[]`, `disks[]`, the SSH and cloud-init options) would need a native home, such as annotations or fields KubeVirt adds.

### 16.7 Open items

1. **The `runStrategy` hand-off from one field manager to two is unverified.** If the spec manager stops applying the field before the power manager co-owns it, server-side apply deletes it. The spec orders the hand-off by `managedFields` and requires an envtest first.
2. **The policy's CEL cost on unbounded lists is unverified.** The open schema gives no `maxItems`. If the policy is too costly, the list rules move to the controller and become asynchronous.
3. **KubeVirt adding a field that overlaps a portable one.** A CI test would list the leaves under the owned structs, from the `kubevirt.io/api` version pinned in `go.mod`, and fail on any it doesn't recognize. A KubeVirt bump then forces a decision.
4. **Errors are asynchronous for everything except the static rows.** A GitOps sync succeeds, and the condition turns False afterwards. That is already the case for every `UnsupportedByProvider` row. A dry-run webhook could narrow the gap later, but could not close it.
