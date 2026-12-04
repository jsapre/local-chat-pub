#!/usr/bin/env bash
# PostToolUse hook: gofmt any .go file Claude just edited or wrote.
# Never blocks Claude: always exits 0.

command -v jq >/dev/null 2>&1 || exit 0
command -v gofmt >/dev/null 2>&1 || exit 0

file=$(jq -r '.tool_input.file_path // empty' 2>/dev/null)

case "$file" in
  *.go)
    case "$file" in
      */gen/*|*.pb.go|*.connect.go) exit 0 ;;  # generated code
    esac
    [ -f "$file" ] && gofmt -w "$file" >/dev/null 2>&1
    ;;
esac

exit 0
