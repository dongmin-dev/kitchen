<div align="center">

# Kitchen

**Run a team of coding agents in [Herdr](https://github.com/herdrdev/herdr).**<br>
You talk to one agent. A team plans, builds, reviews and tests. You get one pull request for each repository that changes.

[![CI](https://github.com/dongmin-dev/kitchen/actions/workflows/ci.yml/badge.svg)](https://github.com/dongmin-dev/kitchen/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/dongmin-dev/kitchen)](https://github.com/dongmin-dev/kitchen/releases/latest)
[![Go](https://img.shields.io/github/go-mod/go-version/dongmin-dev/kitchen)](go.mod)
[![License](https://img.shields.io/github/license/dongmin-dev/kitchen)](LICENSE)

[Quick start](#quick-start) · [How it works](#how-it-works) · [Commands](#commands) · [Options](#options) · [Going further](#going-further)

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
    workers --> integrate[Integrate]
    integrate --> checks{Checks}
    checks -- fail --> fix[Fix round]
    fix --> checks
    checks -- pass --> pr([Pull requests])
```

1. **Plan.** Chef reads the project and splits your goal into tasks with dependencies and file ownership.
2. **Build.** Up to four workers run at once. A worker that needs a technical decision asks Chef. Chef asks you only when the decision is yours to make.
3. **Check.** The task commits are merged into one branch per repository and checked in order:

   | Check | Run by | What it does |
   | --- | --- | --- |
   | Review | The other provider | Reviews the full diff for defects and missed requirements |
   | Tests | Codex | Runs the project's tests, or your `--test` command, whose exit code decides |
   | Integration | Codex | With two or more repositories, checks that their changes work together |
   | UI | Codex | Walks the planned journeys on web, iOS or macOS and saves screenshots |
   | Design | Designer | Compares the screenshots with the Figma frames |

4. **Fix or publish.** A failed check goes back to the worker that owns the code, for up to three rounds. When everything passes, Kitchen pushes `kitchen/<run-id>` and opens a pull request in each changed repository. A check that could not run stops the run so you can fix the cause and `kitchen resume`.

| Role | Default model |
| --- | --- |
| Chef | `claude-mythos-5-2` |
| Workers and reviewers | `claude-opus-5-5` and `gpt-6.3-astra` |
| Tester and UI checks | `gpt-6.3-astra` |
| Designer | `claude-opus-5-5` |

Chef always starts with `high` reasoning effort, including when you choose another model with `--chef-model` or `KITCHEN_CHEF`.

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
> Kitchen starts Claude Code with `--dangerously-skip-permissions` and Codex with `--dangerously-bypass-approvals-and-sandbox`. Agents can do anything your account can do. Use Kitchen on repositories and machines you trust.
>
> Kitchen permanently deletes its Codex worker and check conversations when it retires their panes. This includes any subagents those conversations spawned. Kitchen keeps its run reports, handoffs and evidence until you explicitly purge them.

> [!TIP]
> `kitchen --local` starts from your current `HEAD` and leaves the result on a local `kitchen/<run-id>` branch, with no push and no pull request.

## Commands

| Command | What it does |
| --- | --- |
| `kitchen [options] [goal]` | Start Chef in this pane |
| `kitchen repos` | Show which repositories Kitchen will use from this folder |
| `kitchen status [id]` | List runs, or show one run with its tasks, checks and questions |
| `kitchen board [id]` | The same view, refreshed every two seconds |
| `kitchen focus <id> <role>` | Jump to an agent's pane, for example `worker-2` |
| `kitchen questions <id>` | Show what workers asked and what Chef decided |
| `kitchen stop <id>` | Cancel a run and keep its work |
| `kitchen resume --detach <id>` | Continue a stopped or blocked run |
| `kitchen clean <id>` | Remove finished worktrees and panes and retry pending Codex deletions |
| `kitchen build [--out <path>] -- <command>` | Run a build or test command on a copy of this checkout, here or on an SSH builder |
| `kitchen doctor` | Check tools, logins and the optional builder |

Chef runs most of these for you. Ask it about progress and it will check.

## Options

Options go before the goal: `kitchen --local --test 'npm ci && npm test' "fix the login redirect"`.

| Option | Default | Meaning |
| --- | --- | --- |
| `--local` | off | Work from `HEAD` and never publish |
| `--test <command>` | none | A shell command that must exit 0 in each changed repository |
| `--ui <list>` | planned by Chef | Extra required UI checks: `web`, `ios`, `macos` |
| `--figma` | off | Require a Figma design and compare any implemented UI |
| `--workers <policy>` | `mixed` | `mixed` keeps the provider Chef picks for each task. `claude` or `codex` uses one for all |
| `--jobs <n>` | `4` | Workers or checks running at once, 1 to 8 |
| `--fixes <n>` | `3` | Automatic fix rounds, 0 to 10 |
| `--minutes <n>` | `45` | Time limit for one agent turn, test or question |
| `--build-host <host>` | `~/.kitchen/build-host` | SSH builder that runs every build and test |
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
- For iOS, Kitchen creates a simulator for the run and deletes it afterwards. The device is an iPhone 17 unless you set `KITCHEN_SIM_DEVICE`.
- For Expo apps, Kitchen builds the native app once per fingerprint and repacks the JavaScript for each commit. The project needs npm and a committed `package-lock.json` at its root.
- Chef brings in the Designer for new interfaces and visual redesigns unless you tell it not to. Give Chef a link to edit an existing file or ask for a new one.
- For design work alone, run `kitchen` as usual and ask Chef to edit only Figma. Include the file link and the frames to change. The Designer checks the rendered frames and returns a link, frame IDs and a summary in `kitchen status <id>`. No code worker, build, branch or pull request is needed. Omit `--ui` and `--test` for these runs.

</details>

<details>
<summary><b>Stopping, resuming and cleaning up</b></summary>

<br>

- `kitchen stop <id>` cancels a run. Finished task commits are kept, and the merged work stays on the local branch `kitchen-recovery/<id>` until it is published.
- `kitchen resume --detach <id>` continues from the last checkpoint. Reviews and tests that already passed for the same commits are reused. Integration and UI checks always run again.
- `kitchen resume --detach --extra-fixes 1 <id>` gives a run that used up its fix rounds one more, up to 10 in total.
- If Kitchen cannot confirm that an agent received its prompt, or an agent goes idle for 30 seconds without handing anything back, the run stops and Chef looks into it. A handoff that arrives late is picked up on resume.
- Resuming reassigns a task whose agent pane is gone. Add `--retry-missing` when the pane is still open but idle with nothing handed back, or for a Figma-only run.
- When a Codex pane is retired, Kitchen deletes its conversation. If that fails, `kitchen status <id>` shows it as pending, and resuming the run or `kitchen clean <id>` tries again.
- `kitchen clean <id>` cleans up a finished run and keeps its branch, pull request and records. Add `--discard` to throw away an unfinished run, including uncommitted work, and `--purge` to delete the records too. `--purge` goes ahead even when a Codex conversation could not be deleted.

</details>

<details>
<summary><b>Building on a second Mac over SSH</b></summary>

<br>

Agents, browsers and simulators always run on your machine. With a builder set, every build and test runs on another Mac that you reach over SSH without a password:

- Your `--test` command runs there.
- The Expo iOS app is fingerprinted, built and repacked there.
- Workers and checks send every command that installs dependencies, compiles, bundles, packages or tests the project there through `kitchen build`, and bring back only the products they run, install or serve locally.

Nothing has to be installed there except the project's toolchain. A tool that is missing there stops the run. Kitchen does not fall back to your machine. Builds run one at a time.

```sh
mkdir -p ~/.kitchen
echo mac-mini > ~/.kitchen/build-host
kitchen doctor
kitchen build -- sh -c 'npm ci && npm test'
kitchen build --out dist -- sh -c 'npm ci && npm run build'
```

`kitchen build` runs the command in a fresh copy of the committed `HEAD`. The path given with `--out` comes back under `~/.kitchen/artifacts/`.

| Option | Meaning |
| --- | --- |
| `--worktree` | Send uncommitted changes and new unignored files too |
| `--siblings` | Also send the committed `HEAD` of each Git checkout beside this one, as `../<name>` |
| `--host <host>` | Use another builder. An empty value builds on this machine |

To keep builds and caches on an external drive, mount it at `/Volumes/SSD` on the builder and run this there once:

```sh
base=/Volumes/SSD/kitchen-build
mkdir -p "$base"/{work,tmp,artifacts,derived-data,npm,cocoapods,swiftpm} ~/.kitchen
diskutil info -plist /Volumes/SSD | plutil -extract VolumeUUID raw -o - - > ~/.kitchen/build-volume
```

Kitchen then refuses to build unless that exact volume is mounted and has 10 GiB free. A builder named `mac-mini` always requires this setup. `kitchen cache` shows the cache sizes, and `kitchen cache --clear derived-data` empties one.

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

Building requires Go 1.24 or later. The tests also use Python 3 for the Codex CLI fixture. They use throwaway repositories and stand-in CLIs, so they call no models and open no pull requests.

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
