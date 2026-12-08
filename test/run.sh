#!/bin/bash
# Scenario tests for bin/kitchen against stub herdr, codex, gh, xcrun, ssh, scp, and the
# build tools (npm, npx, xcodebuild; rsync is the real one).
# Usage: test/run.sh
set -uo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
export PATH="$ROOT/test/stubs:$PATH" HERDR_ENV=1 KITCHEN_DATA="$T/data" STUB_LOG="$T/log"
K="$ROOT/bin/kitchen"
fails=0

ok()   { echo "ok    $1"; }
fail() { echo "FAIL  $1"; fails=$((fails+1)); }
check() { local what=$1; shift; if "$@" >/dev/null 2>&1; then ok "$what"; else fail "$what"; fi; }
has()  { grep -qF -- "$2" <<<"$1"; }
calls() { grep -cF -- "$1" "$STUB_LOG" || true; }

# A repository with an origin, the way kitchen expects it.
git init -q --bare -b main "$T/origin.git"
git init -q -b main "$T/repo"
cd "$T/repo" || exit 1
git -c user.name=t -c user.email=t@t commit -q --allow-empty -m init
git remote add origin "$T/origin.git"; git push -q -u origin main; git remote set-head origin main
W="$T/data/worktrees/repo--w1"

echo "# worker"
out=$("$K" worker w1 feat/x 2>&1)
check "prints the worker line"            has "$out" "worker=w1"
check "creates the worktree on the branch" test "$(git -C "$W" branch --show-current)" = feat/x
check "writes the record"                  grep -q '^BASE=origin/main$' "$T/data/state/w1"
check "links the shared notes"             test -L "$W/.kitchen/notes.md"
check "keeps .kitchen out of git"          grep -qx '.kitchen/' "$T/repo/.git/info/exclude"
check "starts claude without prompts"      has "$(cat "$STUB_LOG")" "[--dangerously-skip-permissions]"
check "refuses a duplicate name"           bash -c "! '$K' worker w1 feat/y"
check "opens the workers workspace"        has "$(cat "$STUB_LOG")" "[--label] [repo workers]"
check "labels the pane"                    has "$(cat "$STUB_LOG")" "[pane] [rename] [w1:p1] [w1]"

echo "# second worker"
"$K" worker w5 feat/five >/dev/null 2>&1
check "shares the workers workspace"       test "$(calls '[workspace] [create]')" = 1
check "gets its own pane"                  grep -q '^PANE=w1:s1$' "$T/data/state/w5"
check "splits the wide pane to the right"  has "$(cat "$STUB_LOG")" "[pane] [split] [w1:p1] [--direction] [right]"
"$K" "done" w5 --force >/dev/null 2>&1
check "closes its pane when done"          has "$(cat "$STUB_LOG")" "[pane] [close] [w1:s1]"

echo "# existing branch"
git -C "$T/repo" branch feat/kept
out=$("$K" worker w6 feat/kept 2>&1)
check "continues an existing branch"       test "$(git -C "$T/data/worktrees/repo--w6" branch --show-current)" = feat/kept
"$K" "done" w6 --force >/dev/null 2>&1

echo "# worker rollback"
out=$(STUB_FAIL_WORKSPACE=1 "$K" worker w2 feat/z 2>&1)
check "reports the failure"                has "$out" "nothing was left behind"
check "leaves no worktree"                 test ! -e "$T/data/worktrees/repo--w2"
check "leaves no branch"                   bash -c "! git -C '$T/repo' rev-parse --verify -q feat/z"
check "releases the lock"                  test ! -e "$T/data/lock"

echo "# check"
out=$("$K" check w1 2>&1)
check "prints the verdict"                 has "$out" "[P1] Off-by-one"
check "prints the card"                    has "$out" "TESTS: 2/2"
check "keeps the transcript out"           bash -c "! grep -q noise '$W/.kitchen/review.txt'"
check "saves the transcript"               grep -q noise "$W/.kitchen/review.log"
check "opens the checks workspace"         has "$(cat "$STUB_LOG")" "[--label] [repo checks]"
check "opens the check pane once"          test "$(calls '[repo checks]')" = 1
"$K" check w1 >/dev/null 2>&1
check "does not repeat for the same commit" test "$(calls 'codex [review]')" = 1
git -C "$W" -c user.name=t -c user.email=t@t commit -q --allow-empty -m fix
"$K" check w1 >/dev/null 2>&1
check "runs again for a new commit"        test "$(calls 'codex [review]')" = 2
check "reuses the check pane"              test "$(calls '[repo checks]')" = 1
git -C "$W" -c user.name=t -c user.email=t@t commit -q --allow-empty -m fix2
out=$(STUB_FAIL_REVIEW=1 "$K" check w1 2>&1)
check "reports a failed review as a tool error" has "$out" "command FAILED (exit 3)"
n=$(calls 'codex [review]')
"$K" check w1 >/dev/null 2>&1
check "reviews again after a failed review" test "$(calls 'codex [review]')" = $((n+1))
git -C "$W" -c user.name=t -c user.email=t@t commit -q --allow-empty -m fix3
out=$(STUB_FAIL_TEST=1 "$K" check w1 2>&1)
check "reports a missing card as a tool error" has "$out" "NO CARD (exit 1)"
n=$(calls 'codex [review]'); t=$(calls 'codex [exec]')
out=$("$K" check w1 2>&1)
check "tests again after a failed test"    test "$(calls 'codex [exec]')" = $((t+1))
check "keeps the review that succeeded"    test "$(calls 'codex [review]')" = "$n"
check "prints both results then"           bash -c 'grep -qF "[P1]" <<<"$1" && grep -qF "TESTS: 2/2" <<<"$1"' _ "$out"

echo "# tail"
mkdir -p "$T/home/.claude/projects/p"
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"first"}]}}' \
  '{"type":"user","message":{"content":"x"}}' \
  '{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"t"},{"type":"text","text":"last message"}]}}' \
  > "$T/home/.claude/projects/p/sess1.jsonl"
check "prints the agent's last message"    test "$(HOME="$T/home" "$K" tail w1)" = "last message"

echo "# sim"
sim=$(cd "$W" && "$K" sim 2>&1)
check "creates a simulator for the worktree" grep -q "kitchen-repo--w1 ($sim) (Booted)" "$STUB_LOG.sims"
check "prints the same one again"          test "$(cd "$W" && "$K" sim 2>&1)" = "$sim"
check "creates it only once"               test "$(calls '[simctl] [create]')" = 1
git -C "$W" -c user.name=t -c user.email=t@t commit -q --allow-empty -m again
"$K" check w1 >/dev/null 2>&1
check "shuts it down after a check"        grep -q "($sim) (Shutdown)" "$STUB_LOG.sims"

echo "# app"
"$K" worker wa feat/app >/dev/null 2>&1
A="$(cd "$T/data/worktrees/repo--wa" && pwd -P)"
echo '{"dependencies":{"expo":"1"}}' > "$A/package.json"
git -C "$A" add package.json; git -C "$A" -c user.name=t -c user.email=t@t commit -q -m expo
app=$(cd "$A" && "$K" app 2>/dev/null)
check "prints the app of the worktree"     test "$app" = "$A/.kitchen/app/demo.app"
check "builds the native part"             test -f "$app/native"
check "puts this worktree's JavaScript in" test "$(cat "$app/main.jsbundle")" = "$A"
(cd "$A" && "$K" app >/dev/null 2>&1)
check "builds a fingerprint only once"     test "$(calls 'xcodebuild [')" = 1
echo fp2 > "$A/.fingerprint"
(cd "$A" && "$K" app >/dev/null 2>&1)
check "builds again for a new fingerprint" test "$(calls 'xcodebuild [')" = 2
check "releases the build lock"            test ! -e "$T/data/apps/lock"
out=$(cd "$W" && "$K" app 2>&1)
check "refuses a project without Expo"     has "$out" "not an Expo project"
"$K" "done" wa --force >/dev/null 2>&1

echo "# build"
echo n1 > "$W/.fingerprint"
out=$(cd "$W" && "$K" build xcodebuild -scheme demo -sdk iphonesimulator 2>/dev/null)
check "prints the products of the worktree" test "$out" = "$(cd "$W" && pwd -P)/.kitchen/products"
check "builds files that are not committed" test -f "$out/Release-iphonesimulator/demo.app/n1"
check "passes the arguments to xcodebuild" has "$(cat "$STUB_LOG")" "[-scheme] [demo] [-sdk] [iphonesimulator]"
check "leaves the worktree's index alone"  test -z "$(git -C "$W" diff --cached --name-only)"
mkdir "$W/pkg"; echo n2 > "$W/pkg/.fingerprint"
out=$(cd "$W/pkg" && "$K" build xcodebuild -scheme demo 2>/dev/null)
check "builds in the folder it is run in"  test -f "$out/Release-iphonesimulator/demo.app/n2"
rm -r "$W/pkg"
(cd "$W" && "$K" build xcodebuild -scheme demo >/dev/null 2>&1)
echo root > "$W/rootfile"; mkdir "$W/pkg"; echo n4 > "$W/pkg/.fingerprint"
(cd "$W/pkg" && "$K" build xcodebuild -scheme demo >/dev/null 2>&1)
check "sends the whole worktree from a subfolder" test -f "$T/data/build/repo/src/rootfile"
rm -r "$W/pkg" "$W/rootfile"
(cd "$W" && "$K" build xcodebuild -scheme demo >/dev/null 2>&1)
out=$(cd "$W" && "$K" build --out dist sh -c 'mkdir dist && cat .fingerprint > dist/made' 2>&1)
check "runs any other build command"       test "$(cat "$W/dist/made")" = n1
check "prints what it brought back"        test "$out" = dist
check "lists the files with git there"     bash -c "cd '$W' && '$K' build --out dist sh -c 'mkdir -p dist && git ls-files > dist/list' >/dev/null 2>&1 && grep -qx .fingerprint dist/list"
rm -r "$W/dist"
check "brings nothing back without --out"  bash -c "cd '$W' && '$K' build sh -c 'mkdir dist' && test ! -e dist"
check "asks for a command"                 has "$(cd "$W" && "$K" build -scheme demo 2>&1)" "kitchen build xcodebuild"
check "fails when the command fails"       has "$(cd "$W" && "$K" build false 2>&1)" "'false' did not succeed"
check "drops files that were deleted"      test ! -e "$T/data/build/repo/src/pkg"
out=$(cd "$W" && STUB_FAIL_BUILD=1 "$K" build xcodebuild -scheme demo 2>&1)
check "refuses to run tests over there"    has "$(cd "$W" && "$K" build xcodebuild -scheme demo test 2>&1)" "build-for-testing"
check "fails when xcodebuild fails"        has "$out" "xcodebuild did not succeed"
check "shows xcodebuild's output"          has "$out" "error: build failed"
check "releases the build lock"            test ! -e "$T/data/build/lock"
rm "$W/.fingerprint"

echo "# done"
out=$("$K" "done" w1 2>&1)
check "refuses without a merged PR"        has "$out" "not merged"
check "keeps the worktree then"            test -d "$W"
out=$(STUB_PR_STATE=MERGED "$K" "done" w1 2>&1)
check "removes a merged worker"            has "$out" "merged branch feat/x"
check "removes the worktree"               test ! -e "$W"
check "deletes its simulator"              bash -c "! grep -q kitchen-repo--w1 '$STUB_LOG.sims'"
check "removes the branch"                 bash -c "! git -C '$T/repo' rev-parse --verify -q feat/x"
check "removes the record"                 test ! -e "$T/data/state/w1"
check "closes the worker pane"             has "$(cat "$STUB_LOG")" "[pane] [close] [w1:p1]"
check "closes the check pane"              has "$(cat "$STUB_LOG")" "[pane] [close] [w2:p1]"

echo "# done --force"
"$K" worker w3 feat/k >/dev/null 2>&1
out=$("$K" "done" w3 --force 2>&1)
check "removes the worker"                 test ! -e "$T/data/worktrees/repo--w3"
check "keeps the unmerged branch"          git -C "$T/repo" rev-parse --verify -q feat/k
"$K" worker w4 feat/stuck >/dev/null 2>&1
mkdir "$T/data/worktrees/repo--w4/locked"; touch "$T/data/worktrees/repo--w4/locked/f"; chmod a-w "$T/data/worktrees/repo--w4/locked"
"$K" "done" w4 --force >/dev/null 2>&1
check "keeps the record when removal fails" test -f "$T/data/state/w4"
chmod u+w "$T/data/worktrees/repo--w4/locked"
"$K" "done" w4 --force >/dev/null 2>&1
check "removes the leftovers on a second try" test ! -e "$T/data/worktrees/repo--w4"
check "removes the record then"            test ! -e "$T/data/state/w4"
check "leaves no worktree entry in git"    bash -c "! git -C '$T/repo' worktree list | grep -q w4"

echo "# settings"
mkdir -p "$T/data/projects"
echo "TESTER_EFFORT=low" > "$T/data/conf"
out=$("$K" conf 2>&1)
check "reads this machine's settings"      has "$out" "TESTER_EFFORT    low"
check "says where a value comes from"      bash -c 'grep "^TESTER_EFFORT" <<<"$1" | grep -q "data/conf$"' _ "$out"
printf 'TESTER_EFFORT=xhigh\nCODEX_MODEL=project-model\n' > "$T/data/projects/repo.conf"
out=$("$K" conf 2>&1)
check "lets the project win"               has "$out" "TESTER_EFFORT    xhigh"
check "names the project file"             bash -c 'grep "^CODEX_MODEL" <<<"$1" | grep -q "projects/repo.conf$"' _ "$out"
check "keeps the defaults for the rest"    bash -c 'grep "^SIM_MAX" <<<"$1" | grep -q "kitchen.conf$"' _ "$out"
check "ignores it in another project"      bash -c "! (cd '$T' && '$K' conf) | grep -q project-model"
"$K" worker wc feat/c >/dev/null 2>&1
git -C "$T/data/worktrees/repo--wc" -c user.name=t -c user.email=t@t commit -q --allow-empty -m c
"$K" check wc >/dev/null 2>&1
check "checks with the project's model"    has "$(cat "$STUB_LOG")" "[model=project-model]"
check "finds the project inside a worktree" bash -c "(cd '$T/data/worktrees/repo--wc' && '$K' conf) | grep -q project-model"
"$K" "done" wc --force >/dev/null 2>&1
rm "$T/data/conf" "$T/data/projects/repo.conf"

echo "# second machine"
export STUB_REMOTE_DATA="$T/remote"
printf 'REMOTE=true\nREMOTE_HOST=mini\nLOCAL_MAX=1\nREMOTE_KITCHEN=%q\n' "$K" > "$T/data/conf"
echo SECRET=1 > "$T/repo/.env"
RW="$T/remote/worktrees/origin--wr"
"$K" worker wl feat/l >/dev/null 2>&1
out=$("$K" worker wr feat/r 2>&1)
check "keeps workers here up to the limit"       bash -c "! grep -q '^ON=' '$T/data/state/wl'"
check "sends the second one over"          has "$out" "worker=wr"
check "says where it runs"                 has "$out" "on=mini"
check "records the machine"                grep -q '^ON=mini$' "$T/data/state/wr"
check "clones and branches over there"     test "$(git -C "$RW" branch --show-current)" = feat/r
check "copies the env file over"           test -f "$RW/.env"
check "makes no worktree here yet"         test ! -e "$T/data/worktrees/repo--wr"
"$K" worker ws feat/s --sim >/dev/null 2>&1
check "keeps a simulator worker here"      bash -c "! grep -q '^ON=' '$T/data/state/ws'"
echo "- [feat/l] from here" >> "$T/data/notes/repo.md"
echo "- [feat/r] from there" >> "$T/remote/notes/repo.md"
check "passes tell on"                     has "$("$K" tell wr hello 2>&1)" "sent to wr"
check "copies notes over"                  grep -q "from here" "$T/remote/notes/repo.md"
check "copies notes back"                  grep -q "from there" "$T/data/notes/repo.md"
check "passes wait on"                     has "$("$K" "wait" wr 2>&1)" "name=wr state=idle"
check "lists it with its machine"          has "$("$K" list 2>&1)" "wr  state=idle  branch=feat/r  on=mini"
check "refuses to check an unpushed branch" has "$("$K" check wr 2>&1)" "not on origin yet"
git -C "$RW" -c user.name=t -c user.email=t@t commit -q --allow-empty -m work
git -C "$RW" push -q origin feat/r
out=$("$K" check wr 2>&1)
check "checks the pushed branch here"      has "$out" "TESTS: 2/2"
check "checks the commit that was pushed"  test "$(git -C "$T/data/worktrees/repo--wr" rev-parse HEAD)" = "$(git -C "$RW" rev-parse HEAD)"
check "sends the results over"             test -f "$RW/.kitchen/card.txt"
echo '{"dependencies":{"expo":"1"}}' > "$T/data/worktrees/repo--wl/package.json"
git -C "$T/data/worktrees/repo--wl" add package.json; git -C "$T/data/worktrees/repo--wl" -c user.name=t -c user.email=t@t commit -q -m expo
echo fp3 > "$T/data/worktrees/repo--wl/.fingerprint"
app=$(cd "$T/data/worktrees/repo--wl" && "$K" app 2>/dev/null)
check "builds the app on the second machine" test -d "$T/remote/build/repo/dd"
check "brings the app back"                test -f "$app/native"
check "builds nothing here then"           test ! -e "$T/data/build/repo/dd/Build/Products/Release-iphonesimulator/demo.app/fp3"
echo n3 > "$T/data/worktrees/repo--wl/.fingerprint"
out=$(cd "$T/data/worktrees/repo--wl" && "$K" build xcodebuild -scheme demo 2>/dev/null)
check "runs xcodebuild on the second machine" test -f "$T/remote/build/repo/dd/Build/Products/Release-iphonesimulator/demo.app/n3"
check "brings the products back"           test -f "$out/Release-iphonesimulator/demo.app/n3"
(cd "$T/data/worktrees/repo--wl" && "$K" build --out dist sh -c 'mkdir dist && pwd > dist/where' >/dev/null 2>&1)
check "runs another command over there"    grep -q "$T/remote/build/repo/src" "$T/data/worktrees/repo--wl/dist/where"
check "runs no xcodebuild here then"       test ! -e "$T/data/build/repo/dd/Build/Products/Release-iphonesimulator/demo.app/n3"
sed -i '' 's/^REMOTE=true/REMOTE=false/' "$T/data/conf"
"$K" worker wo feat/o >/dev/null 2>&1
check "keeps every worker here when off"   bash -c "! grep -q '^ON=' '$T/data/state/wo'"
check "still reaches a worker over there"  has "$("$K" tell wr again 2>&1)" "sent to wr"
"$K" "done" wr --force >/dev/null 2>&1
check "removes it over there"              test ! -e "$RW"
check "removes its checkout here"          test ! -e "$T/data/worktrees/repo--wr"
check "removes its record here"            test ! -e "$T/data/state/wr"

echo
if [ "$fails" = 0 ]; then echo "all passed"; else echo "$fails failed"; exit 1; fi
