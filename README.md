# Kitchen 2.0

Run `kitchen` in a [Herdr](https://github.com/herdrdev/herdr) pane. Talk to Chef, the Claude Code orchestrator, and watch Claude Code and Codex work in their own interactive panes. A Go controller schedules tasks, integrates commits, runs checks and opens a pull request after all required checks pass.

[한국어 사용 설명서](README.ko.md) | [Releases](https://github.com/dongmin-dev/kitchen/releases) | [Original shell implementation](https://github.com/dongmin-dev/kitchen/tree/1.0.0)

> **Full access.** Kitchen starts Claude Code with `--dangerously-skip-permissions` and Codex with `--dangerously-bypass-approvals-and-sandbox`. Worktrees separate files. Agents still have access to your account, network and installed tools. Run Kitchen only on trusted repositories and hosts. A local run can still use online models and change Figma files.

## Install on Apple Silicon

Use Herdr 0.9.5 or later, Git with an author identity, and authenticated Claude Code and Codex CLIs. The download below uses the GitHub CLI. Publishing also requires an authenticated `gh` and write access to the repository's GitHub origin.

Start with a free installation path. Keep old work until you have saved any local changes. Version 2 starts new jobs and does not import 1.x sessions.

```sh
(
  set -eu
  dir=$(mktemp -d)
  trap 'rm -rf "$dir"' EXIT
  cd "$dir"
  gh release download 2.0.0 --repo dongmin-dev/kitchen \
    --pattern kitchen-2.0.0-macos-arm64.zip --pattern SHA256SUMS
  shasum -a 256 -c SHA256SUMS
  unzip -q kitchen-2.0.0-macos-arm64.zip
  mkdir -p "$HOME/Agents" "$HOME/.local/bin"
  mkdir "$HOME/Agents/kitchen"
  cp -R kitchen/. "$HOME/Agents/kitchen/"
  ln -s "$HOME/Agents/kitchen/kitchen" "$HOME/.local/bin/kitchen"
)
export PATH="$HOME/.local/bin:$PATH"
kitchen --version
```

Keep `~/.local/bin` in your shell's PATH. The release includes a Go executable, the optional Herdr board manifest, documentation and license. The binary is ad hoc signed. You can also build from source.

## Start a run

From a trusted Git repository with at least one commit, run these commands in a fresh Herdr pane.

```sh
kitchen doctor
kitchen
```

Discuss the goal with Chef. For example, ask Chef to add a keyboard shortcut, cover focus behavior with tests and verify it in a browser. If you want a particular Figma file, give Chef its link and the scope of permitted changes. Chef plans the work and chooses which checks apply.

| Command | Result |
| --- | --- |
| `kitchen` | Start Chef. Published work starts from the remote default branch and goes to a new PR. |
| `kitchen --local` | Start from committed HEAD and keep the verified result on a local `kitchen/<id>` branch. |
| `kitchen --test 'npm ci && npm test'` | Require a shell command to succeed in an isolated checkout. |
| `kitchen board` | Watch runs without installing a plugin. |
| `kitchen status <id>` | Inspect tasks, pending questions, receipts, checks and recovery state. |
| `kitchen questions <id>` | Inspect questions, answers, recipients and acknowledgment times. |
| `kitchen stop <id>` | Stop the controller and preserve recoverable work. |
| `kitchen resume --detach <id>` | Continue a stopped or blocked job after resolving its blocker. |
| `kitchen clean <id>` | Remove completed worktrees. Add `--purge` to remove the run's records too. |

The controller never merges a PR. Keep Herdr and the Chef session open for questions and completion notices. Agent panes can require independent login, trust or OS permission setup. Kitchen does not answer those dialogs.

## What runs

1. Chef defines responsibilities, dependencies, contracts and acceptance criteria. Independent tasks run concurrently in detached Git worktrees. Workers can ask Chef about consequential decisions. Only the asking worker yields its slot.
2. Chef's answer reaches the requester and downstream workers. Chef can include other affected workers and the designer. A busy agent receives updates at its next handoff. Completed recipients recheck the integrated revision before verification. The controller requires explicit acknowledgment of each assigned decision.
3. Cross-provider code reviews and automated tests run first. Required web, iOS and macOS journeys run after those pass. Each UI check requires screenshot evidence. With Figma, the designer compares screenshots with the actual frames. Build products for automated tests are disposable. Reports and diagnostics stay with the run.
4. Reproducible failures return to the responsible worker for up to three correction rounds by default. Missing evidence, blocked checks and tool errors stop publication. A moving remote base triggers reintegration and new checks.

Chef defaults to `claude-mythos-5-2`. Workers use `claude-opus-5-5` and `gpt-6.3-astra`. Choose models available to your account with `--chef-model`, `--claude-model` and `--codex-model`. Run `kitchen chef -h` for all options.

For Figma jobs, enable the Figma tools in Claude Code. Web checks use Playwright. iOS checks require Xcode, an available iOS runtime and `agent-device`. Kitchen creates a dedicated simulator and checks its name and UDID before deletion. Mac checks prefer Computer Use and can use `agent-device` if available. UI judgments depend on agent access and the supplied acceptance criteria.

## Optional SSH builder

Kitchen runs agents and simulators locally. It can send an archive of committed source to a trusted SSH host for Expo iOS builds or a custom command. The target needs a working noninteractive SSH login, a verified host key and the project toolchain. The client embeds the builder script. A second Kitchen installation is unnecessary.

For a builder called `mac-mini`, mount the intended external drive at `/Volumes/SSD`. On the builder, verify the device and initialize a fresh build root.

```sh
(
  set -eu
  umask 077
  volume=/Volumes/SSD
  test ! -L "$volume"
  info=$(diskutil info -plist "$volume")
  field() { printf '%s\n' "$info" | plutil -extract "$1" raw -o - -; }
  test "$(field MountPoint)" = "$volume"
  uuid=$(field VolumeUUID)
  test -n "$uuid"
  mkdir -p "$HOME/.kitchen"
  test ! -e "$HOME/.kitchen/build-volume"
  base="$volume/kitchen-build"
  mkdir "$base"
  for name in work tmp artifacts derived-data npm cocoapods swiftpm; do
    mkdir "$base/$name"
  done
  printf '%s\n' "$uuid" > "$HOME/.kitchen/build-volume"
)
```

Set your SSH alias once on the client.

```sh
mkdir -p -m 700 "$HOME/.kitchen"
printf '%s\n' mac-mini > "$HOME/.kitchen/build-host"
kitchen doctor
kitchen cache
kitchen build --out dist -- sh -c 'npm ci && npm run build'
```

The SSD builder checks the mount, volume UUID and free space, and serializes builds. It removes per-run source and products on success or command failure. Reusable caches live under the build root. A custom command must honor the provided paths. See [the detailed guide](README.ko.md) for cache management, Expo requirements and recovery.

Job state under `~/.kitchen` can contain private instructions, screenshots and logs. Store it outside repositories. Review outputs before sharing them.

## Build and test

Go 1.24 or newer is required. Tests use disposable repositories and simulated CLIs. The terminal and simulator tests below target macOS.

```sh
go vet ./...
go test -race ./...
go build -trimpath -o kitchen .
bash testdata/decisions.sh
KITCHEN_TEST_SIM=1 go test -count=1 -run '^TestManagedSimulator$'
```

The last command creates, boots and removes a real simulator. See [LICENSE](LICENSE).
