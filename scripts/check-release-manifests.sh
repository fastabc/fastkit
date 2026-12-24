#!/bin/sh
# Check tracked module manifests as they would appear in source archives.
set -eu
GO="${GO:-go}"
cd "$(dirname "$0")/.."
export GOWORK=off
for mod in . automem/sysprobe; do
    manifest="$("$GO" -C "$mod" mod edit -json)"
    printf '%s\n' "$manifest" | python3 -c '
import json, re, sys
m=json.load(sys.stdin)
module=m["Module"]["Path"]
root="github.com/fastabc/fastkit"
expected=set() if module==root else {root,"golang.org/x/sys"} if module==root+"/automem/sysprobe" else None
if expected is None or m.get("Go")!="1.25.0" or m.get("Toolchain") or m.get("Replace") or m.get("Exclude"):
    raise SystemExit("source release manifest has unexpected module, Go baseline or overrides: "+module)
req=m.get("Require") or []
if {r["Path"] for r in req}!=expected or len(req)!=len(expected):
    raise SystemExit("unexpected manifest requirements: "+module)
for r in req:
    version=r["Version"]
    if not re.fullmatch(r"v\d+\.\d+\.\d+(?:[-+][A-Za-z0-9.+-]+)?", version) or version=="v0.0.0" or "-testrelease" in version:
        raise SystemExit("placeholder/test version in source manifest: "+r["Path"])
print("release manifest verified: "+module)'
done
