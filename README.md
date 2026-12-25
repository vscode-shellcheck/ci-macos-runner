# ci-macos-runner

Ephemeral, scale-to-zero self-hosted macOS GitHub Actions runner controller for Apple Silicon Macs, powered by [Tart](https://tart.run) (`Virtualization.framework`) and GitHub's official [`actions/scaleset`](https://github.com/actions/scaleset) Go SDK.

## Why

GitHub-hosted macOS runners frequently queue and time out during capacity crunches. This controller lets maintainers run trusted same-repository macOS CI jobs (`arm64` and `x64` via Rosetta 2) on their own Apple Silicon Mac with strong isolation and zero idle VM overhead.

## Key Features

- **Scale-to-zero**: Long-polls GitHub Runner Scale Set APIs (no public IP or webhook required). Zero VMs run while idle.
- **Dual architecture (`arm64` + `x64`) with shared concurrency cap**: Runs both native `arm64` and Rosetta 2 `x64` scale sets from a single binary, sharing a global `max_concurrent_vms: 2` slot pool so it never hits Apple's 2-VM macOS virtualization limit.
- **Strict isolation**:
  - Each job clones a fresh APFS CoW VM, executes once, and unconditionally runs `tart delete`.
  - Runs with `--net-softnet --no-graphics`, blocking all private IPv4 (LAN + host) traffic.
  - Injects single-use JIT runner tokens via a read-only VirtioFS mount (`--dir=jit:<tmp>:ro`)—no SSH or host port exposure required.
- **Automatic fallback to `macos-latest`**: Optionally publishes a Unix timestamp heartbeat to a GitHub repository variable (`mode: "variable"`) or a public prerelease body (`mode: "release"`, readable by fork PR workflows via GitHub API, cleared to `0` on clean shutdown) so workflows seamlessly fall back to `macos-latest` when the host Mac is offline.

## Prerequisites

1. An Apple Silicon Mac running macOS with `Virtualization.framework`.
2. Go 1.24+ (to build the controller binary).
3. Install `tart` and `softnet`:
   ```bash
   brew tap openai/tools
   brew install openai/tools/tart openai/tools/softnet
   ```
   Enable SUID once on `softnet` so `--net-softnet` works unattended under `launchd`:
   ```bash
   sudo chown root:wheel "$(which softnet)"
   sudo chmod +s "$(which softnet)"
   ```

## Quick Start

### 1. Build the golden VM images

```bash
chmod +x scripts/build-base-image.sh scripts/guest/start-runner.sh
./scripts/build-base-image.sh arm64
./scripts/build-base-image.sh x64
```

This creates two local golden templates (`gha-macos-arm64` and `gha-macos-x64`) from `ghcr.io/cirruslabs/macos-sequoia-base:latest` using `tart exec` (no SSH required), pre-installing `actions/runner`, Rosetta 2 (for `x64`), and a GUI `LaunchAgent` (so Electron / VS Code tests run normally).

### 2. Configure GitHub App credentials

Create a private GitHub App (webhooks disabled) with repository permissions:
- **Administration**: Read and write (registers runner scale sets & JIT tokens)
- **Contents**: Read and write (for `heartbeat.mode: "release"`, publishes the heartbeat prerelease body on `heartbeat.repo`)
- **Variables**: Read and write (only needed for `heartbeat.mode: "variable"`)

Install it on the target repository, save the `.pem` private key to `~/.config/tart-gha-runner/github-app.pem` (`chmod 600`), and copy `config.example.yaml`:

```bash
mkdir -p ~/.config/tart-gha-runner
cp config.example.yaml ~/.config/tart-gha-runner/config.yaml
# Fill in github.config_url, client_id, installation_id, and private_key_path
```

### 3. Build and run

```bash
go test -race ./...
go build -o bin/tart-gha-runner ./cmd/tart-gha-runner

# Foreground test
./bin/tart-gha-runner -config ~/.config/tart-gha-runner/config.yaml
```

To run in the background on login, copy `launchd/com.tart-gha-runner.plist.example` to `~/Library/LaunchAgents/`, update the paths, and run `launchctl load -w`.

## Security Notes for Public Repositories

- Never allow untrusted fork PRs to run on self-hosted runners. Gate self-hosted routing in your workflow on `github.event_name != 'pull_request' || github.event.pull_request.head.repo.full_name == github.repository`.
- Enable **Require approval for all outside collaborators** in repository Actions settings.
- Keep `tart.softnet: true` enabled and never store personal credentials inside the golden VM images.
