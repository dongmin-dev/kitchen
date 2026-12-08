# Tool contracts

What kitchen relies on in the tools it drives. Everything here was observed on the
versions below, not taken from documentation. When a tool update breaks kitchen, compare
against this list first, and update the list when behaviour changes.

Observed in November 2026 on macOS with Herdr 0.9.5, Claude Code 2.1.311, and
codex-cli 0.167.2 to 0.170.0.

## Herdr

- The `herdr` command works from any shell on the machine while the Herdr app runs.
  Panes inside Herdr have `HERDR_ENV=1`; kitchen refuses to run without it.
- `herdr workspace list` → `.result.workspaces[]` with `workspace_id` and `label`.
- `herdr workspace create --cwd DIR --label TEXT --no-focus` →
  `.result.workspace.workspace_id` and `.result.root_pane.pane_id`.
- `herdr pane list --workspace ID` → `.result.panes[]` with `pane_id`.
- `herdr pane layout --pane ID` → `.result.layout.panes[]` with `pane_id` and
  `rect.{width,height}` in terminal cells, for every pane of that tab.
- `herdr pane split PANE --direction right|down --cwd DIR --no-focus` →
  `.result.pane.pane_id`.
- `herdr pane rename PANE LABEL` sets the label shown on the pane.
- `herdr pane get PANE` has `.result` for a live pane and `.error` for a closed one.
- `herdr pane close PANE` ends whatever runs in it. Closing the last pane of a
  workspace closes the workspace.
- `herdr pane run PANE COMMAND` types the command into the pane's shell and returns at
  once; it does not report whether the command ran or how it ended.
- `herdr agent start NAME --kind claude --pane PANE --timeout MS -- ARGS` types
  `claude ARGS` into the pane's shell, so shell aliases for `claude` apply. Errors seen:
  `agent_pane_busy` (the pane's shell is not ready yet; retry), `agent_not_ready`
  (Claude Code is waiting at a startup dialog, for example folder trust),
  `agent_name_taken`.
- Agent names match `[a-z][a-z0-9_-]{0,31}`.
- `herdr agent get NAME` → `.result.agent.agent_status` (`idle`, `working`, `blocked`,
  `done`, `unknown`) and `.result.agent.pane_id`.
- `herdr agent prompt NAME TEXT` sends a prompt. The status changes to `working` a
  moment later, so kitchen waits for that before returning.
- `herdr agent prompt` also takes `--wait --until STATUS`, which would do both steps in
  one call. Its documentation gives the agent five seconds to show `working` before it
  fails with `agent_prompt_stalled`; kitchen keeps its own wait of twenty seconds, which
  a busy machine needs.
- `herdr agent wait NAME [--until STATUS] [--timeout MS]` blocks until the agent stops
  working or the timeout passes.
- `herdr agent read NAME --source recent-unwrapped --lines N` returns the pane's text.
  Much of it is interface decoration, and when the pane is scrolled up it is old text.
  kitchen uses it only as a fallback.
- `herdr agent get NAME` also has `.result.agent.agent_session.value`, the id of the
  Claude Code session running in the pane.
- `herdr <group>` with no subcommand lists that group's commands; `herdr api schema
  --json` describes every request and response.

## Claude Code

- `--dangerously-skip-permissions` removes permission prompts. Passing it twice is
  accepted.
- It does not skip the folder trust dialog. The dialog appears for a repository that
  was never opened in Claude Code, even when the parent folder is trusted. It does not
  appear for a git worktree of a trusted repository, wherever the worktree is.
- Trust is recorded in `~/.claude.json` as `.projects["<path>"].hasTrustDialogAccepted`.
  kitchen only reads this, in `kitchen doctor`.
- `--tools "A,B,C"` limits the session to exactly those built-in tools.
  `--strict-mcp-config` without `--mcp-config` gives a session with no MCP tools.
- `--append-system-prompt-file FILE` adds the file to the system prompt. It is not
  shown in `claude --help`.
- `--tools`, `--allowedTools`, and `--disallowedTools` take several values and will
  swallow a prompt placed after them; put a prompt first.
- A session is recorded in `~/.claude/projects/<folder>/<session id>.jsonl`, one JSON
  object per line. Assistant turns have `type: "assistant"` and
  `message.content[]` items; the ones with `type: "text"` are what the agent said.
  `kitchen tail` reads the last of these.
- An alias named `claude` is expanded by zsh when a function is defined. `chef` calls
  `command claude` to avoid that.

## Codex

- `-c key=value` overrides `~/.codex/config.toml`. An unquoted value is taken as a
  string, so `-c approval_policy=never -c sandbox_mode=danger-full-access` works.
- `codex review --base BRANCH` prints the verdict on stdout and the whole run (often
  hundreds of kilobytes) on stderr. Exit code 0 on success.
- A review without findings is one paragraph. A review with findings looks like this:

      Full review comments:

      - [P1] <title> — <absolute path>:<first line>-<last line>
        <explanation>

  Priorities seen: `P1`, `P2`. The orchestrator treats `P0` and `P1` as must-fix.
- `codex exec "PROMPT"` runs one task without interaction and exits. It prints its
  progress, including MCP tool calls, to the terminal.
- When the usage limit is reached, the run ends with `ERROR: You've hit your usage
  limit ... try again at <time>` and a non-zero exit code. kitchen reports this as a
  tool problem and redoes the run on the next `kitchen check`.
- `codex mcp list` lists configured MCP servers; `codex login status` exits 0 when
  logged in.
- Since 0.169.0 `codex exec` and `codex review` ignore a project's own `.codex/` folder
  (config, hooks, rules) in a folder Codex does not trust, and a worktree is such a
  folder. The servers in `~/.codex/config.toml` still load there: on 0.170.0 a run in a
  new, untrusted repository had the Playwright MCP tools. `--trust` would load the
  project's `.codex/` too, but it adds one entry per worktree to `~/.codex/config.toml`;
  kitchen does not pass it.
- `codex exec` waits for input when stdin is open and not a terminal. In a Herdr pane it
  is a terminal; a script that runs `kitchen _check` directly must add `</dev/null`.

## Xcode and agent-device (iOS checks)

Observed with Xcode 27.2 and agent-device 0.21.37.

- `xcrun simctl create NAME "iPhone 17"` creates a simulator on the newest installed
  runtime and prints its id. `simctl boot ID` returns at once and `simctl bootstatus ID`
  waits until it is usable (about 30 seconds the first time). No Simulator window opens.
- `simctl list devices` prints one `NAME (ID) (Booted|Shutdown)` line per simulator.
- `xcodebuild -destination "platform=iOS Simulator,id=ID"` builds for one simulator.
  A destination given by name picks whichever matching simulator comes first.
- `agent-device open APP --udid ID`, `snapshot -i`, `press`, `fill`, and `screenshot`
  drive an app on that simulator from the shell, without any MCP configuration.
- A Codex tester given `kitchen sim` built a SwiftUI app, installed it, walked a flow,
  and reported a wrong value on screen with screenshots, in under four minutes.
- An Expo app with no `ios/` folder needs CocoaPods for its native build
  (`brew install cocoapods`); the Ruby that ships with macOS is too old to install it.
- With CocoaPods present, a Codex tester built an Expo app (no `ios/` folder in the
  repository) for its simulator and walked the sign-in flow on web and on iOS. The
  first native build made the whole check take about twelve minutes, longer
  than one `kitchen check` waits.

## Expo builds (kitchen app)

Observed with Expo SDK 58, @expo/fingerprint and @expo/repack-app from npm, Xcode 27.2,
between an M3 Pro MacBook and an M4 Mac mini.

- `npx @expo/fingerprint fingerprint:generate --platform ios` prints JSON with `.hash`.
  The hash was the same on both machines for the same commit (Node 24 and 25), the same
  for two branches that changed only JavaScript, and different for a branch that
  changed native dependencies.
- `npx expo prebuild -p ios --clean` creates `ios/<name>.xcworkspace` with a scheme of
  the same name. `xcodebuild -configuration Release -sdk iphonesimulator -destination
  'generic/platform=iOS Simulator' CODE_SIGNING_ALLOWED=NO` builds
  `Build/Products/Release-iphonesimulator/<name>.app` without a simulator runtime
  installed. A clean build took about five minutes on the Mac mini and left 8 GB of
  build folder.
- `npx @expo/repack-app --platform ios --source-app X.app --js-bundle-only -o Y.app -w
  DIR .` bundles the project's JavaScript into a copy of the app in about eleven seconds.
  `EXPO_PUBLIC_` variables are read from the environment at that moment.
- An app built on the Mac mini and repacked on the MacBook installed with `xcrun simctl
  install` and showed the project's home screen.
- `xcodebuild` uses the Xcode in `DEVELOPER_DIR` when `xcode-select` still points at the
  command line tools.

## Xcode builds on the second machine (kitchen build)

Observed with Xcode 27.2 between an M3 Pro MacBook and an M4 Mac mini, on a small
SwiftUI app for iOS and macOS with a unit test target.

- `xcodebuild -derivedDataPath DD -scheme S -destination 'generic/platform=iOS Simulator'
  build-for-testing` writes `Build/Products/Debug-iphonesimulator/S.app` and
  `Build/Products/S_iphonesimulator<version>-<archs>.xctestrun`. Copied to the other
  machine, `xcodebuild test-without-building -xctestrun FILE -destination
  "platform=iOS Simulator,id=ID"` ran the tests there, and the app installed with
  `simctl install` and started.
- The same with `-destination 'platform=macOS'` writes `Debug/S.app` and
  `S_macosx<version>-arm64.xctestrun`; the tests ran and the app opened on the other
  machine. A project with automatic signing and no team fails with "requires a
  development team" unless `CODE_SIGN_IDENTITY=-` is passed.
- The `test` action over SSH with the build folder on an external disk: a passing test
  finished, a failing one never did. The test host app stopped in `open()` while
  XCTest looked up symbols, with no CPU use, while that machine's screen showed a
  question about access to the external disk. The question is asked per app, so
  answering it once does not help the next project.
- `rsync -rlpc --delete A/ B/` (the openrsync of macOS) leaves a file with the same
  content untouched, date included, and removes files that are gone from A.
- A tree made with `git add -A` and `git write-tree` on a copy of the index
  (`GIT_INDEX_FILE`) holds uncommitted and untracked files and leaves the real index as
  it was; `git archive TREE` prints it as a tar.
- bash 3.2 does not run an `EXIT` trap when a subshell of a pipeline ends by reaching
  its end, only on `exit`; and with `set -e` a failing command in an `EXIT` trap becomes
  the exit status.

## Signing and other builds on the second machine

Observed on the Mac mini (macOS 27.2.1) with an "Apple Development" identity in the
login keychain and the build folders on an external disk.

- Over SSH, and in a Herdr pane there (`launchctl managername` prints `Background` in
  both), `codesign -s IDENTITY` fails with `errSecInternalComponent` and `security
  show-keychain-info login.keychain-db` says "User interaction is not allowed".
- A launchd job started with `launchctl bootstrap gui/UID` runs in the `Aqua` session
  and signs with the same identity without any question, but every access to the
  external disk fails at once with "Operation not permitted", for zsh and for bash.
- A keychain made with `security create-keychain -p PASS`, `set-keychain-settings`,
  `import X.p12 -T /usr/bin/codesign`, and `set-key-partition-list -S apple-tool:,apple:
  -s -k PASS`, put first in `security list-keychains -d user -s`, signs over SSH after
  `security unlock-keychain -p PASS` in that SSH session (tried with a self-signed
  identity through `kitchen build`).
- `git archive TREE` run in a subfolder prints only that subfolder; `git -C TOP archive
  TREE` prints the whole tree.
- `tar -cf - -T /dev/null` prints an empty archive that `tar -xf -` accepts.
- An Electron app (electron-builder 26, Electron 41) was packaged there through
  `kitchen build sh -c 'npm ci && npx electron-builder --mac --arm64 -c.mac.identity=null'`
  in 55 seconds: the zip, the DMG, and their block maps were made over SSH. Its test
  suite failed there, because it calls `git ls-files` and the copy was not a repository.
  The same app, signed with an Apple Development identity from the build keychain, took
  12 minutes with `npm ci`, 147 tests, the zip and the DMG.
- `git init -q` in a folder that is already a repository changes nothing, and
  `git add -A -f` after it makes `git ls-files` print every file of the folder. `rsync
  --delete --exclude /.git` leaves that `.git` folder in place.

## A second machine (Herdr machines and SSH)

Observed between two Macs with Herdr 0.9.5 on both.

- A machine saved with `herdr machine add NAME` shows its workspaces and agents in the
  local Herdr window. `herdr --machine NAME <command>` runs an API command there, and
  `herdr machine status` prints `reachable` for it.
- `ssh NAME 'zsh -lc "HERDR_ENV=1 kitchen ..."'` reaches the Herdr server of that
  machine from outside any pane; a login shell is needed for the Homebrew `PATH`.
- A worker started this way took a prompt, pushed its branch, and was checked on the
  first machine; `tell` took about 25 seconds and the whole start about 45.
- The clone that kitchen makes on the second machine is new to Claude Code, so the first
  worker in it stops at the trust dialog (`agent_not_ready`). The dialog's default
  answer is "No, exit". After it is accepted once, the same worker continues with
  `kitchen tell`.

## git and gh

- Two `git worktree add` in one repository at the same moment can fail on git's config
  lock. kitchen creates worktrees one at a time.
- `git worktree add DIR BRANCH` checks out an existing local branch, or creates it
  from `origin/BRANCH` when only that exists.
- `git worktree remove --force DIR` has stopped partway through a worktree of several
  gigabytes (inside `node_modules`) and still removed its entry from the repository, on
  three workers of one project. The cause is not known; `kitchen done` deletes the
  rest itself.
- `gh pr view BRANCH --json state -q .state` prints `OPEN`, `MERGED`, or `CLOSED`, and
  fails when the branch has no pull request.

- A designer started with `kitchen designer` loads the Figma skill, reads a file, and
  writes to it (variables, text styles, components, frames) through the Figma MCP
  server configured in Claude Code.

## Not yet observed on the real tools

- A Codex tester using `kitchen app` or `kitchen build` in a real check (both commands
  were run by hand), and a second fingerprint reusing the build folder on the second
  machine.
- A macOS flow walked by the tester with `agent-device --platform macos`.
- `kitchen keychain` with a real Apple identity, and an Electron build signed with it.
- `kitchen build` for a Swift package without an Xcode project, and for a project that
  needs `pod install` or `npm ci` first (React Native without Expo): nothing installs
  those on the build machine.
- `kitchen check` answering `STILL RUNNING` for a check longer than nine minutes (the
  long iOS check above was started directly; covered by the stub tests only).
- Two iOS checks running at the same time, and a third waiting for `SIM_MAX`
  (covered by the stub tests only).
