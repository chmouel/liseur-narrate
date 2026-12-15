#!/bin/sh
# The server refuses wildcard addresses, so publish on the container's own
# private address and let -p forward to it.
set -eu
if [ "${1:-}" = "serve" ] && ! printf '%s\n' "$*" | grep -q -- "--bind"; then
    ip=$(python3 -c 'import socket; print(socket.gethostbyname(socket.gethostname()))')
    set -- "$@" --bind "$ip"
fi
exec liseur-transcribe "$@"
