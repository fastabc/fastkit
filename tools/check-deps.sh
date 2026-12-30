#!/bin/sh
# Distinguish the stdlib-only root from opt-in OS syscall and storage adapters.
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

# The pinned check must exercise the published package closure as well
# as the manifest. Keep the source binding confined to a temporary modfile.
driver_deps() {
    driver="$1"
    case "${FASTKIT_ROOT_MODE:-source}" in
        pinned) set -- ;;
        source)
            scratch="$(mktemp -d "${TMPDIR:-/tmp}/fastkit-deps.XXXXXXXX")" || return 1
            trap 'rm -rf "$scratch"' EXIT
            cp "$repo/$driver/go.mod" "$repo/$driver/go.sum" "$scratch/" || return 1
            set -- "-modfile=$scratch/go.mod"
            "$GO" -C "$repo/$driver" mod edit "$@" "-replace=github.com/fastabc/fastkit=$repo" || return 1
            ;;
        *) echo 'FASTKIT_ROOT_MODE must be source or pinned' >&2; return 2 ;;
    esac
    "$GO" -C "$repo/$driver" list -mod=readonly "$@" -deps -test -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./...
}

check_geo() {
    if grep -Eq '^[[:space:]]*replace([[:space:]]|\()' "$repo/geo/go.mod"; then
        printf 'geo/go.mod must not contain replace directives\n' >&2
        exit 1
    fi
    if grep -Eq 'modernc[.]org/sqlite|go[.]etcd[.]io/bbolt|go[.]etcd[.]io/etcd|google[.]golang[.]org/grpc|github[.]com/fastabc/fast(mesh|cert|iam|gate)' "$repo/geo/go.mod"; then
        printf 'geo/go.mod contains forbidden dependency\n' >&2
        exit 1
    fi
    deps="$(driver_deps geo)"
    printf '%s\n' "$deps" | awk '
NF &&
$0 !~ /^github[.]com\/fastabc\/fastkit(\/|[.]test$|$)/ &&
$0 !~ /^github[.]com\/gaissmai\/bart(\/|$)/ { print; bad=1 }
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
    deps="$(driver_deps objstore/bbolt)"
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
    deps="$(driver_deps objstore/etcd)"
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

check_otel() {
    if grep -Eq '^[[:space:]]*replace([[:space:]]|\()' "$repo/observe/otel/go.mod"; then
        printf 'observe/otel/go.mod must not contain replace directives\n' >&2
        exit 1
    fi
    if grep -Eq 'modernc[.]org/sqlite|go[.]etcd[.]io/(bbolt|etcd)|github[.]com/(prometheus|fastabc/fast(mesh|cert|iam|gate)|fastabc/fastkit/(automem/sysprobe|geo|objstore/(bbolt|etcd)))' "$repo/observe/otel/go.mod"; then
        printf 'observe/otel/go.mod contains forbidden dependency\n' >&2
        exit 1
    fi
    if grep -Eq 'go[.]opentelemetry[.]io/otel/exporters/otlp/(otlpmetric/otlpmetricgrpc|otlptrace/otlptracegrpc|otlplog/)' "$repo/observe/otel/go.mod"; then
        printf 'observe/otel uses OTLP/HTTP metrics and traces only\n' >&2
        exit 1
    fi
    deps="$(driver_deps observe/otel)"
    # OTLP/HTTP exporters use the upstream SDK, generated OTLP messages,
    # and their protocol/transport helpers even without OTLP/gRPC export.
    printf '%s\n' "$deps" | awk '
NF &&
$0 !~ /^github[.]com\/fastabc\/fastkit(\/|[.]test$|$)/ &&
$0 !~ /^go[.]opentelemetry[.]io\/(otel|auto\/sdk|proto\/(otlp|slim\/otlp))(\/|$)/ &&
$0 !~ /^google[.]golang[.]org\/(grpc|protobuf|genproto)(\/|$)/ &&
$0 !~ /^github[.]com\/(go-logr\/(logr|stdr)|cespare\/xxhash|cenkalti\/backoff|google\/uuid|grpc-ecosystem\/grpc-gateway)(\/|$)/ &&
$0 !~ /^golang[.]org\/x\/(net|sys|text)(\/|$)/ { print; bad=1 }
END { exit bad }'
}

# The root always runs. Only a known lower Go version can skip an optional
# module; malformed manifests, unavailable tools and graph failures are errors.
case "${1:-root}" in
    sysprobe) module=automem/sysprobe ;;
    geo) module=geo ;;
    bbolt|etcd) module=objstore/$1 ;;
    otel) module=observe/otel ;;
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
    geo)
        check_geo
        ;;
    bbolt)
        check_bbolt
        ;;
    etcd)
        check_etcd
        ;;
    otel)
        check_otel
        ;;
    *) echo 'usage: check-deps.sh root|sysprobe|geo|bbolt|etcd|otel' >&2; exit 2 ;;
esac
