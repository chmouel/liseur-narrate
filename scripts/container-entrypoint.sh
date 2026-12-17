#!/bin/sh
set -eu

if [ "${1:-}" = "serve" ] && ! printf '%s\n' "$*" | grep -q -- "--bind"; then
    set -- "$@" --bind 0.0.0.0
fi

exec liseur-transcribe "$@"
