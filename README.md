# vm-api-provider-kubevirt

A [VM API](https://github.com/vm-api/vm-api) infrastructure provider for
[KubeVirt](https://kubevirt.io). You declare a portable `virtualmachines.vm-api.io`
object, and this provider backs it with a KubeVirt VM in the same cluster and
namespace. That includes:

- sizing and firmware (UEFI, Secure Boot, a persistent vTPM)
- CDI-provisioned boot and data disks
- pod-network and Multus NICs with static addressing
- cloud-init and SSH keys
- placement and tags
- power control, including suspend

By default, the VM API core controller runs in the same process. It can also run on its own (see below).

```text
$ kubectl get virtualmachines.vm-api.io -n team-a -o wide
NAME     POWER       READY   REASON    PROVIDER-ID                PRIMARY-IP
e2e-01   PoweredOn   True    Running   kubevirt://team-a/e2e-01   10.244.0.23
```

## Demo

![demo](docs/demo/demo.gif)

The demo is a real recording on a laptop: kind on Podman, KubeVirt in emulation, and a Fedora guest. It is also available as [MP4](docs/demo/demo.mp4) and as an [asciinema cast](docs/demo/demo.cast) (`asciinema play docs/demo/demo.cast`). Re-record it with `make demo-record`. The script is [hack/demo.sh](hack/demo.sh).

## How it works

```mermaid
flowchart LR
    VM["vm-api.io VirtualMachine"]
    KVM["KubeVirtMachine"]
    KVVM["kubevirt.io VirtualMachine"]
    VMI["VirtualMachineInstance"]
    DV["DataVolume ×N"]
    PVC["PVC ×N"]
    SEC["Secrets: &lt;vm&gt;-cloudinit, &lt;vm&gt;-ssh"]

    VM -- "spec.infrastructureRef" --> KVM
    KVM -- "annotation vm-api.io/virtual-machine" --> VM
    KVM -. "core mirrors status" .-> VM
    KVM -- owns --> KVVM
    KVM -- owns --> DV
    KVM -- owns --> SEC
    KVVM --> VMI
    DV --> PVC
```

- **Two-sided link.** You create the portable VM and an empty `KubeVirtMachine`, and each must name the other:
  - the portable VM through `spec.infrastructureRef`;
  - the `KubeVirtMachine` through the `vm-api.io/virtual-machine` annotation.

  Nothing is created on a one-sided reference.
- **The provider's spec holds KubeVirt-only settings.** Everything portable comes from the vm-api.io object. The resolved desired state is the `kubevirt.io` VM, which you can inspect with `kubectl get virtualmachines.kubevirt.io -o yaml`.
- **Honest about gaps.** Any portable field KubeVirt cannot honor is listed in `UpToDate=False/UnsupportedByProvider`, for example spot capacity, a public IP, or a Soft power-off. Nothing is silently dropped.
- **Data is protected.**
  - A disk with `deleteOnTermination: false` has no owner reference, so no garbage-collection cascade can reach it.
  - A disk removed from the spec is detached and kept.
  - A provisioned PVC that is replaced out of band is reported as `DiskLost`, and is never silently re-created from the image.

The full mapping is in [docs/user-guide.md](docs/user-guide.md). [docs/architecture.md](docs/architecture.md) covers the rest for reviewers: integration points with KubeVirt, the reconcile loop, end-to-end workflows, what is supported and how far it has been verified, the security model, and known issues. The design is the spec at `vm-api/.sdd/specs/001-kubevirt-provider/`.

## Quick start

```sh
make test                                   # unit + envtest, no cluster needed
make image-build                            # the manager image (podman or docker)
make e2e-up                                 # kind + KubeVirt + CDI + Multus + provider
make e2e                                    # a real guest, end to end
```

See [docs/testing.md](docs/testing.md) for the manual walkthrough on a Mac, and for testing on real KVM.

## Install on an existing KubeVirt cluster

Requirements:

- Kubernetes 1.30 or newer, for the ValidatingAdmissionPolicy in `config/policy`.
- KubeVirt v1.10 or newer.
- CDI v1.66 or newer.
- Multus, only if you use NetworkAttachmentDefinition networks.
- A `vmStateStorageClass` in the KubeVirt CR, if you use `firmware.tpm` or UEFI.

```sh
make image-build IMG=<registry>/vm-api-provider-kubevirt:<tag> && podman push <registry>/vm-api-provider-kubevirt:<tag>
kubectl apply -k config/default    # edit the image in config/manager/manager.yaml first
```

By default, the manager also runs the VM API core. Exactly one core must run against a cluster's `vm-api.io` objects. If the core is deployed separately, for example because several providers share the cluster, install the provider without it:

```sh
kubectl apply -k config/provider-only    # --enable-vm-api-core=false; only the KubeVirtMachine CRD
```

## Security notes

- The provider creates Secrets, holding a copy of your cloud-init data, in every namespace it manages. It reads Secrets uncached, so it needs only `get` on them. On multi-tenant clusters, use `--watch-namespaces`.
- CDI authorizes clones as the identity that creates the DataVolume, which is this provider. Images may therefore only be cloned from the machine's own namespace, or from namespaces you allow with `--image-source-namespaces`. Grant the provider `create` on `datavolumes/source` **only** in those namespaces.

  CDI also accepts `create pods` in the source namespace as permission to clone from it. Do not grant the provider `pods` access in other namespaces.

## Development status

`v1alpha1`. The VM API modules are not yet published, so `go.mod` uses `replace` directives to the sibling checkout `../vm-api_feature-kubevirt-provider`. Before tagging a release, replace them with pseudo-versions.
