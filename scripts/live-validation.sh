#!/bin/sh
set -eu
umask 077

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)
if [ "$(uname -s)" != Darwin ] || [ -n "${CODEX_SANDBOX:-}" ] || [ "${CODEX_SANDBOX_NETWORK_DISABLED:-0}" = 1 ]; then
    printf '%s\n' 'Run R13 from a regular macOS terminal outside the Codex sandbox.' >&2
    exit 1
fi
for dependency in git go codex mktemp; do
    command -v "$dependency" >/dev/null || { printf 'Missing dependency: %s\n' "$dependency" >&2; exit 1; }
done
cd "$root"
source_git=unavailable
if [ "$(git rev-parse --show-toplevel 2>/dev/null || true)" = "$root" ] &&
    git rev-parse --verify HEAD >/dev/null 2>&1; then
    source_git=available
fi

resume=no
repeat_review=no
reports=
if [ "${1:-}" = --resume ] && [ "$#" -ge 2 ]; then
    reports=$(CDPATH= cd -- "$2" && pwd -P)
    resume=yes
    shift 2
    if [ "${1:-}" = --repeat-review ]; then
        repeat_review=yes
        shift
    fi
fi
if [ "$#" -ne 0 ]; then
    printf '%s\n' 'Usage: scripts/live-validation.sh [--resume REPORT_DIR [--repeat-review]]' >&2
    exit 2
fi
if [ "$resume" = yes ]; then
    KAPELL_R13_DESCRIBE=yes KAPELL_R13_RESUME=yes KAPELL_R13_REPORT_DIR="$reports" \
    KAPELL_R13_REPEAT_REVIEW="$repeat_review" \
        go test -tags livebench ./internal/workflow -run '^TestR13Live$' -count=1 -v
else
cat <<'PLAN'
R13 live validation · economy · low effort · ChatGPT subscription
S1  1 call    SIWC text smoke with gpt-6-luna
S2  3 calls   SIWC plan → Codex app-server edit → local tests → SIWC review
    +2 calls  one conditional repair and re-review, if needed
S3  1 call    SIWC continuation with gpt-6-luna on the same Kapell task
S4  1 call    direct Codex app-server, same model and effort as the S2 edit
Plan: 6 calls, at most 8 Kapell/provider turns, zero workflow retries.
A Codex turn may include multiple backend model requests. The turn
ceiling does not guarantee a ceiling on subscription consumption.
PLAN
fi
printf 'Source Git: %s. All edits use an isolated Git fixture in the report directory.\n' "$source_git"
if [ ! -t 0 ]; then
    printf '%s\n' 'An interactive terminal is required for confirmation.' >&2
    exit 1
fi
printf 'Type yes to authorize this run: '
if ! IFS= read -r answer || [ "$answer" != yes ]; then
    printf '%s\n' 'Cancelled. Zero model calls.'
    exit 1
fi

if [ "$resume" = no ]; then
    reports=$(mktemp -d "${TMPDIR:-/tmp}/kapell-r13-report.XXXXXXXX")
fi
printf 'Report directory: %s\n' "$reports"
KAPELL_R13_CONFIRM=yes KAPELL_R13_DESCRIBE=no \
KAPELL_R13_RESUME="$resume" KAPELL_R13_REPEAT_REVIEW="$repeat_review" \
KAPELL_R13_REPORT_DIR="$reports" \
KAPELL_R13_AUTH_DIR="${KAPELL_STATE_DIR:-$HOME/Library/Application Support/kapell}" \
KAPELL_R13_SOURCE_GIT="$source_git" \
    go test -tags livebench ./internal/workflow -run '^TestR13Live$' -count=1 -timeout 24m -v
