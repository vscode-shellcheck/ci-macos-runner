#!/bin/bash
set -euo pipefail

ARCH_MODE="${1:-arm64}"
RUNNER_DIR="${HOME}/actions-runner"
JIT_FILE="/Volumes/My Shared Files/jit/jitconfig"

# Wait for VirtioFS share to mount after GUI login (only present in ephemeral CI runs,
# not when manually booting the golden image for maintenance).
for _ in $(seq 1 30); do
  if [[ -f "${JIT_FILE}" ]]; then
    break
  fi
  sleep 1
done

if [[ ! -f "${JIT_FILE}" ]]; then
  echo "No JIT config found at ${JIT_FILE}; assuming maintenance boot, exiting."
  exit 0
fi

JIT_CONFIG="$(cat "${JIT_FILE}")"
cd "${RUNNER_DIR}"

# Always power off the VM once the single ephemeral job finishes (or fails)
# so the host immediately deletes the clone and frees the concurrency slot.
trap 'sudo /sbin/shutdown -h now' EXIT

if [[ "${ARCH_MODE}" == "x64" ]]; then
  export PATH="/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:${PATH}"
  /usr/bin/arch -x86_64 ./run.sh --jitconfig "${JIT_CONFIG}"
else
  export PATH="/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:${PATH}"
  ./run.sh --jitconfig "${JIT_CONFIG}"
fi
