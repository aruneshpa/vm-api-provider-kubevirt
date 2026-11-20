# Testing the KubeVirt provider

There are three levels. Each one is closer to production than the one before:

| Level | Where | What is real | Time |
|---|---|---|---|
| 1. Unit + envtest | any laptop, no cluster | the API server, the provider and the VM API core; the test plays KubeVirt | ~30 s |
| 2. kind + KubeVirt in emulation | macOS on Apple Silicon with Podman, or Linux | everything: KubeVirt, CDI, Multus, a Fedora guest | 30–60 min |
| 3. Real KVM | a Linux host with `/dev/kvm`, or an existing KubeVirt cluster | everything, at hardware speed, including Secure Boot | 10–15 min |

Level 2 is the main manual test, and the rest of this guide walks through it. Level 3 is the strongest evidence, described at the end.

## 1. Unit and envtest

```sh
make test
```

No cluster is needed. envtest downloads a kube-apiserver and etcd. Stub CRDs stand in for KubeVirt, CDI, Multus and snapshots, and the tests write VMI, DataVolume and PVC status the way those controllers would. This covers linkage, creation, power operations, day-2 disks, conflicts, `DiskLost`, recovery, deletion with retention, and every mapping and status row.

## 2. A real guest on your Mac (kind + Podman)

### Prerequisites

- An Apple Silicon Mac and Podman 5. The Podman machine needs at least **7 GiB of memory**, 5 CPUs and 40 GiB of free disk:

  ```sh
  podman machine stop
  podman machine set --memory 8192 --cpus 5
  podman machine start
  ```

  The machine must be **rootful**. KubeVirt creates a tap device for each guest NIC, and a rootless machine refuses that, so every VMI crashes with `failed to set up tun device ... operation not permitted`. `make e2e-up` checks for this.

  ```sh
  podman machine stop && podman machine set --rootful && podman machine start
  ```

  Undo it later with `--rootful=false`. Your rootless containers and images are kept, but hidden while the machine is rootful.
- Go 1.26, kubectl, and kind v0.33 or newer. The Makefile uses the kind pinned by the sibling `vm-api` checkout when it is present.
- Network access to github.com, quay.io, ghcr.io and registry.k8s.io.

### If your network intercepts TLS (corporate proxy)

Your Mac trusts the proxy's CA, but the kind node and CDI's importer do not, so image pulls fail with `x509: certificate signed by unknown authority`. Export the proxy's root CA from Keychain Access and save it as `.e2e/extra-ca.pem`. `make e2e-up` then installs it in the node and hands it to CDI:

```sh
mkdir -p .e2e
security find-certificate -a -c "<your proxy's root CA name>" -p /Library/Keychains/System.keychain > .e2e/extra-ca.pem
```

To find the CA's name, look at the chain the cluster node sees:

```sh
podman exec vmapi-kubevirt-control-plane sh -c \
  'echo | openssl s_client -connect quay.io:443 -showcerts 2>/dev/null | grep i:'
```

### Bring up the environment

```sh
make image-build        # build the provider image for your Mac's architecture
make e2e-up             # PROFILE=local-arm64 is the default
export KUBECONFIG=$PWD/.e2e/kubeconfig
```

`make e2e-up` installs:

- a single-node kind cluster, with the node labelled `topology.kubernetes.io/zone=zone-a`;
- Multus, plus a Linux bridge `br-storage` on the node at `192.168.50.1/24`, so the node acts as the gateway of the guest's static network;
- KubeVirt v1.10 with `useEmulation: true`, because an M1/M2 Podman VM has no `/dev/kvm`, and with `vmStateStorageClass: standard` for persistent EFI and TPM state;
- CDI v1.66;
- the provider, the VM API CRD and the `KubeVirtMachine` CRD, run with `--image-source-namespaces=golden-images`;
- the namespace `golden-images`, holding a Fedora 44 **arm64** cloud image that CDI imports from `quay.io/containerdisks/fedora:44`;
- the namespace `team-a`, holding a `DataSource` "fedora" that points at the golden image, and the NAD `storage-br`.

The image import is the slow part, about 10–20 minutes. Rerunning `make e2e-up` resumes where it stopped.

### Automated end-to-end run

```sh
make e2e
```

It drives one machine through the portable API only. It asserts the following:

1. **Ready:** the machine reaches `PoweredOn / Ready=True / Running`, with a `kubevirt://` provider ID and addresses. `UpToDate` names exactly one gap: the FQDN domain, because the sample supplies its own user-data.
2. **Inside the guest**, over `virtctl ssh`:
   - the host name is set;
   - the user-data ran;
   - `192.168.50.10/24` is configured;
   - a default route via `192.168.50.1` has metric 101;
   - the search domain is configured;
   - a 1 GiB data disk is present;
   - the machine booted UEFI;
   - on x86 only (`full` profile): `/dev/tpm0` exists and Secure Boot is enabled. arm64 KubeVirt has neither.
3. **On the network:** the kind node pings `192.168.50.10` over the Multus bridge.
4. **Power:**
   - Suspended, then back to running;
   - a graceful power-off, during which the addresses clear, and back on;
   - a hard power-off, which must finish in under 2 minutes.

   Each change is observed on the portable object with no further edit, because the core watches provider objects.
5. **Day 2:** growing the boot disk on local-path storage is reported as "does not allow expansion", not silently ignored.
6. **Delete:** the `kubevirt.io` VM and the boot disk go away. The data disk (`deleteOnTermination: false`) remains, labelled `retained-from`.

### Manual walkthrough

This repeats what `make e2e` does, by hand, so that you can watch each piece. Use your own SSH key.

```sh
kubectl -n team-a create secret generic web-userdata --from-literal=user-data='#cloud-config
runcmd: [[sh, -c, "echo hello-from-vm-api > /root/hello"]]'

cat <<EOF | kubectl apply -f -
apiVersion: vm-api.io/v1alpha1
kind: VirtualMachine
metadata: {name: web, namespace: team-a}
spec:
  infrastructureRef: {apiGroup: infrastructure.kubevirt.vm-api.io, kind: KubeVirtMachine, name: web}
  instanceType: {resources: {cpus: 2, memory: 2Gi}}   # the Fedora preference requires 2Gi
  firmware: {type: UEFI}                       # add secureBoot: true and tpm: true on x86 (level 3)
  bootDisk:
    source: {image: {apiGroup: cdi.kubevirt.io, kind: DataSource, name: fedora}}
    sizeGiB: 8
    storageClassName: standard
  disks:
    - {name: data, source: {blank: true}, sizeGiB: 1, deleteOnTermination: false}
  network:
    hostName: web.team-a.example.com
    searchDomains: [team-a.example.com]
    interfaces:
      - {name: primary}
      - name: storage
        network: {apiGroup: k8s.cni.cncf.io, kind: NetworkAttachmentDefinition, name: storage-br}
        addresses: [192.168.50.20/24]
        gateway4: 192.168.50.1
        dhcp4: false
  bootstrap: {cloudInit: {userData: {name: web-userdata, key: user-data}}}
  sshPublicKeys: ["$(cat ~/.ssh/id_ed25519.pub)"]
  failureDomain: zone-a
  tags: {owner: me}
---
apiVersion: infrastructure.kubevirt.vm-api.io/v1alpha1
kind: KubeVirtMachine
metadata:
  name: web
  namespace: team-a
  annotations: {vm-api.io/virtual-machine: web}
EOF
```

Watch it converge. The boot disk is cloned first, then the guest boots; under emulation that takes several minutes.

```sh
kubectl -n team-a get virtualmachines.vm-api.io web -o wide -w
kubectl -n team-a get kvm web -o wide                      # the provider object
kubectl -n team-a get vm.kubevirt.io,vmi,dv,pvc            # what the provider created
kubectl -n team-a get virtualmachines.vm-api.io web -o jsonpath='{.status.conditions}' | jq
```

Inspect what the provider rendered:

```sh
kubectl -n team-a get virtualmachines.kubevirt.io web -o yaml
kubectl -n team-a get secret web-cloudinit -o jsonpath='{.data.networkdata}' | base64 -d
```

Log in and look around:

```sh
.e2e/virtctl ssh -n team-a --username fedora vmi/web --command \
  'hostname; sudo cat /root/hello; ip -4 addr; ip route; lsblk; ls /sys/firmware/efi /dev/tpm0'
podman exec vmapi-kubevirt-control-plane ping -c2 192.168.50.20    # the static address, from the node
```

Exercise power. Watch the portable object follow each change by itself:

```sh
kubectl -n team-a patch virtualmachines.vm-api.io web --type merge -p '{"spec":{"powerState":"Suspended"}}'
kubectl -n team-a patch virtualmachines.vm-api.io web --type merge -p '{"spec":{"powerState":"PoweredOn"}}'
kubectl -n team-a patch virtualmachines.vm-api.io web --type merge -p '{"spec":{"powerState":"PoweredOff"}}'
kubectl -n team-a patch virtualmachines.vm-api.io web --type merge -p '{"spec":{"powerState":"PoweredOn"}}'
kubectl -n team-a patch virtualmachines.vm-api.io web --type merge -p '{"spec":{"powerOffMode":"Soft","powerState":"PoweredOff"}}'
#   ^ stays running; UpToDate=False explains why
```

Check that capability gaps are reported:

```sh
kubectl -n team-a patch virtualmachines.vm-api.io web --type merge -p '{"spec":{"scheduling":{"spot":true}}}'
kubectl -n team-a get virtualmachines.vm-api.io web -o jsonpath='{.status.conditions[?(@.type=="UpToDate")].message}'
```

Delete it, and see what is kept:

```sh
kubectl -n team-a delete virtualmachines.vm-api.io web
kubectl -n team-a get dv,pvc -l infrastructure.kubevirt.vm-api.io/retained-from=web   # the data disk survives
```

Safety checks you can try:

- Create a `KubeVirtMachine` **without** the annotation. Nothing is created, and it reports `NotLinked`.
- Create a `virtualmachines.kubevirt.io` named `x` yourself, then a portable VM and `KubeVirtMachine` named `x`. The result is `NameConflict`, and your VM is left untouched.
- Point a `DataSource` at a PVC in `kube-system`. The result is `InvalidConfiguration: image source namespace kube-system is not allowed`.

Clean up with:

```sh
make e2e-down
```

## 3. On real KVM: the strongest evidence

Emulation proves correctness. It does not prove performance, and on Apple Silicon it cannot test Secure Boot or the vTPM, because KubeVirt implements both only on x86. To test on real KVM, use either of these:

- **A Linux x86 host with `/dev/kvm`.** A workstation, a bare-metal server, or a cloud VM with nested virtualization works (for example GCP with `--enable-nested-virtualization`, or an AWS `.metal` instance). Run the same harness with Docker or Podman:

  ```sh
  make image-build IMAGE_ARCH=amd64
  make e2e-up PROFILE=full     # useEmulation=false, an amd64 guest
  make e2e PROFILE=full        # adds the Secure Boot assertion (mokutil --sb-state)
  ```

- **An existing KubeVirt cluster.** This can be OpenShift Virtualization, Harvester, or any Kubernetes cluster with KubeVirt and CDI installed. Push the image to a registry, set it in `config/manager/manager.yaml`, then:

  ```sh
  kubectl apply -k config/default
  ```

  Then create a `DataSource` for one of your golden images, and follow the manual walkthrough above with your own StorageClass and NAD. On a real CSI driver that supports expansion and snapshots, two more paths are exercised: day-2 growth (`Resizing`, then `Applied`) and `snapshot.storage.k8s.io/VolumeSnapshot` disk sources.

## Troubleshooting

| Symptom | Look at |
|---|---|
| `ImagePullBackOff` / `x509: certificate signed by unknown authority` | TLS interception: see "If your network intercepts TLS" above |
| `Provisioning: … no accessMode specified in StorageProfile` | the StorageClass's CDI StorageProfile needs `claimPropertySets` (see findings F13); `make e2e-up` patches `standard` |
| Machine stuck at `Provisioning` | `kubectl -n team-a get dv` and the `importer-*` / `cdi-*` pod logs; the golden image may still be importing |
| `WaitingForCapacity` | `kubectl describe vmi` / the virt-launcher pod; usually not enough memory in the Podman machine |
| `ReferenceNotFound` / `InvalidConfiguration` | the condition message names the field and the missing object |
| Provider logs | `kubectl -n vm-api-provider-kubevirt-system logs deploy/vm-api-provider-kubevirt` |
| Guest console | `.e2e/virtctl console -n team-a web` |
