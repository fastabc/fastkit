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
probeMod="$scratch/sysprobe.mod"
cp "$repo/automem/sysprobe/go.mod" "$probeMod"
cp "$repo/automem/sysprobe/go.sum" "$scratch/sysprobe.sum"
"$GO" -C "$repo/automem/sysprobe" mod edit -modfile="$probeMod" "-replace=github.com/fastabc/fastkit=$repo"

subs=". automem/sysprobe"
bboltMod=""
etcdMod=""
goversion="$("$GO" env GOVERSION 2>/dev/null || true)"
gominor=0
case "$goversion" in
    go1.*)
        rest="${goversion#go1.}"
        gominor="$(printf '%s\n' "${rest%%.*}" | sed 's/[^0-9].*$//')"
        ;;
esac
if [ -f "$repo/objstore/bbolt/go.mod" ]; then
    if [ "$gominor" -eq 0 ] || [ "$gominor" -ge 26 ]; then
        bboltMod="$scratch/bbolt.mod"
        cp "$repo/objstore/bbolt/go.mod" "$bboltMod"
        cp "$repo/objstore/bbolt/go.sum" "$scratch/bbolt.sum"
        "$GO" -C "$repo/objstore/bbolt" mod edit -modfile="$bboltMod" "-replace=github.com/fastabc/fastkit=$repo"
        subs="$subs objstore/bbolt"
    else
        printf 'check-platforms: skipping objstore/bbolt (requires go 1.26.0, active %s)\n' "$goversion"
    fi
fi
if [ -f "$repo/objstore/etcd/go.mod" ]; then
    if [ "$gominor" -eq 0 ] || [ "$gominor" -ge 26 ]; then
        etcdMod="$scratch/etcd.mod"
        cp "$repo/objstore/etcd/go.mod" "$etcdMod"
        cp "$repo/objstore/etcd/go.sum" "$scratch/etcd.sum"
        "$GO" -C "$repo/objstore/etcd" mod edit -modfile="$etcdMod" "-replace=github.com/fastabc/fastkit=$repo"
        subs="$subs objstore/etcd"
    else
        printf 'check-platforms: skipping objstore/etcd (requires go 1.26.0, active %s)\n' "$goversion"
    fi
fi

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
        if [ "$sub" = automem/sysprobe ]; then
            "$GO" -C "$repo/$sub" build -mod=readonly -modfile="$probeMod" ./...
            "$GO" -C "$repo/$sub" test -mod=readonly -modfile="$probeMod" -c -o "$out/" ./...
        elif [ "$sub" = objstore/bbolt ]; then
            "$GO" -C "$repo/$sub" build -mod=readonly -modfile="$bboltMod" ./...
            "$GO" -C "$repo/$sub" test -mod=readonly -modfile="$bboltMod" -c -o "$out/" ./...
        elif [ "$sub" = objstore/etcd ]; then
            "$GO" -C "$repo/$sub" build -mod=readonly -modfile="$etcdMod" ./...
            "$GO" -C "$repo/$sub" test -mod=readonly -modfile="$etcdMod" -c -o "$out/" ./...
        else
            "$GO" -C "$repo/$sub" build -mod=readonly ./...
            "$GO" -C "$repo/$sub" test -mod=readonly -c -o "$out/" ./...
        fi
        rm -rf "$out"
    done
done
