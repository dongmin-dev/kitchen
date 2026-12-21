#!/bin/sh
set -eu
prompt=$(cat "$1")
agent=$2
here=$(basename "$PWD")
echo "$here $agent" >> "$TRACE.agents"
reply='{"status":"PASS","detail":"fixture evidence"}'
case "$prompt" in
  *"Verify cross-repository integration of"*)
    test ! -e .git
    test -f one/a
    test -f 'two words/b'
    test ! -f one/b
    test ! -f 'two words/a'
    if [ "$MODE" = project-conflict ]; then
      cmp one/a 'two words/b'
      cmp one/a zeta/c
    fi
    if [ "$MODE" = project-chain ]; then
      cmp one/a 'two words/b'
      cmp one/a zeta/module-3
      cmp one/a one/module-4
    fi
    echo integration >> "$TRACE"
    case "$MODE" in
      project-block) reply='{"status":"BLOCKED","detail":"dependency unavailable"}' ;;
      project-bad) reply='{"status":"FAIL","detail":"unknown owner","repo":"../other"}' ;;
      project-dirty) echo edit > one/a ;;
      project-fix) if [ ! -s 'two words/fixed' ]; then reply='{"status":"FAIL","detail":"incompatible protocol","repo":"two words"}'; fi ;;
    esac ;;
  *"You are the Figma Designer."*) test "$here" = 'two words'
    reply='{"status":"PASS","url":"https://www.figma.com/design/fixture/UI","detail":"grid","frames":["1:2"]}' ;;
  *"Compare the implementation screenshots"*) test "$here" = 'two words'; test -s b; echo compared >> "$TRACE"
    if [ "$MODE" = project-visual ] && [ ! -f fixed ]; then reply='{"status":"FAIL","repo":"two words","detail":"spacing mismatch"}'; fi ;;
  *"Actually walk this flow:"*)
    test "$here" = 'two words'
    dest=$(sed -n 's/^Inspect git diff .*Evidence directory: //p' "$1")
    cp "$TRACE.png" "$dest/ui.png"
    echo "ui $here" >> "$TRACE" ;;
  *"Recheck completed work"*) echo "recheck $here" >> "$TRACE" ;;
  *"Implement only task 1:"*)
    test "$here" = one
    test "$(cat README)" = "$here"
    if [ "$MODE" = project-read ]; then test -f ../zeta/README; test ! -e '../two words'; fi
    echo contract > a ;;
  *"Resolve ONLY"*) test "$here" = one; echo conflict >> "$TRACE"; echo merged > a ;;
  *"Implement only task 2:"*"parallel variant"*) test "$here" = one; echo competing > a ;;
  *"Implement only task 3:"*"first consumer"*) test "$(cat ../one/a)" = merged; cp ../one/a b ;;
  *"Implement only task 4:"*"second consumer"*) test "$(cat ../one/a)" = merged; cp ../one/a c ;;
  *"Implement only task 2:"*)
    test "$here" = 'two words'
    test ! -e a
    if [ "$MODE" = project-ask ]; then
      echo b > b
    else
      test -s ../one/a
      cp ../one/a b
    fi
    if [ "$MODE" = project-tamper ]; then echo tamper > ../one/a; fi
    if [ "$MODE" = project-delayed ]; then touch "$TRACE.panes/$3.busy"; fi
    if [ "$MODE" = project-pause ]; then reply='{"status":"BLOCKED","detail":"tool unavailable"}'; fi ;;
  *"Implement only task 3:"*)
    test "$here" = zeta
    if [ "$MODE" = project-chain ]; then cmp ../one/a '../two words/b'; fi
    cp ../one/a module-3 ;;
  *"Implement only task 4:"*)
    test "$here" = one
    cmp a '../two words/b'
    cmp a ../zeta/module-3
    cp a module-4 ;;
  *"Correct the following"*) test "$here" = 'two words'; test -s ../one/a; echo fix >> "$TRACE"; echo repaired > fixed ;;
  *"Independently review"*)
    reply='{"status":"PASS","detail":"fixture evidence","comments":{"keep":[],"fix":[]}}'
    test -f ../one/a
    if [ "$MODE" != project-only ]; then test -f '../two words/b'; fi
    echo "review $here $agent" >> "$TRACE"
    if [ "$MODE" = project-review ] && [ "$here" = 'two words' ] && [ ! -s fixed ]; then
      reply='{"status":"FAIL","detail":"README is wrong"}'
    fi ;;
  *"Inspect git diff"*)
    dest=$(sed -n 's/^Inspect git diff .*Evidence directory: //p' "$1")
    git status --short --branch > "$dest/results.log"
    echo "tests $here" >> "$TRACE" ;;
  *) exit 29 ;;
esac
printf '%s\n' "$reply"
