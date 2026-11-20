#!/usr/bin/env bash
# A narrated demo of the KubeVirt provider, against the cluster from
# `make e2e-up`. It types each command, then runs it for real.
#
#   hack/demo.sh                      # run it live
#   make demo-record                  # record docs/demo/demo.cast and render demo.gif
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/.." && pwd)"
export KUBECONFIG="$root/.e2e/kubeconfig"
virtctl="$root/.e2e/virtctl"
ns=team-a
vm=web
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

bold=$'\e[1m'; dim=$'\e[2m'; cyan=$'\e[36m'; green=$'\e[32m'; reset=$'\e[0m'

say()  { printf '\n%s# %s%s\n' "$bold$cyan" "$*" "$reset"; sleep 1.2; }
type_out() { local s="$1" i; printf '%s$ %s' "$green" "$reset"; for ((i = 0; i < ${#s}; i++)); do printf '%s' "${s:i:1}"; sleep 0.02; done; printf '\n'; }
run()  { type_out "$*"; eval "$@"; sleep 1.5; }
# wait_for prints a status line until a condition holds, without the noise.
wait_for() {
  local what="$1" cond="$2" status="$3"
  printf '%s  waiting for %s ...%s\n' "$dim" "$what" "$reset"
  until eval "$cond" >/dev/null 2>&1; do sleep 5; done
  eval "$status"
}
ready_reason() {
  kubectl -n $ns get virtualmachines.vm-api.io $vm \
    -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}' 2>/dev/null
}

# Start clean.
kubectl -n $ns delete virtualmachines.vm-api.io $vm --ignore-not-found --wait=true >/dev/null 2>&1 || true
kubectl -n $ns delete dv,pvc -l infrastructure.kubevirt.vm-api.io/retained-from=$vm --ignore-not-found >/dev/null 2>&1 || true
kubectl -n $ns delete secret $vm-userdata --ignore-not-found >/dev/null 2>&1 || true
ssh-keygen -q -t ed25519 -N '' -C demo -f "$work/id_ed25519"

clear
printf '%sVM API  ·  KubeVirt provider demo%s\n' "$bold" "$reset"
printf '%sA portable vm-api.io VirtualMachine, backed by a real KubeVirt guest.%s\n' "$dim" "$reset"

say "The cluster: KubeVirt, CDI, and the provider (which hosts the VM API core)"
run "kubectl get kubevirt -A; kubectl get cdi; kubectl -n vm-api-provider-kubevirt-system get deploy"

say "A golden Fedora image lives in its own namespace; tenants clone it through a DataSource"
run "kubectl -n golden-images get dv; kubectl -n $ns get datasource,network-attachment-definitions"

say "The portable VM: sizing, UEFI, disks, two NICs (one static), DNS, cloud-init, SSH, zone, tags"
kubectl -n $ns create secret generic $vm-userdata \
  --from-literal=user-data=$'#cloud-config\nruncmd:\n  - [sh, -c, "echo hello-from-vm-api > /root/hello"]\n' >/dev/null
cat > "$work/web.yaml" <<EOF
apiVersion: vm-api.io/v1alpha1
kind: VirtualMachine
metadata: {name: $vm, namespace: $ns}
spec:
  infrastructureRef: {apiGroup: infrastructure.kubevirt.vm-api.io, kind: KubeVirtMachine, name: $vm}
  instanceType: {resources: {cpus: 2, memory: 2Gi}}
  firmware: {type: UEFI}
  bootDisk:
    source: {image: {apiGroup: cdi.kubevirt.io, kind: DataSource, name: fedora}}
    sizeGiB: 8
  disks:
    - {name: data, source: {blank: true}, sizeGiB: 1, deleteOnTermination: false}
  network:
    hostName: $vm
    searchDomains: [team-a.example.com]
    interfaces:
      - {name: primary}
      - name: storage
        network: {apiGroup: k8s.cni.cncf.io, kind: NetworkAttachmentDefinition, name: storage-br}
        addresses: [192.168.50.20/24]
        gateway4: 192.168.50.1
        dhcp4: false
  bootstrap: {cloudInit: {userData: {name: $vm-userdata, key: user-data}}}
  sshPublicKeys: ["$(cat "$work/id_ed25519.pub")"]
  failureDomain: zone-a
  tags: {owner: team-a}
---
apiVersion: infrastructure.kubevirt.vm-api.io/v1alpha1
kind: KubeVirtMachine
metadata:
  name: $vm
  namespace: $ns
  annotations: {vm-api.io/virtual-machine: $vm}
spec:
  # Emulated arm64 only (an M1 has no KVM): swap host-passthrough for QEMU's max CPU.
  templateAnnotations:
    hooks.kubevirt.io/hookSidecars: '[{"args":["--version","v1alpha2"],"configMap":{"name":"tcg-cpu-hook","key":"hook.sh","hookPath":"/usr/bin/onDefineDomain"}}]'
EOF
run "sed -n '/^spec:/,/^---/p' $work/web.yaml | grep -v sshPublicKeys"
run "kubectl apply -f $work/web.yaml"

say "The provider renders a KubeVirt VM, CDI DataVolumes and cloud-init Secrets"
sleep 4
run "kubectl -n $ns get vm.kubevirt.io,dv,secret -l infrastructure.kubevirt.vm-api.io/machine=$vm"

say "The portable VM converges: the boot disk is cloned, then the guest boots"
wait_for "the boot disk clone" "[ \"\$(kubectl -n $ns get dv $vm-boot -o jsonpath='{.status.phase}')\" = Succeeded ]" \
  "kubectl -n $ns get dv -l infrastructure.kubevirt.vm-api.io/machine=$vm"
wait_for "the guest" "[ \"\$(ready_reason)\" = Running ]" \
  "kubectl -n $ns get virtualmachines.vm-api.io $vm -o wide"

say "Status on the portable object: ready, and everything requested applied"
run "kubectl -n $ns get virtualmachines.vm-api.io $vm -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}): {.message}{\"\\n\"}{end}'"

say "Inside the guest: host name, user-data, static address and route, data disk, UEFI"
wait_for "SSH" "$virtctl ssh -n $ns --username fedora -i $work/id_ed25519 --local-ssh-opts='-o StrictHostKeyChecking=no' --local-ssh-opts='-o UserKnownHostsFile=/dev/null' --local-ssh-opts='-o LogLevel=ERROR' --command true vmi/$vm" "true"
run "$virtctl ssh -n $ns --username fedora -i $work/id_ed25519 --local-ssh-opts='-o StrictHostKeyChecking=no' --local-ssh-opts='-o UserKnownHostsFile=/dev/null' --local-ssh-opts='-o LogLevel=ERROR' vmi/$vm --command 'hostname; sudo cat /root/hello; ip -4 -br addr; ip route | grep default; lsblk -d -o NAME,SIZE | grep vd; ls -d /sys/firmware/efi'"

say "Power, set on the portable VM only. Suspend ..."
run "kubectl -n $ns patch virtualmachines.vm-api.io $vm --type merge -p '{\"spec\":{\"powerState\":\"Suspended\"}}'"
wait_for "Suspended" "[ \"\$(ready_reason)\" = Suspended ]" "kubectl -n $ns get virtualmachines.vm-api.io $vm"
say "... and power off (TrySoft: ACPI shutdown) ..."
run "kubectl -n $ns patch virtualmachines.vm-api.io $vm --type merge -p '{\"spec\":{\"powerState\":\"PoweredOff\"}}'"
wait_for "PoweredOff" "[ \"\$(ready_reason)\" = Stopped ]" "kubectl -n $ns get virtualmachines.vm-api.io $vm"

say "Capability gaps are reported, never silently dropped"
run "kubectl -n $ns patch virtualmachines.vm-api.io $vm --type merge -p '{\"spec\":{\"scheduling\":{\"spot\":true}}}'"
sleep 4
run "kubectl -n $ns get virtualmachines.vm-api.io $vm -o jsonpath='{.status.conditions[?(@.type==\"UpToDate\")].message}{\"\\n\"}'"

say "Delete: the VM and boot disk go; the disk marked deleteOnTermination=false stays"
run "kubectl -n $ns delete virtualmachines.vm-api.io $vm"
run "kubectl -n $ns get virtualmachines.vm-api.io,vm.kubevirt.io"
run "kubectl -n $ns get dv,pvc -l infrastructure.kubevirt.vm-api.io/retained-from=$vm"

printf '\n%sDone.%s\n' "$bold$green" "$reset"
sleep 3
