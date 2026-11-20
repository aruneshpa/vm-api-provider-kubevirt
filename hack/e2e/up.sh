#!/usr/bin/env bash
# Bring up a kind cluster with KubeVirt, CDI, Multus, a bridge network, a
# golden image and the provider.
#
#   PROFILE=local-arm64  macOS / Apple Silicon on Podman: software emulation,
#                        arm64 guest, no Secure Boot (x86-only in KubeVirt).
#   PROFILE=full         Linux amd64 with /dev/kvm: hardware virtualization.
#
# Requires: kind, kubectl, and podman or docker. Idempotent: rerunning resumes.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/../.." && pwd)"
# shellcheck source=versions.env
source "$here/versions.env"

PROFILE="${PROFILE:-local-arm64}"
IMG="${IMG:-localhost/vm-api-provider-kubevirt:dev}"
state="$root/.e2e"
mkdir -p "$state"
export KUBECONFIG="$state/kubeconfig"

case "$PROFILE" in
  local-arm64) GUEST_ARCH=arm64; USE_EMULATION=true ;;
  full)        GUEST_ARCH=amd64; USE_EMULATION=false ;;
  *) echo "unknown PROFILE $PROFILE" >&2; exit 2 ;;
esac

KIND="${KIND:-kind}"
kind() { "$KIND" "$@"; }
# Use Podman unless a Docker daemon is actually reachable.
if [[ -z "${KIND_EXPERIMENTAL_PROVIDER:-}" ]] && command -v podman >/dev/null && ! docker info >/dev/null 2>&1; then
  export KIND_EXPERIMENTAL_PROVIDER=podman
fi
runtime="${KIND_EXPERIMENTAL_PROVIDER:-docker}"

log() { printf '\n==> %s\n' "$*"; }
node="$CLUSTER_NAME-control-plane"
nodeexec() { "$runtime" exec "$node" "$@"; }

if [[ "$PROFILE" == local-arm64 && "$runtime" == podman ]]; then
  mem_mb="$(podman machine inspect --format '{{.Resources.Memory}}' 2>/dev/null || echo 0)"
  if (( mem_mb < 7000 )); then
    echo "The Podman machine has ${mem_mb} MiB of memory; KubeVirt, CDI and one emulated guest need" \
         "at least 7 GiB. Run: podman machine stop && podman machine set --memory 8192 && podman machine start" >&2
    exit 1
  fi
fi

# KubeVirt's virt-handler must create and chown the guest's tap device. A
# rootless Podman machine refuses that ("failed to set up tun device, chown
# ... operation not permitted"), so the VMI crashes on every start.
if [[ "$runtime" == podman ]] && [[ "$(podman machine inspect --format '{{.Rootful}}' 2>/dev/null)" == false ]]; then
  echo "The Podman machine is rootless; KubeVirt needs it rootful. Run:" \
       "podman machine stop && podman machine set --rootful && podman machine start" \
       "(undo later with --rootful=false; rootless containers are kept)" >&2
  exit 1
fi

log "kind cluster $CLUSTER_NAME ($PROFILE, $runtime)"
if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
  kind create cluster --name "$CLUSTER_NAME" --image "$KIND_NODE_IMAGE" \
    --config "$here/manifests/kind.yaml" --kubeconfig "$KUBECONFIG" --wait 180s
else
  kind get kubeconfig --name "$CLUSTER_NAME" > "$KUBECONFIG"
fi

# Networks that intercept TLS (a corporate proxy) re-sign registry traffic with
# their own CA. The host trusts it; the kind node and CDI's importer do not.
# Point EXTRA_CA_FILE at that CA (PEM) -- on macOS, export it from Keychain
# Access -- and it is installed in the node and handed to CDI.
EXTRA_CA_FILE="${EXTRA_CA_FILE:-$state/extra-ca.pem}"
if [[ -s "$EXTRA_CA_FILE" ]]; then
  log "extra CA from $EXTRA_CA_FILE"
  "$runtime" cp "$EXTRA_CA_FILE" "$node:/usr/local/share/ca-certificates/vm-api-e2e-extra-ca.crt"
  nodeexec update-ca-certificates >/dev/null
  nodeexec systemctl restart containerd
  for _ in $(seq 1 30); do nodeexec crictl info >/dev/null 2>&1 && break; sleep 2; done
fi

log "CNI plugins (bridge) on the node, and the bridge's gateway address"
arch="$(nodeexec uname -m)"; case "$arch" in aarch64) arch=arm64 ;; x86_64) arch=amd64 ;; esac
if ! nodeexec test -x /opt/cni/bin/bridge; then
  nodeexec sh -c "curl -fsSL https://github.com/containernetworking/plugins/releases/download/${CNI_PLUGINS_VERSION}/cni-plugins-linux-${arch}-${CNI_PLUGINS_VERSION}.tgz | tar -xz -C /opt/cni/bin ./bridge ./static ./host-local"
fi
nodeexec sh -c 'ip link show br-storage >/dev/null 2>&1 || ip link add br-storage type bridge'
nodeexec sh -c 'ip addr show br-storage | grep -q 192.168.50.1/24 || ip addr add 192.168.50.1/24 dev br-storage'
nodeexec ip link set br-storage up

log "Multus $MULTUS_VERSION"
kubectl apply -f "https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/${MULTUS_VERSION}/deployments/multus-daemonset-thick.yml"
kubectl -n kube-system set image daemonset/kube-multus-ds \
  "kube-multus=ghcr.io/k8snetworkplumbingwg/multus-cni:${MULTUS_VERSION}-thick" >/dev/null
kubectl -n kube-system rollout status daemonset/kube-multus-ds --timeout=300s

log "KubeVirt $KUBEVIRT_VERSION (useEmulation=$USE_EMULATION)"
kubectl apply --server-side --force-conflicts -f "https://github.com/kubevirt/kubevirt/releases/download/${KUBEVIRT_VERSION}/kubevirt-operator.yaml"
sed -e "s/USE_EMULATION/$USE_EMULATION/" "$here/manifests/kubevirt-cr.yaml" |
  { if [[ "$USE_EMULATION" != true ]]; then grep -v featureGates; else cat; fi; } | kubectl apply -f -

log "CDI $CDI_VERSION"
kubectl apply --server-side --force-conflicts -f "https://github.com/kubevirt/containerized-data-importer/releases/download/${CDI_VERSION}/cdi-operator.yaml"
kubectl apply -f "$here/manifests/cdi-cr.yaml"

kubectl -n kubevirt wait kv/kubevirt --for=condition=Available --timeout=900s
kubectl wait cdi/cdi --for=condition=Available --timeout=900s

log "virtctl $KUBEVIRT_VERSION"
virtctl="$state/virtctl"
if [[ ! -x "$virtctl" ]]; then
  os="$(uname -s | tr '[:upper:]' '[:lower:]')"; harch="$(uname -m)"
  case "$harch" in arm64|aarch64) harch=arm64 ;; x86_64) harch=amd64 ;; esac
  curl -fsSL -o "$virtctl" \
    "https://github.com/kubevirt/kubevirt/releases/download/${KUBEVIRT_VERSION}/virtctl-${KUBEVIRT_VERSION}-${os}-${harch}"
  chmod +x "$virtctl"
fi

log "provider image $IMG"
"$runtime" save -o "$state/provider.tar" "$IMG"
kind load image-archive "$state/provider.tar" --name "$CLUSTER_NAME"

log "provider"
kubectl apply -k "$here/deploy"
kubectl -n vm-api-provider-kubevirt-system rollout restart deployment/vm-api-provider-kubevirt
kubectl -n vm-api-provider-kubevirt-system rollout status deployment/vm-api-provider-kubevirt --timeout=300s

# CDI learns how to claim storage from a StorageProfile per StorageClass. The
# kind local-path provisioner is unknown to CDI, so its profile carries no
# access mode and every DataVolume using the storage API would be rejected
# (ErrClaimNotValid). Declaring it is the administrator's job, done here.
log "CDI StorageProfile for the standard class"
for _ in $(seq 1 30); do kubectl get storageprofile standard >/dev/null 2>&1 && break; sleep 2; done
kubectl patch storageprofile standard --type merge \
  -p '{"spec":{"claimPropertySets":[{"accessModes":["ReadWriteOnce"],"volumeMode":"Filesystem"}]}}'

log "golden image ($GUEST_IMAGE, $GUEST_ARCH) and tenant namespace"
kubectl create namespace golden-images --dry-run=client -o yaml | kubectl apply -f -
certcm=""
if [[ -s "$EXTRA_CA_FILE" ]]; then
  kubectl -n golden-images create configmap extra-ca --from-file=ca.pem="$EXTRA_CA_FILE" \
    --dry-run=client -o yaml | kubectl apply -f -
  certcm="extra-ca"
fi
sed -e "s|GUEST_IMAGE_SIZE|$GUEST_IMAGE_SIZE|" -e "s|GUEST_IMAGE|$GUEST_IMAGE|" -e "s|GUEST_ARCH|$GUEST_ARCH|" \
    -e "s|CERT_CONFIGMAP|$certcm|" "$here/manifests/golden-image.yaml" |
  { if [[ -z "$certcm" ]]; then grep -v certConfigMap; else cat; fi; } | kubectl apply -f -
kubectl apply -f "$here/manifests/tenant.yaml"
if [[ "$USE_EMULATION" == true ]]; then
  kubectl apply -f "$here/manifests/tcg-cpu-hook.yaml"
fi
kubectl -n golden-images wait dv/fedora --for=condition=Ready --timeout=1800s

log "ready"
echo "export KUBECONFIG=$KUBECONFIG"
echo "virtctl: $virtctl"
