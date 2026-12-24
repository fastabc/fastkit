#!/usr/bin/env bash
# No tags or remote access. A fresh consumer resolves the checkout's synthetic
# Go module archives through a strictly local file proxy; no replacements.
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
GO="${GO:-go}"
export GOWORK=off GOTOOLCHAIN=local
original_cache="$("$GO" env GOMODCACHE)"
scratch="$(mktemp -d "${TMPDIR:-/tmp}/fastkit-release-dryrun.XXXXXXXX")"
cleanup() { chmod -R u+w "$scratch"; rm -rf "$scratch"; }
trap cleanup EXIT
trap 'exit 130' INT TERM
version="$(python3 "$repo/scripts/assemble-consumer-proxy.py" "$repo" "$scratch/proxy" "$original_cache")"
export GOPROXY="$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).resolve().as_uri())' "$scratch/proxy")"
export GONOPROXY=none GOPRIVATE=""
# Only the two synthetic modules cannot appear in a remote checksum DB.
# x/sys is verified against the repo's existing pinned checksum.
export GONOSUMDB=github.com/fastabc/fastkit,github.com/fastabc/fastkit/automem/sysprobe
export GOMODCACHE="$scratch/modcache"
unset GOFLAGS
for consumer in root sysprobe; do
    mkdir "$scratch/$consumer"
    cd "$scratch/$consumer"
    cp "$repo/scripts/testdata/${consumer}_test.go" ./consumer_test.go
    "$GO" mod init "example.test/fastkit-$consumer"
    "$GO" mod edit -go=1.25.0
    module=github.com/fastabc/fastkit
    if [[ "$consumer" == sysprobe ]]; then
        module="$module/automem/sysprobe"
        # Seed trusted x/sys checksums only. The synthetic module hashes are
        # calculated independently from the local proxy in this new cache.
        xversion="$(awk '$1=="golang.org/x/sys" {print $2}' "$repo/automem/sysprobe/go.mod")"
        awk -v version="$xversion" '
            $1=="golang.org/x/sys" && $2==version { print; zip++ }
            $1=="golang.org/x/sys" && $2==version "/go.mod" { print; mod++ }
            END { if (zip != 1 || mod != 1) exit 1 }
        ' "$repo/automem/sysprobe/go.sum" > go.sum || { echo "missing exact pinned x/sys checksums" >&2; exit 1; }
    fi
    "$GO" mod edit "-require=$module@$version"
    "$GO" mod tidy
    "$GO" mod verify
    "$GO" test -mod=readonly -race -count=1 .
    modules="$("$GO" list -mod=readonly -m -f '{{.Path}}' all)"
    expected="$(printf '%s\n' "example.test/fastkit-$consumer" github.com/fastabc/fastkit)"
    if [[ "$consumer" == sysprobe ]]; then
        expected="$(printf '%s\n' "$expected" github.com/fastabc/fastkit/automem/sysprobe golang.org/x/sys)"
    fi
    if [[ "$modules" != "$expected" ]]; then
        printf 'unexpected independent consumer graph:\n%s\n' "$modules" >&2
        exit 1
    fi
    "$GO" list -mod=readonly -m all
    if grep -Eq '^[[:space:]]*(replace|exclude)[[:space:]]' go.mod; then
        echo "unexpected consumer dependency overrides" >&2
        exit 1
    fi
    echo "independent $consumer consumer verified ($version)"
done
