#!/bin/sh
set -eu

MODEL_DIR="${LISEUR_MODEL_DIR:-${XDG_CACHE_HOME:-/data/cache}/liseur-transcribe/models/mms-fa}"

if [ "${LISEUR_SETUP_MODEL:-1}" = "1" ] && [ ! -f "$MODEL_DIR/model.onnx" ]; then
    LISEUR_MODEL_DIR="$MODEL_DIR" liseur-transcribe-setup model
fi

if [ "${1:-}" = "serve" ] && ! printf '%s\n' "$*" | grep -q -- "--bind"; then
    set -- "$@" --bind 0.0.0.0
fi

exec liseur-transcribe "$@"
