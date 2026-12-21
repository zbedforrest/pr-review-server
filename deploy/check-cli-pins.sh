#!/bin/sh
# Compares the agent CLI versions pinned in the Dockerfile with the latest
# npm releases. Prints one line per CLI and exits 1 when any pin is behind.
set -eu
dockerfile="${1:-Dockerfile}"
behind=0
check() {
  arg="$1"; package="$2"
  pinned=$(sed -n "s/^ARG ${arg}=//p" "$dockerfile" | head -1)
  [ -n "$pinned" ] || { echo "$arg: no pin found in $dockerfile" >&2; exit 2; }
  latest=$(curl -fsS "https://registry.npmjs.org/${package}/latest" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
  [ -n "$latest" ] || { echo "$package: could not read the latest version" >&2; exit 2; }
  if [ "$pinned" = "$latest" ]; then
    echo "$package pinned $pinned latest $latest ok"
  else
    echo "$package pinned $pinned latest $latest BEHIND"
    behind=1
  fi
}
check CLAUDE_CODE_VERSION "@anthropic-ai/claude-code"
check CODEX_VERSION "@openai/codex"
exit "$behind"
