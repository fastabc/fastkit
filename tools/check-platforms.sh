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
# Keep the published probe dependency pin unchanged. Compile the optional
# adapter against the candidate root using only an ephemeral alternate modfile.
probeMod="$scratch/sysprobe.mod"
cp "$repo/automem/sysprobe/go.mod" "$probeMod"
cp "$repo/automem/sysprobe/go.sum" "$scratch/sysprobe.sum"
"$GO" -C "$repo/automem/sysprobe" mod edit -modfile="$probeMod" "-replace=github.com/fastabc/fastkit=$repo"
for target do
    goos="${target%/*}"
    goarch="${target#*/}"
    if ! printf '%s\n' "$supported" | grep -Fxq "$target"; then
        printf 'unsupported target: %s\n' "$target" >&2
        exit 2
    fi
    export GOOS="$goos" GOARCH="$goarch"
    for sub in . automem/sysprobe; do
        printf '\n==> compile-only %s %s\n' "$target" "$sub"
        out="$(mktemp -d "$scratch/target.XXXXXXXX")"
        if [ "$sub" = automem/sysprobe ]; then
            "$GO" -C "$repo/$sub" build -mod=readonly -modfile="$probeMod" ./...
            "$GO" -C "$repo/$sub" test -mod=readonly -modfile="$probeMod" -c -o "$out/" ./...
        else
            "$GO" -C "$repo/$sub" build -mod=readonly ./...
            "$GO" -C "$repo/$sub" test -mod=readonly -c -o "$out/" ./...
        fi
        rm -rf "$out"
    done
done
