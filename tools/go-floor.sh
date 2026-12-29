# POSIX shell helper, sourced in the repository root. Compare the go.mod
# release floor numerically, including patch level (1.26.10 > 1.26.9).
# Return 1 only for a known lower toolchain. Invalid input aborts the gate.
optional_go_supported() {
    floor=$(awk '{sub("//.*", "")} $1 == "go" {if (NF != 2 || seen++) exit 2; print $2}' "$1/go.mod") || exit 2
    if awk -v active="$2" -v floor="$floor" 'BEGIN {
        if (floor !~ /^[0-9]+[.][0-9]+([.][0-9]+)?$/ ||
            active !~ /^go[0-9]+[.][0-9]+([.][0-9]+|(beta|rc)[0-9]+)?$/) exit 2
        sub(/^go/, "", active)
        pre = sub(/(beta|rc)[0-9]+$/, "", active)
        split(active, a, "[.]"); split(floor, f, "[.]")
        for (i = 1; i <= 3; i++) {
            if (a[i]+0 < f[i]+0) exit 1
            if (a[i]+0 > f[i]+0) exit 0
        }
        exit (pre && floor ~ /^[0-9]+[.][0-9]+[.]/) ? 1 : 0
    }'; then
        return 0
    else
        floor_status=$?
    fi
    if [ "$floor_status" -ne 1 ]; then
        printf 'invalid Go floor/toolchain for %s: %s / %s\n' "$1" "$floor" "$2" >&2
        exit 2
    fi
    printf 'skipping %s (requires go %s, active %s)\n' "$1" "$floor" "$2"
    return 1
}
