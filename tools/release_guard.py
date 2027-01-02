"""Project-specific staging/identity checks; FastRelease does all API/consumer checks."""

import argparse
import json
import re
import subprocess
import sys

VERSION = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)")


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
    raise ValueError(f"{target}: no stable module tag; fetch all official tags (a new SDK needs explicit onboarding)")


def main(argv):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("action", choices=("baseline", "qualify"))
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
    if stable_key(a.version) <= stable_key(want):
        raise ValueError("candidate must be newer than the published baseline")
    # Qualification is an operator gate, not an ordinary PR/source rehearsal.
    # Use the operator's independently configured SSH signers, never keys from
    # the candidate itself. Limit inspection to commit headers, not its message.
    headers = git("cat-file", "commit", a.sha).partition("\n\n")[0].splitlines()
    if not any(line in ("gpgsig -----BEGIN SSH SIGNATURE-----",
                        "gpgsig-sha256 -----BEGIN SSH SIGNATURE-----") for line in headers):
        raise ValueError("candidate must be SSH-signed by a trusted signer")
    if subprocess.run(["git", "verify-commit", a.sha], check=False).returncode:
        raise ValueError("candidate SSH signature is untrusted; configure independent allowed signers")
    print(f"candidate={a.sha} target={a.target} version={a.version} base={want}")


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except (ValueError, KeyError, subprocess.CalledProcessError) as exc:
        sys.exit(f"release guard: {exc}")
