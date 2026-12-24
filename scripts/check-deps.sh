#!/bin/sh
# Distinguish the stdlib-only root from the opt-in OS syscall adapter.
set -eu
GO="${GO:-go}"
cd "$(dirname "$0")/.."
export GOWORK=off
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
case "${1:-root}" in
    root)
        check_graph 'github.com/fastabc/fastkit' root
        ;;
    sysprobe)
        cd automem/sysprobe
        check_graph "$(printf '%s\n' github.com/fastabc/fastkit github.com/fastabc/fastkit/automem/sysprobe golang.org/x/sys)" sysprobe
        ;;
    *) echo 'usage: check-deps.sh root|sysprobe' >&2; exit 2 ;;
esac
