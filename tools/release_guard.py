"""Project-specific staging/identity checks; FastRelease does all API/consumer checks."""

import argparse
import json
import re
import subprocess
import sys

VERSION = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")
PENDING_ROOT = "v0.4.0"
OTEL = "observe/otel"


def git(*args):
    return subprocess.check_output(["git", *args], text=True).strip()


def versions(target):
    prefix = "" if target == "." else target + "/"
    return [tag[len(prefix):] for tag in git("tag", "--list", prefix + "v*").splitlines()
            if "/" not in tag[len(prefix):]]


def stable_key(version):
    return tuple(map(int, VERSION.fullmatch(version).groups()))


def baseline(target):
    tags = versions(target)
    stable = [v for v in tags if VERSION.fullmatch(v)]
    if stable:
        return max(stable, key=stable_key)
    if tags or target != OTEL:
        raise ValueError(f"{target}: no supported stable API baseline; inspect the release history")
    return "first"


def ci_mode(target):
    # Only this reviewed first-release adapter can qualify against source during
    # the root stage. A deleted checksum, bad pin or missing historical tag is
    # never grounds to waive an existing module's independent consumer.
    if target != OTEL or versions(target):
        return "pinned"
    mod = git("show", "HEAD:observe/otel/go.mod")
    if not re.search(r"(?m)^\s*(?:require\s+)?github\.com/fastabc/fastkit\s+v0\.4\.0\s*(?://.*)?$", mod):
        raise ValueError(f"{OTEL}: first release requires the agreed {PENDING_ROOT} root pin")
    # C1 remains a source-stage commit even when CI is rerun after the root tag.
    if PENDING_ROOT not in versions("."):
        return "source-before-root"
    root_sha = git("rev-parse", f"refs/tags/{PENDING_ROOT}^{{commit}}")
    if root_sha == git("rev-parse", "HEAD"):
        return "source-before-root"
    if subprocess.run(["git", "merge-base", "--is-ancestor", root_sha, "HEAD"]).returncode:
        raise ValueError(f"{OTEL}: adapter candidate must descend from the published root")
    return "pinned"


def main(argv):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=("baseline", "ci-mode", "qualify"))
    p.add_argument("target")
    p.add_argument("--sha")
    p.add_argument("--version")
    p.add_argument("--base")
    a = p.parse_args(argv)
    roles = json.loads(git("show", "HEAD:tools/release-policy.json"))["roles"]
    if roles.get(a.target) != "sdk":
        raise ValueError("select exactly one committed SDK release target")
    if git("rev-parse", "--is-shallow-repository") != "false":
        raise ValueError("fetch full history and tags before qualifying")
    if a.action == "ci-mode":
        print(ci_mode(a.target))
        return
    want = baseline(a.target)
    if a.action == "baseline":
        print(want)
        return
    if a.sha != git("rev-parse", "HEAD"):
        raise ValueError("RELEASE_SHA must equal the full frozen HEAD commit")
    if git("status", "--porcelain"):
        raise ValueError("qualify in a clean checkout of the signed candidate")
    if a.base != want:
        raise ValueError(f"{a.target}: expected explicit BASE={want}, got {a.base!r}")
    if not a.version or not VERSION.fullmatch(a.version) or a.version in versions(a.target):
        raise ValueError("select an unused explicit stable release version")
    if want != "first" and stable_key(a.version) <= stable_key(want):
        raise ValueError("candidate must be newer than the published baseline")
    if a.target == OTEL and ci_mode(a.target) != "pinned":
        raise ValueError("OTel cannot be qualified for release before the root is verified")
    print(f"candidate={a.sha} target={a.target} version={a.version} base={want}")


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except (ValueError, KeyError, subprocess.CalledProcessError) as exc:
        sys.exit(f"release guard: {exc}")
