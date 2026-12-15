#!/bin/sh
set -eu
if [ "$1 $2" = "repo view" ]; then
  test "$3" = "$(git remote get-url --push origin)"
fi
if [ "${MODE#project}" != "$MODE" ]; then
  name=$(basename "$PWD" | tr ' ' '-')
  case "$1 $2" in
    "auth status") exit 0 ;;
    "repo view") echo "example/$name" ;;
    "pr list") if test -f "$TRACE.$name.pr"; then cat "$TRACE.$name.pr"; fi ;;
    "pr create")
      test "$4" = "example/$name"
      if [ "$MODE" = project-partial ] && [ "$name" = two-words ]; then exit 52; fi
      echo "created $name" >> "$TRACE"
      echo "https://github.com/example/$name/pull/1" | tee "$TRACE.$name.pr" ;;
    *) exit 31 ;;
  esac
  exit 0
fi
case "$1 $2" in
 "auth status") exit 0 ;;
 "repo view") echo example/repo ;;
 "pr list") if test -e "$TRACE.pr"; then cat "$TRACE.pr"; fi ;;
 "pr create") echo created >> "$TRACE"; echo https://github.com/example/repo/pull/1 | tee "$TRACE.pr" ;;
 *) exit 31 ;;
esac
