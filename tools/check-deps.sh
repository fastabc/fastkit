#!/bin/sh
# Distinguish the stdlib-only root from opt-in OS syscall and etcd adapters.
set -eu
GO="${GO:-go}"
cd "$(dirname "$0")/.."
repo="$(pwd)"
export GOWORK=off GOTOOLCHAIN=local

. "$repo/tools/go-floor.sh"

check_graph() {
    expected="$1"
    mods="$("$GO" list -mod=readonly -m -f '{{.Path}}' all)"
    actual="$(printf '%s\n' "$mods" | LC_ALL=C sort)"
    if [ "$actual" != "$expected" ]; then
        printf 'unexpected module graph:\n%s\n' "$mods" >&2
        exit 1
    fi
    # Exercise the complete production and test package closure. In root mode
    # only own packages/generated test binaries are allowed outside stdlib.
    deps="$("$GO" list -mod=readonly -deps -test -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./...)"
    printf '%s\n' "$deps" | awk -v mode="$2" '
NF && $0 !~ /^github[.]com\/fastabc\/fastkit(\/|[.]test$|$)/ && !(mode=="sysprobe" && $0 ~ /^golang[.]org\/x\/sys(\/|$)/) { print; bad=1 }
END { exit bad }'
}

check_bbolt() {
    if grep -Eq '^[[:space:]]*replace([[:space:]]|\()' "$repo/objstore/bbolt/go.mod"; then
        printf 'objstore/bbolt/go.mod must not contain replace directives\n' >&2
        exit 1
    fi
    if grep -Eq 'modernc[.]org/sqlite|go[.]etcd[.]io/etcd|google[.]golang[.]org/grpc|github[.]com/fastabc/fast(mesh|cert|iam|gate)' "$repo/objstore/bbolt/go.mod"; then
        printf 'objstore/bbolt/go.mod contains forbidden dependency\n' >&2
        exit 1
    fi
    scratch="$(mktemp -d "${TMPDIR:-/tmp}/fastkit-deps.XXXXXXXX")"
    trap 'rm -rf "$scratch"' EXIT
    bboltMod="$scratch/bbolt.mod"
    cp "$repo/objstore/bbolt/go.mod" "$bboltMod"
    cp "$repo/objstore/bbolt/go.sum" "$scratch/bbolt.sum"
    "$GO" -C "$repo/objstore/bbolt" mod edit -modfile="$bboltMod" "-replace=github.com/fastabc/fastkit=$repo"
    deps="$("$GO" -C "$repo/objstore/bbolt" list -mod=readonly -modfile="$bboltMod" -deps -test -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./...)"
    printf '%s\n' "$deps" | awk '
NF &&
$0 !~ /^github[.]com\/fastabc\/fastkit(\/|[.]test$|$)/ &&
$0 !~ /^go[.]etcd[.]io\/bbolt(\/|$)/ &&
$0 !~ /^golang[.]org\/x\/sys(\/|$)/ { print; bad=1 }
END { exit bad }'
}

check_etcd() {
    if grep -Eq '^[[:space:]]*replace([[:space:]]|\()' "$repo/objstore/etcd/go.mod"; then
        printf 'objstore/etcd/go.mod must not contain replace directives\n' >&2
        exit 1
    fi
    if grep -Eq 'modernc[.]org/sqlite|go[.]etcd[.]io/bbolt|github[.]com/fastabc/fast(mesh|cert|iam|gate)' "$repo/objstore/etcd/go.mod"; then
        printf 'objstore/etcd/go.mod contains forbidden dependency\n' >&2
        exit 1
    fi
    scratch="$(mktemp -d "${TMPDIR:-/tmp}/fastkit-deps.XXXXXXXX")"
    trap 'rm -rf "$scratch"' EXIT
    etcdMod="$scratch/etcd.mod"
    cp "$repo/objstore/etcd/go.mod" "$etcdMod"
    cp "$repo/objstore/etcd/go.sum" "$scratch/etcd.sum"
    "$GO" -C "$repo/objstore/etcd" mod edit -modfile="$etcdMod" "-replace=github.com/fastabc/fastkit=$repo"
    deps="$("$GO" -C "$repo/objstore/etcd" list -mod=readonly -modfile="$etcdMod" -deps -test -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./...)"
    printf '%s\n' "$deps" | awk '
NF &&
$0 !~ /^github[.]com\/fastabc\/fastkit(\/|[.]test$|$)/ &&
$0 !~ /^go[.]etcd[.]io\/etcd(\/|$)/ &&
$0 !~ /^google[.]golang[.]org\/(grpc|protobuf|genproto)(\/|$)/ &&
$0 !~ /^github[.]com\/(golang\/protobuf|grpc-ecosystem\/grpc-gateway|coreos\/go-semver|coreos\/go-systemd)(\/|$)/ &&
$0 !~ /^go[.]uber[.]org\/(zap|multierr)(\/|$)/ &&
$0 !~ /^golang[.]org\/x\/(net|sys|text)(\/|$)/ { print; bad=1 }
END { exit bad }'
}

# The root always runs. Only a known lower Go version can skip an optional
# module; malformed manifests, unavailable tools and graph failures are errors.
case "${1:-root}" in
    sysprobe) module=automem/sysprobe ;;
    bbolt|etcd) module=objstore/$1 ;;
    *) module= ;;
esac
if [ -n "$module" ]; then
    active_go="$("$GO" env GOVERSION)"
    optional_go_supported "$module" "$active_go" || exit 0
fi

case "${1:-root}" in
    root)
        check_graph 'github.com/fastabc/fastkit' root
        ;;
    sysprobe)
        cd automem/sysprobe
        check_graph "$(printf '%s\n' github.com/fastabc/fastkit github.com/fastabc/fastkit/automem/sysprobe golang.org/x/sys)" sysprobe
        ;;
    bbolt)
        check_bbolt
        ;;
    etcd)
        check_etcd
        ;;
    *) echo 'usage: check-deps.sh root|sysprobe|bbolt|etcd' >&2; exit 2 ;;
esac
