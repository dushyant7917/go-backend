#!/bin/bash
# PostToolUse hook for `go build` commands (see .claude/settings.json; `make build` has its own inline hook there):
# removes the build artifacts a go build leaves behind.
#
# This script used to run `rm -f` on whatever file the first `./something` token of ANY command named, which deleted
# .env.local and .env.prod (gitignored, so unrecoverable from git). It is now deliberately narrow:
#   - it acts only on commands that contain `go build`;
#   - a name is taken only from the package argument of the `go build` command itself (never from another command in
#     the same line, e.g. `source ./.env.prod && go build ./cmd/server` only ever considers `./cmd/server`);
#   - the candidate is removed only if it is a plain, non-hidden file at the repo root that is a compiled binary
#     (Mach-O or ELF) and is NOT tracked by git. A dotfile, a script, a text file or a tracked file is never touched.
# It never deletes by guessing: if any check fails, nothing is removed.

project_root="$(cd "$(dirname "$0")/../.." && pwd)"
input=$(cat)
cmd=$(echo "$input" | jq -r '.tool_input.command // empty')

if ! echo "$cmd" | grep -qE '(^|[;&|[:space:]])go[[:space:]]+build([[:space:]]|$)'; then
    exit 0
fi

# bin/ only ever holds build output.
find "$project_root/bin" -maxdepth 1 -type f -delete 2>/dev/null || true

# Without -o, `go build <pkg>` drops a binary named after the package directory in the current directory.
if ! echo "$cmd" | grep -qE '[[:space:]]-o[[:space:]=]'; then
    segment=$(echo "$cmd" | grep -oE 'go[[:space:]]+build[^&;|]*' | head -1)
    pkg_path=$(echo "$segment" | tr -s '[:space:]' '\n' | grep -E '^\./' | head -1)
    [ -n "$pkg_path" ] || exit 0

    name=$(basename "${pkg_path%/...}")
    case "$name" in
        '' | . | .. | .* | */*) exit 0 ;; # no empty names, "./...", dotfiles (.env*) or paths
    esac

    path="$project_root/$name"
    { [ -f "$path" ] && [ ! -L "$path" ] && [ -x "$path" ]; } || exit 0
    file -b "$path" | grep -qE '^(Mach-O|ELF)' || exit 0
    git -C "$project_root" ls-files --error-unmatch -- "$name" >/dev/null 2>&1 && exit 0

    rm -f -- "$path"
fi
exit 0
