#!/bin/sh
# Build and exercise Kapell without touching installed binaries or user state.
set -eu
cd "$(dirname "$0")/.."
output=${1:-bin/verification/tui-$(date +%Y%m%d-%H%M%S)}
python=${PYTHON:-python3}
mkdir -p "$output"
output=$(cd "$output" && pwd)
binary="$output/kapell-test"

go test -p 2 ./cmd/orchestrator ./internal/workflow
go build -o "$binary" ./cmd/orchestrator
"$python" scripts/tui_pty_smoke.py "$binary" "$output/composer.ansi"
"$python" scripts/tui_ux_smoke.py "$binary" "$output"
"$python" scripts/tui_approval_smoke.py "$binary" "$output/approval"
"$python" scripts/tui_activity_smoke.py "$binary" "$output/activity.ansi" --duration 32
printf 'TUI verification artifacts: %s\n' "$output"
