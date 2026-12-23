#!/bin/bash
# Builds a golden Tart macOS image ("gha-macos-arm64" or "gha-macos-x64")
# with GitHub actions-runner, Rosetta 2 (for x64), and auto-start LaunchAgent.
# Uses `tart exec` + read-only VirtioFS mount (no SSH or host network routing required).
#
# Usage:
#   ./scripts/build-base-image.sh arm64 [source-oci-image] [runner-version]
#   ./scripts/build-base-image.sh x64   [source-oci-image] [runner-version]
set -euo pipefail

ARCH_MODE="${1:-}"
if [[ "${ARCH_MODE}" != "arm64" && "${ARCH_MODE}" != "x64" ]]; then
  echo "Usage: $0 <arm64|x64> [source-oci-image] [runner-version]" >&2
  exit 1
fi

SOURCE_IMAGE="${2:-ghcr.io/cirruslabs/macos-sequoia-base:latest}"
RUNNER_VERSION="${3:-2.339.1}"
TARGET_IMAGE="gha-macos-${ARCH_MODE}"
VM_CPU="${VM_CPU:-4}"
VM_MEM_MB="${VM_MEM_MB:-12288}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
export PATH="${REPO_ROOT}/bin:${PATH}"

echo "==> Cloning ${SOURCE_IMAGE} -> ${TARGET_IMAGE}"
tart delete "${TARGET_IMAGE}" 2>/dev/null || true
tart clone "${SOURCE_IMAGE}" "${TARGET_IMAGE}"
tart set "${TARGET_IMAGE}" --cpu "${VM_CPU}" --memory "${VM_MEM_MB}"

echo "==> Booting ${TARGET_IMAGE} for provisioning..."
tart run --no-graphics --dir="prov:${SCRIPT_DIR}/guest:ro" "${TARGET_IMAGE}" &
VM_PID=$!
trap 'kill "${VM_PID}" 2>/dev/null || true' EXIT

echo "==> Waiting for tart guest agent..."
READY=0
for _ in $(seq 1 60); do
  if tart exec "${TARGET_IMAGE}" test -f "/Volumes/My Shared Files/prov/start-runner.sh" 2>/dev/null; then
    READY=1
    break
  fi
  sleep 2
done
if [[ "${READY}" -ne 1 ]]; then
  echo "Timed out waiting for tart guest agent / VirtioFS share" >&2
  exit 1
fi

echo "==> Provisioning actions-runner v${RUNNER_VERSION} (${ARCH_MODE}) inside VM"
tart exec -i "${TARGET_IMAGE}" bash -s -- "${ARCH_MODE}" "${RUNNER_VERSION}" <<'REMOTE_EOF'
set -euo pipefail
ARCH_MODE="$1"
RUNNER_VERSION="$2"
PROV_DIR="/Volumes/My Shared Files/prov"

cp "${PROV_DIR}/start-runner.sh" /Users/admin/start-runner.sh
chmod +x /Users/admin/start-runner.sh

mkdir -p /Users/admin/Library/LaunchAgents
sed "s/__ARCH_MODE__/${ARCH_MODE}/g" "${PROV_DIR}/com.tart.gha-runner.plist" \
  > /Users/admin/Library/LaunchAgents/com.tart.gha-runner.plist

# Allow start-runner.sh to cleanly power off the VM after a job completes.
echo "admin" | sudo -S sh -c 'echo "admin ALL=(ALL) NOPASSWD: /sbin/shutdown" > /etc/sudoers.d/tart-shutdown && chmod 440 /etc/sudoers.d/tart-shutdown'

if [[ "${ARCH_MODE}" == "x64" ]]; then
  /usr/sbin/softwareupdate --install-rosetta --agree-to-license || true
  RUNNER_PKG="actions-runner-osx-x64-${RUNNER_VERSION}.tar.gz"
else
  RUNNER_PKG="actions-runner-osx-arm64-${RUNNER_VERSION}.tar.gz"
fi

mkdir -p /Users/admin/actions-runner
cd /Users/admin/actions-runner
curl -fsSL -o runner.tar.gz "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/${RUNNER_PKG}"
tar xzf runner.tar.gz
rm -f runner.tar.gz

echo "==> Provisioning complete (${ARCH_MODE})"
REMOTE_EOF

echo "==> Shutting down golden image cleanly..."
tart exec "${TARGET_IMAGE}" sudo /sbin/shutdown -h now 2>/dev/null || true
wait "${VM_PID}" || true
trap - EXIT
echo "==> Done! Golden image '${TARGET_IMAGE}' is ready."
