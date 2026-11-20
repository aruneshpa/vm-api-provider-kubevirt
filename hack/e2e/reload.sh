#!/usr/bin/env bash
# Rebuild-free reload: load the current provider image into the e2e cluster and
# restart the provider. Run `make image-build` first (make e2e-reload does).
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "$here/../.." && pwd)"
# shellcheck source=versions.env
source "$here/versions.env"
IMG="${IMG:-localhost/vm-api-provider-kubevirt:dev}"
KIND="${KIND:-kind}"
if [[ -z "${KIND_EXPERIMENTAL_PROVIDER:-}" ]] && command -v podman >/dev/null && ! docker info >/dev/null 2>&1; then
  export KIND_EXPERIMENTAL_PROVIDER=podman
fi
runtime="${KIND_EXPERIMENTAL_PROVIDER:-docker}"
export KUBECONFIG="$root/.e2e/kubeconfig"
"$runtime" save -o "$root/.e2e/provider.tar" "$IMG"
"$KIND" load image-archive "$root/.e2e/provider.tar" --name "$CLUSTER_NAME"
kubectl -n vm-api-provider-kubevirt-system rollout restart deployment/vm-api-provider-kubevirt
kubectl -n vm-api-provider-kubevirt-system rollout status deployment/vm-api-provider-kubevirt --timeout=300s
