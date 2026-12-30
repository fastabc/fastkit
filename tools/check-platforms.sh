#!/bin/sh
# Compile the complete production AND test package sets for each target.
# Do not try to execute binaries built for another OS/architecture.
set -eu
GO="${GO:-go}"
cd "$(dirname "$0")/.."
repo="$(pwd)"
export GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=0
supported="$("$GO" tool dist list)"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/fastkit-platforms.XXXXXXXX")"
trap 'rm -rf "$scratch"' EXIT
trap 'exit 130' INT TERM
[ "$#" -gt 0 ] || set -- linux/amd64 linux/arm64 darwin/arm64 windows/amd64 windows/arm64
# Keep published submodule dependency pins unchanged. Compile optional
# adapters against the candidate root using only ephemeral alternate modfiles.
# Load from the root: a toolchain below an optional module's floor must
# never enter that module (even for "go mod edit").
. "$repo/tools/go-floor.sh"
active_go="$("$GO" env GOVERSION)"
subs="."
for sub in automem/sysprobe geo objstore/bbolt objstore/etcd observe/otel; do
    [ -f "$repo/$sub/go.mod" ] || { printf 'missing module: %s\n' "$sub" >&2; exit 1; }
    optional_go_supported "$sub" "$active_go" || continue
    mkdir -p "$scratch/$sub"
    modfile="$scratch/$sub/go.mod"
    cp "$repo/$sub/go.mod" "$modfile"
    cp "$repo/$sub/go.sum" "${modfile%.mod}.sum"
    "$GO" -C "$repo/$sub" mod edit -modfile="$modfile" "-replace=github.com/fastabc/fastkit=$repo"
    subs="$subs $sub"
done

for target do
    goos="${target%/*}"
    goarch="${target#*/}"
    if ! printf '%s\n' "$supported" | grep -Fxq "$target"; then
        printf 'unsupported target: %s\n' "$target" >&2
        exit 2
    fi
    export GOOS="$goos" GOARCH="$goarch"
    for sub in $subs; do
        printf '\n==> compile-only %s %s\n' "$target" "$sub"
        out="$(mktemp -d "$scratch/target.XXXXXXXX")"
        # The outer for loop has already captured its target list.
        set -- -mod=readonly
        if [ "$sub" != . ]; then
            set -- "$@" "-modfile=$scratch/$sub/go.mod"
        fi
        "$GO" -C "$repo/$sub" build "$@" ./...
        "$GO" -C "$repo/$sub" test "$@" -c -o "$out/" ./...
        rm -rf "$out"
    done
done
