#!/bin/sh
set -eu
case "$1 $2" in
 "auth status") exit 0 ;;
 "repo view") echo example/repo ;;
 "pr list") if test -e "$TRACE.pr"; then cat "$TRACE.pr"; fi ;;
 "pr create") echo created >> "$TRACE"; echo https://github.com/example/repo/pull/1 | tee "$TRACE.pr" ;;
 *) exit 31 ;;
esac
