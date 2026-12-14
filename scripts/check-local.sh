#!/bin/sh
# Run from a normal macOS terminal with the user's Codex configuration and protections.
set -eu
umask 077
cd "$(dirname "$0")/.."
make build >&2

if [ "${1-}" = "--live" ]; then
    shift
    exec bin/orchestrator doctor --session-check "$@"
fi
exec bin/orchestrator doctor "$@"
