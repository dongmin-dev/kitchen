#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$TRACE.herdr"
store="$TRACE.panes"
mkdir -p "$store"
case "$1 $2" in
 "workspace list") echo '{"result":{"workspaces":[]}}'; exit 0 ;;
 "workspace create"|"tab create"|"pane split")
   case "$*" in *--no-focus) ;; *) exit 34;; esac
   prefix=root_pane
   if [ "$1" = tab ]; then
    test "$4" = "w1"; test "$9" = "--no-focus"; cwd=$8
   elif [ "$1" = pane ]; then
    test -f "$store/$3"; test "$8" = "--no-focus"; cwd=$7; prefix=pane
   else
    cwd=$6
   fi
   test -d "$cwd"
   echo "$cwd" > "$store/w1:p$$"
   printf '{"result":{"workspace":{"workspace_id":"w1"},"%s":{"pane_id":"w1:p%s"}}}\n' "$prefix" "$$"
   exit 0 ;;
 "pane rename") test -f "$store/$3"; exit 0 ;;
 "pane close")
   test -f "$store/$3"
   if [ "${MODE:-}" = close-error ]; then exit 1; fi
   touch "$store/$3.closed"; exit 0 ;;
 "agent start")
   test "$4" = "--kind" && test "$6" = "--pane" && test "${10}" = "--"
   case " $* " in *" -p "*|*" exec "*|*" --output-format "*|*" --json "*) exit 50;; esac
   case "$5" in
    claude) case " $* " in *" --dangerously-skip-permissions "*) ;; *) exit 31;; esac ;;
    codex) case " $* " in *" --dangerously-bypass-approvals-and-sandbox "*) ;; *) exit 32;; esac ;;
    *) exit 33 ;;
   esac
   case "${MODE:-}:$5" in
     canonical-start:codex|failed-start:codex)
       if [ ! -e "$store/$7.start" ]; then
         printf '%s\n' "$*" > "$store/$7.start"
         message='terminal write failed'
         if [ "$MODE" = canonical-start ]; then
           message='input contains a 1603-byte line but the terminal is in canonical mode with a 1024-byte limit; wait for the shell prompt and retry'
         fi
         printf '{"error":{"code":"agent_start_input_failed","message":"%s"},"id":"cli:agent:start"}\n' "$message" >&2
         exit 1
       fi
       test "$*" = "$(cat "$store/$7.start")" ;;
   esac
   echo "$7" > "$store/$3.id"
   echo "$5" > "$store/$3.kind"
   echo "00000000-0000-7000-8000-${3##*-}" > "$store/$3.uuid"
   exit 0 ;;
 "agent get")
   id=$(cat "$store/$3.id")
   agent=$(cat "$store/$3.kind")
   cwd=$(cat "$store/$id")
   uuid=$(cat "$store/$3.uuid")
   if [ "${MODE:-}" = replaced ]; then id="w9:p8"; fi
   state=idle; ready=true; seq=1; session=""
   if [ "$agent" = codex ] && [ "${MODE:-}" != no-session ]; then
     session=$(printf ',"agent_session":{"agent":"codex","kind":"id","value":"%s"}' "$uuid")
   fi
   if [ "${MODE:-}" = warming ] && [ ! -e "$store/$3.ready" ];then
      ready=false; touch "$store/$3.ready"
   fi
   if [ "${MODE:-}" = ready-unknown ] && [ ! -e "$store/$3.attempt" ]; then state=unknown; fi
   if [ -e "$store/$3.attempt" ]; then
     case "${MODE:-}" in
       stalled-dialog) state=blocked ;;
       stalled-replaced) id="w9:p8" ;;
       stalled-session) session=',"agent_session":{"agent":"codex","kind":"id","value":"00000000-0000-7000-8000-ffffffffffff"}' ;;
       stalled-activity) seq=3 ;;
       disappeared) echo agent_not_found >&2; exit 1 ;;
     esac
   fi
   if [ "${MODE:-}" = dialog ]; then state=blocked; fi
   if [ -f "$store/$3.busy" ]; then state=working; fi
   printf '{"result":{"agent":{"name":"%s","pane_id":"%s","terminal_id":"t-%s","agent":"%s","cwd":"%s","agent_status":"%s","interactive_ready":%s,"state_change_seq":%s%s}}}\n' "$3" "$id" "$3" "$agent" "$cwd" "$state" "$ready" "$seq" "$session"
   exit 0 ;;
 "agent read")
   id=$(cat "$store/$3.id")
   symbol=❯
   if [ "$(cat "$store/$3.kind")" = codex ]; then symbol=›; fi
   draft=""
   if [ -e "$store/$3.attempt" ]; then
     case "${MODE:-}" in
       stalled-draft) draft=$(sed 's/"/\\"/g' "$store/$3.attempt") ;;
       stalled-other) draft="unrelated input" ;;
     esac
   fi
   printf '{"result":{"read":{"pane_id":"%s","text":"──────\\n%s %s\\n──────"}}}\n' "$id" "$symbol" "$draft"
   exit 0 ;;
 "agent focus") test -f "$store/$3.id"; exit 0 ;;
 "agent prompt"|"agent send-keys")
   if [ "$2" = send-keys ]; then
     test -f "$store/$3.id"
     if [ "$4" = esc ]; then exit 0; fi
     test "$4" = enter
     test "$MODE" = stalled-draft
     set -- "$1" "$2" "$3" "$(cat "$store/$3.attempt")"
   else
     test "$5 $6 $7 $8 $9 ${10} ${11}" = "--wait --until working --until blocked --timeout 12000"
     if [ "${MODE:-}" = warming ]; then test -e "$store/$3.ready"; fi
     if [ ! -e "$store/$3.attempt" ]; then
       echo "$4" > "$store/$3.attempt"
       case "${MODE:-}" in
         not-ready) echo agent_not_ready >&2; exit 1 ;;
         uncertain) echo timeout >&2; exit 1 ;;
         stalled-late) : ;;
         stalled-*) echo agent_prompt_stalled >&2; exit 1 ;;
       esac
     elif [ "${MODE:-}" = stalled-repeat ]; then
       echo agent_prompt_stalled >&2; exit 1
     fi
   fi
   agent=$(cat "$store/$3.kind")
   id=$(cat "$store/$3.id")
   cd "$(cat "$store/$id")"
   echo "$4" >> "$store/$3.prompts"
   printf '{"result":{"agent":{"name":"%s","pane_id":"%s","terminal_id":"t-%s","agent":"%s","agent_status":"working"}}}\n' "$3" "$id" "$3" "$agent"
   task=$(printf '%s' "$4" | cut -d '"' -f2)
   prompt=$(cat "$task")
   out=$(sed -n 's/^Result file: //p' "$task" | tail -1)
   test ! -e "$out"
   if [ "${MODE:-}" = hang ]; then touch "$store/$3.busy";exit 0;fi ;;
 *) exit 29 ;;
esac
reply='{"status":"PASS","detail":"fixture evidence"}'
case "${MODE:-}:$3" in
 project-ask:k-worker-1-*|consult:k-worker-1-*|pair:k-worker-[12]-*|late*:k-worker-2-*|pause:k-worker-1-*|askdesign:k-designer-*)
   case "$prompt" in
    *"Compare the implementation screenshots"*) : ;;
    *"Chef decisions for this assignment"*)
      test -s "$store/$3.asked"
      echo "continued $3" >> "$TRACE"
      case "$3" in k-worker-1-*) test -e draft; rm draft;; esac ;;
    *)
      printf '%s' "$prompt" | grep -q '"ASK"'
      case "$3" in k-worker-1-*) echo draft > draft;; esac
      echo asked > "$store/$3.asked"
      printf '{"status":"ASK","detail":"Contract for %s? Prefer stable IDs."}\n' "$3" > "$out"
      exit 0 ;;
   esac ;;
 consult:k-worker-2-*)
   case "$prompt" in
    *"Continue this same assignment"*) echo "updated $3" >> "$TRACE" ;;
    *) touch "$store/$3.busy" ;;
   esac ;;
esac
if [ "${MODE#project}" != "$MODE" ]; then
  reply=$(sh "$HOME/project-agent.sh" "$task" "$agent" "$3")
else
case "$prompt" in
 *"You are the Figma Designer."*)
  case "$prompt" in
    *"Figma-only run"*)
      test "$agent" = claude
      test ! -e .git
      test ! -e README
      state_dir=$(cd "$KITCHEN_STATE_DIR" && pwd -P)
      case "$(pwd -P)" in "$state_dir"/*/trees/designer) ;; *) exit 50 ;; esac ;;
  esac
  echo designer >> "$TRACE"
  reply='{"status":"PASS","url":"https://www.figma.com/design/fixture/UI","detail":"grid","frames":["1:2"]}'
  case "$prompt" in
    *"Recheck the existing handoff"*)
      test -s b
      echo design-rechecked >> "$TRACE"
      if [ "$MODE" = late-switch ]; then reply='{"status":"PASS","url":"https://www.figma.com/design/different/UI","detail":"replacement","frames":["1:3"]}'; fi ;;
  esac
  case "$MODE" in
    blocked-design) reply='{"status":"BLOCKED","url":"","detail":"missing access","frames":[]}' ;;
    bad-design) reply='{"status":"PASS","url":"https://example.org/design/no","detail":"grid","frames":["1:2"]}' ;;
    other-design) reply='{"status":"PASS","url":"https://www.figma.com/design/other/UI","detail":"grid","frames":["1:2"]}' ;;
  esac ;;
 *"Compare the implementation screenshots"*)
  test -f b
  echo compared >> "$TRACE"
  if [ "$MODE" = visual-fix ] && [ ! -f fixed ]; then reply='{"status":"FAIL","detail":"spacing"}'; fi ;;
 *"Recheck completed work"*)
  test -s a && test -s b
  echo "recheck $3" >> "$TRACE"
  if [ "$MODE" = late-change ]; then echo "decision applied" > a; fi ;;
 *"Implement only task 1: fix slug spacing"*)
   sed 's/| tr /| tr -s /' bin/slug > updated
   cat updated > bin/slug
   rm updated ;;
 *"Implement only task 1:"*) echo "worker1 $agent" >> "$TRACE"; echo a > a ;;
 *"Implement only task 2:"*)
  echo "worker2 $agent" >> "$TRACE"
  if [ "$MODE" = design ] || [ "$MODE" = askdesign ] || [ "$MODE" = visual-fix ];then
   test -s a
   printf '%s' "$prompt" | grep -q 'figma.com/design/fixture/UI'
  fi
  if [ "${MODE:-}" = "worker-error" ]; then printf '%s\n' '{"status":"BLOCKED","detail":"fixture unavailable"}' > "$out"; exit 0; fi
  if [ "$MODE" = comments ]; then
    mkdir bin
    printf '%s\n' '#!/bin/sh' '# Print b' 'echo b' > bin/label
    chmod +x bin/label
  fi
  if [ "${MODE:-}" = "conflict" ]; then echo b > a; else echo b > b; fi ;;
 *"Implement only task "[3-9]":"*)
  task_id=$(printf '%s' "$prompt" | sed -n 's/.*Implement only task \([3-9]\):.*/\1/p')
  echo task > "module-$task_id" ;;
 *"Resolve ONLY"*) echo both > a ;;
 *"Correct the following"*)
  echo fix >> "$TRACE"
  if [ "$MODE" = comments ]; then
    printf '%s\n' '#!/bin/sh' 'echo b' > bin/label
  else
    echo corrected > fixed
  fi ;;
 *"Independently review"*)
  echo "review $agent" >> "$TRACE"
  if [ "$MODE" != missing-comments ]; then
    reply='{"status":"PASS","detail":"fixture evidence","comments":{"keep":[],"fix":[]}}'
  fi
  if [ -x bin/slug ]; then test "$(./bin/slug 'a  b')" = a-b; else test -s a; fi
  if [ "${MODE:-}" != conflict ]; then test -s b; fi
  case "${MODE:-}" in
   broken) reply='{"status":"FAIL","detail":"defect"}' ;;
   fix) if [ ! -s fixed ];then reply='{"status":"FAIL","detail":"defect"}';fi ;;
   blocked) reply='{"status":"BLOCKED","detail":"permissions"}' ;;
   dirty) echo edit > a ;;
   skip) reply='{"status":"SKIPPED","detail":"not exercised"}' ;;
   error) reply='{"status":"ERROR","detail":"tool failed"}' ;;
   corrupt) reply='{"status":"PASS"}' ;;
   comments)
     test "$(bin/label)" = b
     fix='[]'
     if grep -q '^# Print b' bin/label; then fix='[{"path":"bin/label","line":2,"reason":"remove narration"}]'; fi
     reply='{"status":"PASS","detail":"label prints b","comments":{"keep":[{"path":"bin/label","line":1,"reason":"shebang selects sh"}],"fix":'$fix'}}' ;;
  esac ;;
 *"Actually walk this flow:"*)
  if [ "$MODE" = design ] || [ "$MODE" = askdesign ] || [ "$MODE" = visual-fix ] || [ "${MODE#late}" != "$MODE" ];then
   dest=$(printf '%s' "$prompt" | sed -n 's/^Inspect git diff .*Evidence directory: //p')
   cp "$TRACE.png" "$dest/ui.png"
  fi ;;
 *"Inspect git diff"*)
   echo tests >> "$TRACE"
   dest=$(sed -n 's/^Inspect git diff .*Evidence directory: //p' "$task")
   case "$MODE" in
    no-log) : ;;
    empty-log) : > "$dest/results.log" ;;
    linked-log) ln -s "$TRACE" "$dest/results.log" ;;
    outputs-*)
      scratch=$(sed -n 's/^Disposable build directory: //p' "$task")
      test -d "$scratch" && test -d "$dest"
      for output in "$scratch/dist" "$dest/web" "$dest/export" "$dest/ios"; do
        mkdir "$output"
        echo bulky > "$output/app"
      done
      echo diagnostic > "$dest/results.log"
      if [ "$MODE" = outputs-fail ];then reply='{"status":"FAIL","detail":"failure with log"}';fi ;;
    *) git status --short --branch > "$dest/results.log" ;;
   esac ;;
 *) exit 29 ;;
esac
fi
printf '%s\n' "$reply" > "$out"
if [ "${MODE:-}" = stalled-late ]; then echo agent_prompt_stalled >&2; exit 1; fi
