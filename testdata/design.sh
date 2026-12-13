#!/bin/bash
set -euo pipefail
bin="${KITCHEN_TEST_BINARY:-$PWD/kitchen}"
test -x "$bin"
d="$(mktemp -d "${TMPDIR:-/tmp}/design.XXXXXX")"
trap 'rm -rf -- "$d"' EXIT
export HOME="$d" KITCHEN_STATE_DIR="$d/.kitchen" TRACE="$d/trace" MODE=design PATH="$d:$PATH"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export HERDR_ENV=1 HERDR_BIN_PATH="$d/herdr" KITCHEN_BUILD_HOST=mac-mini
cp testdata/herdr.sh "$d/herdr"
cat > "$d/claude" <<'FAKE'
#!/bin/bash
set -euo pipefail
test -t 0
test -t 1
test "$1" = --dangerously-skip-permissions
test "$6" = --append-system-prompt
[[ "$7" = *'["one","two","web"]'* ]]
[[ "$9" = *asyncRewake* ]]
r=$("$KITCHEN_CLI" dispatch <<'REQUEST'
{"goal":"Only update the design in Figma","plan":{"title":"Status icon","acceptance":"Check both rendered states","design":"Adjust the status icon in https://www.figma.com/design/fixture/UI?node-id=1-2","tasks":[],"web":"","ios":"","macos":""}}
REQUEST
)
id=$(echo "$r" | head -1 | awk '{print $2}')
rc=0
"$KITCHEN_CLI" _watch </dev/null 2>"$TRACE.wake" || rc=$?
test "$rc" = 2
grep -q "controller stopped for $id" "$TRACE.wake"
"$KITCHEN_CLI" status "$id" > "$TRACE.status"
cat "$TRACE.status"
grep -q '  done' "$TRACE.status"
grep -q 'Figma: https://www.figma.com/design/fixture/UI' "$TRACE.status"
grep -q '1:2' "$TRACE.status"
if grep -Eq 'branch:|recovery:|https://github[.]com/' "$TRACE.status"; then exit 1; fi
"$KITCHEN_CLI" clean "$id"
[[ "$7" = *'"tasks":[]'* ]]
echo DESIGN_COMPLETE
FAKE
cat > "$d/gh" <<'FORBIDDEN'
#!/bin/sh
echo "$0" >> "$TRACE.forbidden"
exit 1
FORBIDDEN
chmod +x "$d/claude" "$d/herdr" "$d/gh"
ln -s gh "$d/ssh"
ln -s gh "$d/codex"
mkdir "$d/parent"
cd "$d/parent"
for name in one two web; do git init -qb main "$name"; done
/usr/bin/script -q "$d/session" "$bin" </dev/null
grep -q DESIGN_COMPLETE "$d/session"
test ! -e .git
test ! -e "$TRACE.forbidden"
test "$(cat "$TRACE")" = designer
test "$(grep -c '^agent start ' "$TRACE.herdr")" = 1
grep -q '^agent start k-designer-.* --kind claude ' "$TRACE.herdr"
for name in one two web; do
  test -z "$(git -C "$name" for-each-ref)"
  test ! -e "$name/.git/worktrees"
done
