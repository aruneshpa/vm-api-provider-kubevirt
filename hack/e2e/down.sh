#!/usr/bin/env bash
# Delete the e2e kind cluster.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=versions.env
source "$here/versions.env"
KIND="${KIND:-kind}"
kind() { "$KIND" "$@"; }
# Use Podman unless a Docker daemon is actually reachable.
if [[ -z "${KIND_EXPERIMENTAL_PROVIDER:-}" ]] && command -v podman >/dev/null && ! docker info >/dev/null 2>&1; then
  export KIND_EXPERIMENTAL_PROVIDER=podman
fi
kind delete cluster --name "$CLUSTER_NAME"
