#!/bin/bash
set -euo pipefail
bin="${KITCHEN_TEST_BINARY:-$PWD/kitchen}"
test -x "$bin"
d="$(mktemp -d "${TMPDIR:-/tmp}/project.XXXXXX")"
trap 'rm -rf -- "$d"' EXIT
export HOME="$d" KITCHEN_STATE_DIR="$d/.codex/worktrees/project" TRACE="$d/trace" MODE=project-chain PATH="$d:$PATH"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
unset KITCHEN_BUILD_HOST
export HERDR_ENV=1 HERDR_BIN_PATH="$d/herdr" KITCHEN_CHEF=claude-mythos-5-2
mkdir -p "$KITCHEN_STATE_DIR" "$d/parent/notes"
echo mac-mini > "$KITCHEN_STATE_DIR/build-host"
cp testdata/codex.py "$d/codex"; chmod +x "$d/codex"
cp testdata/herdr.sh "$d/herdr"
cp testdata/gh.sh "$d/gh"
cp testdata/project-agent.sh "$d/project-agent.sh"
cat > "$d/claude" <<'FAKE'
#!/bin/bash
set -euo pipefail
test -t 0
test -t 1
test "$#" = 9
test "$1" = --dangerously-skip-permissions
test "$3" = claude-mythos-5-2
test "$6" = --append-system-prompt
[[ "$7" = *'["one","two words","zeta"]'* ]]
[[ "$7" = *'build host=mac-mini'* ]]
[[ "$7" = *'automatically open PRs=true'* ]]
[[ "$9" = *asyncRewake* ]]
echo chef >> "$TRACE"
r=$("$KITCHEN_CLI" dispatch <<'REQUEST'
{"goal":"exercise one project","plan":{"title":"Protocol","acceptance":"verify a complete round trip","tasks":[{"repo":"one","agent":"claude","task":"define protocol","proof":{"mode":"review","expect":"define protocol"}},{"repo":"two words","agent":"codex","task":"consume it","proof":{"mode":"review","expect":"consume it"},"after":[1]},{"repo":"zeta","agent":"claude","task":"forward it","proof":{"mode":"review","expect":"forward it"},"after":[2]},{"repo":"one","agent":"codex","task":"verify reply","proof":{"mode":"review","expect":"verify reply"},"after":[3]}],"web":"","ios":"","macos":""}}
REQUEST
)
id=$(echo "$r" | head -1 | awk '{print $2}')
"$KITCHEN_CLI" wait "$id" > "$TRACE.status"
cat "$TRACE.status"
grep -q '  done' "$TRACE.status"
grep -q 'integration  PASS' "$TRACE.status"
test "$(grep -c 'https://github.com/example/' "$TRACE.status")" = 3
"$KITCHEN_CLI" clean "$id"
echo PROJECT_COMPLETE
FAKE
chmod +x "$d/claude" "$d/herdr" "$d/gh"
cd "$d/parent"
for name in one 'two words' zeta; do
  git init -qb main "$name"
  git -C "$name" config user.email fixture@example.invalid
  git -C "$name" config user.name Fixture
  echo "$name" > "$name/README"
  git -C "$name" add README
  git -C "$name" commit -qm base
  git init --bare -qb main "$d/$name.git"
  git -C "$name" remote add origin "$d/$name.git"
  git -C "$name" push -q origin main
  echo draft > "$name/README"
done
/usr/bin/script -q "$d/session" "$bin" </dev/null
grep -q PROJECT_COMPLETE "$d/session"
test ! -e .git
test "$(grep -c '^chef$' "$TRACE")" = 1
test "$(grep -c '^workspace create' "$TRACE.herdr")" = 1
test "$(grep -c '^created ' "$TRACE")" = 3
test "$(grep -c '^agent start .* --kind codex ' "$TRACE.herdr")" -eq "$(wc -l < "$TRACE.deletes")"
grep -q '^k-r0-integration-' "$TRACE.deletes"
for name in one 'two words' zeta; do
  test "$(git -C "$name" branch --list 'kitchen/*' | wc -l)" -eq 1
  test "$(git -C "$name" worktree list | wc -l)" -eq 1
  test "$(cat "$name/README")" = draft
done
