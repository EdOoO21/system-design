#!/bin/sh
set -eu

run=${RUN_ID:?Set a unique RUN_ID}
case "$run" in
    *[!a-zA-Z0-9_-]*) echo 'RUN_ID must use letters, digits, underscores or hyphens' >&2; exit 1 ;;
esac
if [ "${#run}" -gt 64 ]; then
    echo 'RUN_ID must be at most 64 characters' >&2
    exit 1
fi
summary="/results/$run.json"
k6 run --summary-export="$summary" /scripts/rental.js
load-audit "$run" "$summary"
