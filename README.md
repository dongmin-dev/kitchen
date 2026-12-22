<div align="center">

# Kitchen

**Run a team of coding agents in [Herdr](https://github.com/herdrdev/herdr).**<br>
You talk to one agent. A team plans, builds, reviews and tests. You get one pull request for each repository that changes.

[![CI](https://github.com/dongmin-dev/kitchen/actions/workflows/ci.yml/badge.svg)](https://github.com/dongmin-dev/kitchen/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/dongmin-dev/kitchen)](https://github.com/dongmin-dev/kitchen/releases/latest)
[![Go](https://img.shields.io/github/go-mod/go-version/dongmin-dev/kitchen)](go.mod)
[![License](https://img.shields.io/github/license/dongmin-dev/kitchen)](LICENSE)

[Quick start](#quick-start) · [How it works](#how-it-works) · [Checking a task](#checking-a-task) · [Commands](#commands) · [Options](#options) · [Going further](#going-further)

</div>

## Why Kitchen

A strong model is good at planning and judging, but it is expensive, and its context fills up when the same session also writes the code and reads every diff. A model that reviews its own work also tends to agree with itself.

Kitchen splits the job across a team:

- **You talk only to Chef.** Chef is a Claude Code session that plans the work and reports back. It does not write the code.
- **Workers build in parallel.** Claude Code and Codex each take a task in their own Git worktree and Herdr pane, where you can watch them.
- **The other vendor reviews.** Codex reviews what Claude wrote, and Claude reviews what Codex wrote.
- **Nothing is published until it passes.** Review, tests and UI checks all have to pass, in every repository, before any pull request opens.
- **You merge.** Kitchen never merges a pull request, force-pushes, or pushes to your default branch.

## How it works

```mermaid
flowchart LR
    you([You]) <--> chef[Chef]
    chef --> workers[Workers<br/>Claude Code + Codex]
    chef -.-> designer[Designer<br/>Figma]
    designer -.-> workers
    workers --> proof{Task checks}
    proof -- pass or deferred --> integrate[Integrate]
    proof -- blocked --> chef
    integrate --> checks{Checks}
    checks -- fail --> fix[Fix round]
    fix --> checks
    checks -- pass --> pr([Pull requests])
```

1. **Plan.** Chef traces the relevant code and history, then gives each task an owner, dependencies and a way to check the result.
2. **Build.** By default up to four workers run at once. Kitchen runs scripted task checks before handing changes to dependent workers. A worker that needs a technical decision asks Chef. Chef asks you only when the decision is yours to make.
3. **Check.** The task commits are merged into one branch per repository and checked in order:

   | Check | Run by | What it does |
   | --- | --- | --- |
   | Task checks | Kitchen | Replays each scripted check on the integrated revisions |
   | Review | The other provider | Checks [code comments](#reviewing-code-comments), then reviews the full diff for defects and missed requirements |
   | Tests | Codex | Runs the project's tests, or your `--test` command, whose exit code decides |
   | Integration | Codex | With two or more repositories, checks that their changes work together |
   | UI | Codex | Walks the planned journeys on web, iOS or macOS and saves screenshots |
   | Design | Designer | Compares the screenshots with the Figma frames |

4. **Fix or publish.** A product failure after integration goes back to the worker that owns the code, for up to three rounds. When everything passes, Kitchen pushes `kitchen/<run-id>` and opens a pull request in each changed repository. A check that could not run stops the run so you can fix the cause and `kitchen resume`.

| Role | Default model |
| --- | --- |
| Chef | `claude-mythos-5-2` |
| Workers and reviewers | `claude-opus-5-6` and `gpt-6.3-astra` |
| Tester and UI checks | `gpt-6.3-astra` |
| Designer | `claude-opus-5-6` |

Chef always starts with `high` reasoning effort, including when you choose another model with `--chef-model` or `KITCHEN_CHEF`.

Claude workers, reviewers and the Designer share one model setting. If your account lacks Opus 5.6 access or its [data retention requirements](https://platform.claude.com/docs/en/models/opus-5-6/migration-guide) conflict with your policy, choose another model with `--claude-model` or `KITCHEN_CLAUDE`. The flag takes precedence.

## Quick start

**You need** macOS on Apple Silicon, [Herdr](https://github.com/herdrdev/herdr) 0.9.5 or later, Git with an author identity, and the `claude`, `codex` and `gh` CLIs, each logged in. Use a Codex CLI that has `codex delete`. Kitchen has been tested with 0.177.4.

**Install** the latest release:

```sh
cd "$(mktemp -d)"
gh release download --repo dongmin-dev/kitchen \
  --pattern 'kitchen-*-macos-arm64.zip' --pattern SHA256SUMS
shasum -a 256 -c SHA256SUMS
unzip -q kitchen-*-macos-arm64.zip
mkdir -p ~/Agents ~/.local/bin
mv kitchen ~/Agents/kitchen
ln -s ~/Agents/kitchen/kitchen ~/.local/bin/kitchen
```

Keep `~/.local/bin` on your `PATH`.

**Run** it from a Herdr pane, inside a Git repository or in a folder that holds several. For code changes, each participating repository needs at least one commit:

```sh
kitchen doctor
kitchen
```

Then tell Chef what you want, for example:

> Add a dark mode toggle to the settings screen, save the choice, and cover it with tests.

> [!WARNING]
> Kitchen starts Claude Code with `--dangerously-skip-permissions` and Codex with `--dangerously-bypass-approvals-and-sandbox`. Agents can do anything your account can do. Chef can also specify shell commands that Kitchen runs on your build host. The temporary checkout does not sandbox these commands. Use Kitchen on repositories and machines you trust.
>
> Kitchen permanently deletes its Codex worker and check conversations when it retires their panes. This includes any subagents those conversations spawned. Kitchen keeps its run reports, handoffs and evidence until you explicitly purge them.

> [!TIP]
> `kitchen --local` starts from your current `HEAD` and leaves the result on a local `kitchen/<run-id>` branch, with no push and no pull request.

## Checking a task

Describe the result you want in ordinary language. For example, if your project's `bin/slug` turns a run of spaces into two dashes, ask Chef to fix it and show what happens on that input before and after.

Chef picks an observable outcome and a way to check it for each task. For a bug, the plan might include this `proof` object.

```json
{
  "mode": "reproduce",
  "expect": "Two spaces between words produce one dash",
  "command": "actual=$(./bin/slug 'a  b') || exit 2; echo \"$actual\"; test \"$actual\" = a-b",
  "failure": "a--b"
}
```

Kitchen first runs this on the task's starting revision, including its prerequisites. The output must contain the exact line `a--b` and the exit code must be 1. If the tool is missing or the command already passes, Kitchen stops before the worker edits anything. After the change the same command must exit 0 and the failure line must be gone.

| Mode | When Kitchen checks it |
| --- | --- |
| `reproduce` | Confirm the specific failure before editing, then require success on the edits and integrated commit |
| `preserve` | Require success on all three runs, for example to keep a refactor compatible with an existing caller |
| `verify` | Require success on the edits and integrated commit, for example to exercise a new CLI option |
| `web`, `ios`, `macos` | Defer to the corresponding UI journey and screenshots after integration |
| `review` | Defer a criterion that needs judgment, such as whether an explanation is clear, to the independent reviewer |

Scripted checks run with `/bin/sh -ec` on the selected build host. Each invocation gets a disposable shallow checkout. Include setup in the command and use relative paths. Before integration a task sees only its own checkout, assigned dependencies and read-only references. Exit 1 signals a failed assertion. Use other nonzero codes for setup errors. For performance work, include measurements in the output so the reviewer can compare them. Kitchen enforces exit codes and the specified failure line. A reviewer still needs to judge whether the check tests the right behavior.

A failed worktree check keeps the edits and holds dependent tasks. Ask Chef to inspect the log and correct the cause before resuming. A failed assertion after integration goes back to the task owner, within the run's fix budget. Each round repeats the scripted checks before review. The separate test and UI requirements still apply. The test agent must save a nonempty `results.log`. For `--test`, Kitchen captures the command output itself.

Set `id` to the run ID that Chef returned, then inspect the evidence.

```sh
kitchen proof "$id"
kitchen proof --json "$id"
```

The report shows expectations, attempts in time order, log paths and the latest checks. A baseline `PASS` for `reproduce` means Kitchen observed the planned failure. The worktree head identifies the parent of the edits. The integrated head identifies the commit tested for publication. Logs stay on your machine through `kitchen clean` unless you add `--purge`. Review logs before sharing them.

This workflow draws on Lauren Tan's [Loops You Can Trust](https://x.com/poteto/status/2069824386283319343) and [pstack](https://github.com/cursor/plugins/tree/main/pstack). It works with Kitchen's existing providers. No Cursor installation is required.

### Reviewing code comments

Kitchen applies [pstack's `/no-comments` rule](https://github.com/cursor/plugins/blob/main/pstack/skills/no-comments/SKILL.md) automatically. Workers check their changes before handoff. If a comment explains a surprise in code they control, they clarify the code or capture the constraint in a test. For example, Kitchen tests that a failed SSH connection cannot count as reproducing a bug.

The independent reviewer checks the diff first. Licenses, public API contracts, necessary directives and evidence of external constraints stay. A suppression that hides a real bug needs a fix. For a wider cleanup, name the files in your request to Chef.

Each reviewer records exceptions in `comments.keep` and required changes in `comments.fix`. Each entry needs a file, line and reason. Two empty lists mean the reviewer found no comments to flag or justify. The controller checks the report, blocks an incomplete pass and sends findings to the worker for repair. Use `kitchen proof --json <id>` to inspect both lists under `checks`.

## Commands

| Command | What it does |
| --- | --- |
| `kitchen [options] [goal]` | Start Chef in this pane |
| `kitchen repos` | Show which repositories Kitchen will use from this folder |
| `kitchen status [id]` | List runs, or show one run with its tasks, checks and questions |
| `kitchen proof [--json] <id>` | Inspect task checks, attempts and evidence paths |
| `kitchen board [id]` | The same view, refreshed every two seconds |
| `kitchen focus <id> <role>` | Jump to an agent's pane, for example `worker-2` |
| `kitchen questions <id>` | Show what workers asked and what Chef decided |
| `kitchen stop <id>` | Cancel a run and keep its work |
| `kitchen resume --detach <id>` | Continue a stopped or blocked run |
| `kitchen clean <id>` | Remove finished worktrees and panes and retry pending Codex deletions |
| `kitchen build [--worktree] [--out <path>] -- <command>` | Run a build on the selected host and optionally retrieve an artifact |
| `kitchen doctor` | Check tools, logins and the optional builder |

Chef runs most of these for you. Ask it about progress and it will check.

## Options

Options go before the goal: `kitchen --local --test 'npm ci && npm test' "fix the login redirect"`.

| Option | Default | Meaning |
| --- | --- | --- |
| `--local` | off | Work from `HEAD` and never publish |
| `--test <command>` | none | A shell command that must exit 0 on the selected build host for each changed repository |
| `--ui <list>` | planned by Chef | Extra required UI checks: `web`, `ios`, `macos` |
| `--figma` | off | Require a Figma design and compare any implemented UI |
| `--workers <policy>` | `mixed` | `mixed` keeps the provider Chef picks for each task. `claude` or `codex` uses one for all |
| `--jobs <n>` | `4` | Workers or checks running at once, 1 to 8 |
| `--fixes <n>` | `3` | Automatic fix rounds, 0 to 10 |
| `--minutes <n>` | `45` | Time limit for one agent turn, test or question |
| `--build-host <host>` | `~/.kitchen/build-host` | SSH host for builds, dependency installs and test commands |
| `--chef-model`, `--claude-model`, `--codex-model` | see above | Also `KITCHEN_CHEF`, `KITCHEN_CLAUDE`, `KITCHEN_CODEX` |

Run records, logs and screenshots are kept in `~/.kitchen/<run-id>/`. Set `KITCHEN_STATE_DIR` to move them.

## Going further

<details>
<summary><b>Working across several repositories</b></summary>

<br>

Start Kitchen in the folder that holds the repositories, for example `example/` with `client/`, `service/` and `shared/` inside.

- Inside a Git repository, Kitchen uses that repository alone. In a plain folder, it uses the Git repositories directly beneath it and skips everything else. `kitchen repos` shows the selection. Restart Chef after adding or removing a repository there.
- Chef makes one plan for the whole project and gives each task to one repository. A worker sees its own repository and read-only snapshots of the others its task depends on.
- Each repository that changes gets its own `kitchen/<run-id>` branch and pull request. Repositories used only for reference get neither.
- Pull requests open one at a time. If a run stops partway, `kitchen status <id>` shows which ones exist and `kitchen resume --detach <id>` opens the rest. Wait until all of them are open before merging any, because Kitchen will not publish the rest once a default branch has moved.

</details>

<details>
<summary><b>UI checks and Figma</b></summary>

<br>

| Platform | Needs |
| --- | --- |
| Web | Playwright available to Codex |
| iOS | Xcode with an iOS runtime, and `agent-device` |
| macOS | Computer Use, or `agent-device` |
| Figma | The Figma tools enabled in Claude Code |

- Chef decides which platforms a request touches. Every UI check must produce a screenshot to pass.
- The build host's active Xcode supplies the SDKs. For example, Xcode 27.3 includes the macOS 27.3 and iOS 27.3 SDKs. To test on iOS 27.3, [install its Simulator runtime](https://developer.apple.com/documentation/xcode/downloading-and-installing-additional-xcode-components) on the Mac running Kitchen.
- For iOS, Kitchen creates a simulator using the newest compatible runtime installed locally and deletes the device afterwards. The device is an iPhone 17 unless you set `KITCHEN_SIM_DEVICE`.
- For Expo apps, Kitchen runs `npm ci`, fingerprinting, native compilation and JavaScript repacking on the selected build host. It caches the native app there by project, toolchain and fingerprint, then returns a freshly bundled `.app` for the local simulator. Commit `package-lock.json` at the project root. The builder needs Xcode, Node.js, npm and CocoaPods.
- Chef brings in the Designer for new interfaces and visual redesigns unless you tell it not to. Give Chef a link to edit an existing file or ask for a new one.
- For design work alone, run `kitchen` as usual and ask Chef to edit only Figma. Include the file link and the frames to change. The Designer checks the rendered frames and returns a link, frame IDs and a summary in `kitchen status <id>`. No code worker, build, branch or pull request is needed. Omit `--ui` and `--test` for these runs.

</details>

<details>
<summary><b>Stopping, resuming and cleaning up</b></summary>

<br>

- `kitchen stop <id>` cancels a run. Finished task commits are kept, and the merged work stays on the local branch `kitchen-recovery/<id>` until it is published.
- `kitchen resume --detach <id>` continues from the last checkpoint. Kitchen can reuse tests with retained logs and reviews with unchanged evidence for the same commits. Scripted checks on integrated revisions, integration and UI checks run again before publication. Older saved plans without task proofs keep their original checks.
- `kitchen resume --detach --extra-fixes 1 <id>` gives a run that used up its fix rounds one more, up to 10 in total.
- If Kitchen cannot confirm that an agent received its prompt, or an agent goes idle for 30 seconds without handing anything back, the run stops and Chef looks into it. A handoff that arrives late is picked up on resume.
- Resuming reassigns a task whose agent pane is gone. Add `--retry-missing` when the pane is still open but idle with nothing handed back, or for a Figma-only run.
- When a Codex pane is retired, Kitchen deletes its conversation. If that fails, `kitchen status <id>` shows it as pending, and resuming the run or `kitchen clean <id>` tries again.
- `kitchen clean <id>` cleans up a finished run and keeps its branch, pull request and records. Add `--discard` to throw away an unfinished run, including uncommitted work, and `--purge` to delete the records too. `--purge` goes ahead even when a Codex conversation could not be deleted.

</details>

<details>
<summary><b>Building on a second Mac over SSH</b></summary>

<br>

Choose a trusted Mac with non-interactive SSH access, a verified host key, Git and the project's toolchain. Kitchen runs builds and test commands there. Editing, Git operations, simulator and browser control, screenshots and handoffs stay on your Mac. The builder does not need Kitchen.

```sh
mkdir -p ~/.kitchen
echo mac-mini > ~/.kitchen/build-host
kitchen doctor
kitchen build --out dist -- sh -ec 'npm ci && npm run build'
kitchen build --worktree -- sh -ec 'npm ci && npm test'
```

**Host selection.** `--build-host` for a session or `--host` for a standalone build takes precedence over `KITCHEN_BUILD_HOST`, then the `build-host` file in the state directory. A run keeps its selected host on resume. The `--local` option controls Git publication only. With a builder configured, connection errors and failed commands stop that build. Kitchen never retries it locally. With no builder configured or an explicitly empty override, builds run on this Mac.

**Source and results.** A standalone `kitchen build` sends a Git archive of the committed `HEAD` and refuses tracked edits. Add `--worktree` to send the tip commit, current edits, deletions and non-ignored new files. Keep the state directory outside the checkout. Worktree builds use a temporary index and a shallow checkout without the original remote settings or hooks. Review untracked files for secrets before sending them. Tracked files are included even if a later ignore rule matches them.

Every invocation starts in a fresh checkout. Combine setup, compilation and tests in a single shell command. Use relative paths and configure required tools, environment variables and services on the builder. Without `--out`, output streams to your terminal. With `--out`, logs go to stderr and stdout gives the returned file or directory under `~/.kitchen/artifacts/`.

**Workers and checks.** Kitchen sends the current task checkout and its assigned sibling repositories. Inside an assigned agent shell, `kitchen build` uses these same checkouts and the run’s pinned host. Chef delegates development to the workers. Its own direct tool calls use the committed snapshot rules of standalone builds. The entire `--test` command runs there. Claude Code and Codex receive a per-run `kitchen-build` command for scripts and multi-step jobs. For example, a worker can fetch a web build with `kitchen-build --out dist -- sh -ec 'npm ci && npm run build'` and serve the returned directory locally. Task artifacts are removed with the task checkout.

Kitchen routes common commands such as `xcodebuild`, `swift`, `npm`, `pio`, `make`, `go` and `cargo` through this launcher in agent shells. Local `xcrun simctl` commands still control the simulator. Agents retain full permissions. An arbitrary script, a tool outside the managed shell or a changed shell environment can bypass command routing. Use the launcher explicitly for custom commands. `kitchen status <id>` shows the host and build counts. The run's `builds.jsonl` records the host, scope, kind, timing and outcome of managed commands without command arguments or environment values.

To keep builds and caches on an external drive, mount it at `/Volumes/SSD` on the builder and run this there once:

```sh
base=/Volumes/SSD/kitchen-build
mkdir -p "$base"/{work,tmp,artifacts,derived-data,npm,cocoapods,swiftpm} ~/.kitchen
diskutil info -plist /Volumes/SSD | plutil -extract VolumeUUID raw -o - - > ~/.kitchen/build-volume
```

Kitchen then refuses to build unless that exact volume is mounted and has 10 GiB free. A builder named `mac-mini` always requires this setup. Optionally create `$base/tools/bin` for tools used only by Kitchen jobs. Kitchen prepends that directory to the builder's `PATH` and keeps Go and PlatformIO caches under `$base/tmp`. `kitchen cache` shows the cache sizes, and `kitchen cache --clear derived-data` empties one.

</details>

<details>
<summary><b>Herdr board plugin</b></summary>

<br>

The release folder is also a Herdr plugin that shows the run list in its own tab:

```sh
herdr plugin link ~/Agents/kitchen
herdr plugin pane open --plugin dongmin.kitchen --entrypoint board
```

</details>

<details>
<summary><b>Building from source</b></summary>

<br>

The [Kitchen verification skill](.agents/skills/verify-kitchen/SKILL.md) maps user workflows to repeatable checks. Building requires Go 1.24 or later. The tests also use Python 3 for the Codex CLI fixture. They use throwaway repositories and stand-in CLIs, so they call no models and open no pull requests.

With Kitchen already installed, run the following from this repository to build on your configured host.

```sh
kitchen build --worktree --out kitchen -- go build -trimpath -o kitchen .
```

For development on the builder itself, run these checks there. GitHub Actions runs its own independent checks on hosted macOS runners.

```sh
go vet ./...
go test -race ./...
go build -trimpath -o kitchen .
bash testdata/decisions.sh
bash testdata/project.sh
bash testdata/design.sh
```

</details>

## History

Kitchen 1.x was a shell script. It is kept at the [`1.0.0` tag](https://github.com/dongmin-dev/kitchen/tree/1.0.0). Version 2 does not import 1.x sessions.

## License

[MIT](LICENSE)
