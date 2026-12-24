"""Construct isolated Go module archives from the current candidate checkout.

No repository tags, go.mod edits, external downloads or publishing. The
synthetic root version is referenced by the temporary sysprobe manifest only.
The x/sys archive is seeded from the verified local Go download cache.
"""
import datetime
import hashlib
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import zipfile

repo = Path(sys.argv[1]).resolve()
proxy = Path(sys.argv[2]).resolve()
cache = Path(sys.argv[3]).resolve()
entries = subprocess.check_output(
    ["git", "-C", str(repo), "ls-files", "-z", "--cached", "--others", "--exclude-standard"]
).decode().split("\0")
paths = []
for name in sorted(set(entries)):
    if not name:
        continue
    path = repo / name
    # Tracked deletions belong to the candidate; never resurrect them.
    if not path.exists():
        continue
    if path.is_symlink() or not path.is_file():
        raise SystemExit(f"unexpected non-regular candidate source: {name}")
    paths.append((name, path.read_bytes()))

digest = hashlib.sha256()
for name, data in paths:
    digest.update(name.encode())
    digest.update(b"\0")
    digest.update(hashlib.sha256(data).digest())
version = "v0.2.0-testrelease.g" + digest.hexdigest()[:16]
commit_time = subprocess.check_output(
    ["git", "-C", str(repo), "show", "-s", "--format=%ct", "HEAD"], text=True
).strip()
when = datetime.datetime.fromtimestamp(int(commit_time), datetime.timezone.utc).isoformat().replace("+00:00", "Z")
module_paths = {"github.com/fastabc/fastkit": "", "github.com/fastabc/fastkit/automem/sysprobe": "automem/sysprobe/"}
for module, prefix in module_paths.items():
    dst = proxy / module / "@v"
    dst.mkdir(parents=True, exist_ok=True)
    items = {}
    for name, data in paths:
        if not name.startswith(prefix):
            continue
        rel = name[len(prefix):]
        if not rel or (not prefix and any(name.startswith(p) for p in module_paths.values() if p)):
            continue
        # Go module archives contain only paths inside this module. No VCS
        # metadata, tool cache, nested module, vendor or local ignored files.
        if any(part in (".git", "vendor") for part in Path(rel).parts):
            continue
        if prefix and rel == "go.mod":
            data, n = re.subn(
                rb"(github[.]com/fastabc/fastkit[\t ]+)v[^\s]+",
                lambda match: match.group(1) + version.encode(),
                data,
            )
            if n != 1:
                raise SystemExit("expected exactly one sysprobe root dependency")
        items[rel] = data
    # Go adds the repository license to nested module archives without one.
    if prefix and "LICENSE" not in items:
        for name, data in paths:
            if name == "LICENSE":
                items[name] = data
                break
    if "go.mod" not in items:
        raise SystemExit(f"missing go.mod in {module}")
    (dst / f"{version}.mod").write_bytes(items["go.mod"])
    (dst / f"{version}.info").write_text(json.dumps({"Version": version, "Time": when}))
    (dst / "list").write_text(version + "\n")
    with zipfile.ZipFile(dst / f"{version}.zip", "w", zipfile.ZIP_DEFLATED) as archive:
        for rel, data in sorted(items.items()):
            info = zipfile.ZipInfo(f"{module}@{version}/{rel}", date_time=(2000, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = 0o100644 << 16
            archive.writestr(info, data)

sysmod = (repo / "automem/sysprobe/go.mod").read_text()
m = re.search(r"golang[.]org/x/sys\s+(v[^\s]+)", sysmod)
if not m:
    raise SystemExit("missing pinned x/sys dependency")
xversion = m.group(1)
source = cache / "cache/download/golang.org/x/sys/@v"
out = proxy / "golang.org/x/sys/@v"
out.mkdir(parents=True, exist_ok=True)
for ext in ("mod", "info", "zip"):
    candidate = source / (xversion + "." + ext)
    if not candidate.is_file():
        raise SystemExit(f"local dependency cache incomplete: {candidate.name}")
    shutil.copyfile(candidate, out / candidate.name)
(out / "list").write_text(xversion + "\n")
print(version)
