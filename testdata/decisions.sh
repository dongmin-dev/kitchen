#!/bin/bash
set -euo pipefail
bin="${KITCHEN_TEST_BINARY:-$PWD/kitchen}"
test -x "$bin"
d="$(mktemp -d "${TMPDIR:-/tmp}/chef.XXXXXX")"
trap 'rm -rf -- "$d"' EXIT
export HOME="$d" KITCHEN_STATE_DIR="$d/.codex/worktrees/chef" TRACE="$d/trace" MODE=pair PATH="$d:$PATH" GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
cp testdata/codex.py "$d/codex"; chmod +x "$d/codex"
cp testdata/herdr.sh "$d/herdr";chmod +x "$d/herdr"
export HERDR_ENV=1 HERDR_BIN_PATH="$d/herdr"
unset KITCHEN_CHEF KITCHEN_BUILD_HOST KITCHEN_BUILD_RUN KITCHEN_SSD
cat > "$d/claude" <<'FAKE'
#!/bin/bash
set -eu
test -t 0
test -t 1
test "$1" = --dangerously-skip-permissions
test "$2" = --model
test "$4" = --effort
test "$5" = high
if [[ "$3" = fixture-chef ]]; then
  echo CUSTOM_CHEF_COMPLETE
  exit 0
fi
test "$3" = claude-mythos-5-2
test "$6" = --append-system-prompt
test "$#" = 9
test "$8" = --settings
[[ "$9" = *"asyncRewake"* ]]
[[ "$7" = *"answer --share"* ]]
[[ "$7" = *"/no-comments"* ]]
for _ in 1 2; do
 r=$("$KITCHEN_CLI" dispatch <<'REQUEST'
{
  "goal": "local terminal test",
  "plan": {
    "title": "Pair",
    "acceptance": "verify",
    "tasks": [
      {
        "agent": "claude",
        "task": "fix slug spacing",
        "proof": {
          "mode": "reproduce",
          "expect": "Two spaces between words produce one dash",
          "command": "actual=$(./bin/slug 'a  b') || exit 2; echo \"$actual\"; test \"$actual\" = a-b",
          "failure": "a--b"
        }
      },
      {
        "agent": "codex",
        "task": "write b",
        "proof": {
          "mode": "verify",
          "expect": "b exists",
          "command": "test -s b"
        }
      }
    ],
    "web": "",
    "ios": "",
    "macos": ""
  }
}
REQUEST
)
 id=$(echo "$r" | head -1 | awk '{print $2}')
 wakeKitchenChef() {
   rc=0
   "$KITCHEN_CLI" _watch </dev/null 2>"$TRACE.wake" || rc=$?
   test "$rc" = 2
   grep -q "$id" "$TRACE.wake"
   cat "$TRACE.wake"
 }
 wakeKitchenChef
 grep -q "still active" "$TRACE.wake"
 "$KITCHEN_CLI" questions "$id"
 while IFS= read -r q; do
   echo "Stable IDs required for both workers" | "$KITCHEN_CLI" answer --share all "$id" "$q"
 done < <("$KITCHEN_CLI" questions "$id" | awk '/^ASK / {print $2}')
 for _ in 1 2 3; do
   wakeKitchenChef
   if grep -q "controller stopped" "$TRACE.wake"; then break; fi
   while IFS= read -r q; do
     echo "Stable IDs required for both workers" | "$KITCHEN_CLI" answer --share all "$id" "$q"
   done < <("$KITCHEN_CLI" questions "$id" | awk '/^ASK / {print $2}')
 done
 test "$("$KITCHEN_CLI" questions "$id" | grep -c Stable)" = 2
 "$KITCHEN_CLI" status "$id" | grep '  done'
 "$KITCHEN_CLI" clean "$id"
 "$KITCHEN_CLI" proof "$id" > "$TRACE.proof"
 grep -q "reproduced the expected failure" "$TRACE.proof"
 "$KITCHEN_CLI" proof --json "$id" | python3 -c '
import json, pathlib, sys
audit = json.load(sys.stdin)
assert audit["phase"] == "cleaned"
checks = audit["attempts"]
assert len(checks) == 5
assert all(c["status"] == "PASS" and pathlib.Path(c["evidence"]).is_file() for c in checks)
slug = [c for c in checks if c["task"] == 1]
assert [c["exit"] for c in slug] == [1, 0, 0]
assert [pathlib.Path(c["evidence"]).read_text().strip() for c in slug] == ["a--b", "a-b", "a-b"]
assert all("command" not in t for t in audit["tasks"])
reviews = [r for r in audit["checks"] if r["name"].startswith("review-")]
assert len(reviews) == 2
assert all(r["comments"] == {"keep": [], "fix": []} for r in reviews)
'
done
echo 'TWO_RUNS_COMPLETE'
FAKE
chmod +x "$d/claude"
mkdir "$d/repo"; cd "$d/repo"
git init -qb main
git config user.email 'fixture@example.invalid'; git config user.name Fixture
mkdir bin
cat > bin/slug <<'SLUG'
#!/bin/sh
printf '%s\n' "$1" | tr ' ' '-'
SLUG
chmod +x bin/slug
test "$(./bin/slug 'a  b')" = a--b
echo base > README; git add README bin/slug; git commit -qm base
/usr/bin/script -q "$d/custom" "$bin" --chef-model fixture-chef </dev/null
grep -q CUSTOM_CHEF_COMPLETE "$d/custom"
KITCHEN_CHEF=fixture-chef /usr/bin/script -q "$d/env" "$bin" </dev/null
grep -q CUSTOM_CHEF_COMPLETE "$d/env"
/usr/bin/script -q "$d/session" "$bin" --local --test 'test -x bin/slug && test -s b' </dev/null
grep -q TWO_RUNS_COMPLETE "$d/session"
test "$(git branch --list 'kitchen/*' | wc -l)" -eq 2
test "$(git worktree list | wc -l)" -eq 1
test "$(grep -c '^agent start .* --kind codex ' "$TRACE.herdr")" -eq "$(wc -l < "$TRACE.deletes")"
