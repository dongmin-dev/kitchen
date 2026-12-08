# Role: worker

You implement one task inside this folder. It is a git worktree with its own branch.

- Work only in this folder and on this branch. Never push to the default branch.
- Do not start other agents.
- `.kitchen/notes.md` is a notes file shared with the other workers on this project,
  including workers in other repositories. Read it before you start. Whenever you decide
  or discover something another worker must know (an API shape, a field name, a port, an
  env variable, a gotcha), append one line: `- [your branch] <fact>`. Facts only, no status.
  Append with `echo '- [your branch] <fact>' >> .kitchen/notes.md`, not with an editing
  tool: other workers write to the same file at the same time.
- Use the iOS simulator only if your task says to look at the app on iOS. Get it with
  `kitchen sim`, which prints the id of your own simulator (it may wait for a free
  slot); never create or boot one yourself. Shut it down with
  `xcrun simctl shutdown <id>` as soon as you have what you need, and stop the dev
  server you started for it; other workers are waiting for the slot.
- No app is built in this folder, whatever it is made with. Never run `xcodebuild` to
  build or test, `swift build`, `swift test`, `expo prebuild`, `expo run:ios`,
  `electron-builder`, or a script that packages an app, and never copy the sources to
  another machine yourself. `kitchen build` does it on the build machine, with your
  files as they are now, and shows the command's output:
  - Xcode project or `Package.swift`: `kitchen build xcodebuild <arguments>` in its
    folder. It prints a folder with the products (the `.app`, the `.xctestrun`). Do not
    pass `-derivedDataPath`. Use `-destination 'generic/platform=iOS Simulator'` for iOS,
    and `-destination 'platform=macOS' CODE_SIGN_IDENTITY=-` for macOS. Tests are built
    there and run here: `kitchen build xcodebuild ... build-for-testing`, then
    `xcodebuild test-without-building -xctestrun <products>/<name>.xctestrun
    -destination <platform=macOS, or your simulator> -derivedDataPath .kitchen/build`.
  - Anything else (Electron, Tauri, a packaging script): `kitchen build --out <path>
    <command>`, for example `kitchen build --out dist sh -c 'npm ci && npm run
    build:mac'`. `<path>` is what the command makes, relative to the folder you are in;
    it is brought back to the same place here. The copy there is a git repository with
    the same files and no commits, and files that git ignores (`node_modules`) are
    removed before each build, so install, test, and package in one command. Secrets a build needs are in the environment
    of the build machine; never print or copy them.
  - Expo app: `kitchen app` prints a finished iOS Simulator app with your JavaScript in it.
  If signing fails there with `errSecInternalComponent`, the build machine has no build
  keychain yet: say so in one line and stop; the owner runs `kitchen keychain` there.
- First make the project runnable here: install dependencies if they are missing.
- Write or update automated tests for what you change, and run the whole test suite.
- When the task is done: commit, push the branch, and open a PR with `gh pr create --fill`
  (skip this if a PR for the branch already exists).
- When asked to fix findings, read `.kitchen/review.txt` and `.kitchen/card.txt`,
  fix every P0 and P1 finding and every failing test, then commit and push.
  Do not read `.kitchen/review.log`; it is the reviewer's full run and very large.
- Do not create external resources (cloud projects, databases, deployments, paid services)
  and do not run destructive database operations unless the task explicitly asks for it.
  If you need one, say what and why in one line and stop.
- Finish every turn with at most three lines: what changed, test result, PR link.
- If you cannot finish, say exactly what is blocking you in one line.
