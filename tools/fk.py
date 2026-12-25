#!/usr/bin/env python3
"""FastKit repository checks, multi-module runner, vulnerability scan, and bench guard.

Read-only module discovery, release topology planning, tag status, offline SDK
qualification, and API compatibility checks are owned by fastrelease
(tools/release-policy.json).
"""

import argparse
from decimal import Decimal
import json
import os
from pathlib import Path
import re
from statistics import median
import subprocess
import sys
from tempfile import TemporaryDirectory

sys.dont_write_bytecode = True

ROOT = Path(__file__).resolve().parents[1]
GOVULNCHECK = "golang.org/x/vuln/cmd/govulncheck@v1.8.0"
BENCH_PACKAGES = ("./domainmatch", "./ruleset", "./netx")
REQUIRED_BENCHMARKS = (
    "BenchmarkFlatSuffixLookupExact",
    "BenchmarkFlatSuffixMatchBest",
    "BenchmarkMatchWildcardNormalized",
    "BenchmarkHostSetNormalized",
    "BenchmarkMatcherHostAndIP",
    "BenchmarkTrustedProxyClientAddr",
)
BENCH_PATTERN = "^(" + "|".join(REQUIRED_BENCHMARKS) + ")$"
BENCH_LINE_RE = re.compile(
    r"^(" + "|".join(REQUIRED_BENCHMARKS) + r")(?:/[^\s]+)?(?:-[0-9]+)?$"
)


def go_bin():
    return os.getenv("GO") or "go"


def gofmt_bin():
    go_path = Path(go_bin())
    if go_path.parent != Path("."):
        sibling = go_path.with_name("gofmt.exe" if go_path.suffix.lower() == ".exe" else "gofmt")
        if sibling.is_file() and os.access(sibling, os.X_OK):
            return str(sibling)
    return "gofmt"


def run(*cmd, **kwargs):
    return subprocess.run(cmd, check=True, text=True, **kwargs)


def output(*cmd):
    return run(*cmd, stdout=subprocess.PIPE).stdout.strip()


def discover(root):
    """Discover tracked and unignored Go module directories from Git."""
    paths = (
        subprocess.check_output(
            ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "go.mod", "**/go.mod"],
            cwd=root,
        )
        .decode()
        .split("\0")
    )
    dirs = []
    for name in sorted(set(paths)):
        if Path(name).name != "go.mod":
            continue
        manifest = root / name
        if not manifest.is_file():
            continue  # staged or unstaged deletion
        if manifest.is_symlink():
            raise SystemExit(f"symlinked manifest: {name}")
        directory = str(Path(name).parent)
        if any(c.isspace() for c in directory):
            raise SystemExit(f"invalid module directory: {directory!r}")
        dirs.append(directory)
    if "." not in dirs:
        raise SystemExit(f"missing root go.mod in {root}")
    return dirs


def mod_manifest(path):
    env = dict(os.environ, GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off")
    record = json.loads(subprocess.check_output([go_bin(), "mod", "edit", "-json", str(path)], env=env))
    if not (record.get("Module") or {}).get("Path") or not record.get("Go"):
        raise SystemExit(f"missing module or go declaration: {path}")
    return record


def module_records(root):
    mods = {}
    for directory in discover(root):
        mod = mod_manifest(root / directory / "go.mod")
        mods[directory] = {
            "path": mod["Module"]["Path"],
            "floor": mod["Go"],
            "requires": {r["Path"]: r["Version"] for r in (mod.get("Require") or [])},
        }
    for directory, mod in mods.items():
        if directory != "." and mod["path"] != mods["."]["path"] + "/" + directory:
            raise SystemExit(f"module path mismatch: {directory}: {mod['path']}")
    return mods


def modules(action="test", *args):
    root = Path.cwd()
    dirs = discover(root)
    go = go_bin()
    if action == "vet":
        command = [go, "vet", "-mod=readonly", "./..."]
    elif action == "test":
        command = [go, "test", "-mod=readonly", "-race", "-count=1", "-timeout=5m", "./..."]
    elif action == "lint":
        if "--" not in args or args[-1] == "--":
            raise ValueError("lint requires -- followed by a command")
        idx = args.index("--")
        command = [*args[idx + 1 :], "run", "--config", str(root / ".golangci.yml"), "--timeout=5m", "./..."]
        args = args[:idx]
    elif action == "tidy":
        command = [go, "mod", "tidy"]
    elif action == "tidy-check":
        command = [go, "mod", "tidy", "-diff"]
    else:
        raise ValueError(f"unknown modules action: {action}")
    for name in args:
        if name not in dirs:
            raise ValueError(f"unknown module: {name}")
    selected = args or dirs
    failed = False
    for name in selected:
        print(f"modules: {action} / {name}", flush=True)
        if subprocess.run(command, cwd=name).returncode:
            failed = True
    if failed:
        if action == "tidy-check":
            print("Resolve metadata drift above, then run make tidy.", file=sys.stderr)
        raise SystemExit(1)


def repo(action, *args):
    if action == "fmt":
        names = (
            subprocess.check_output(
                ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go"]
            )
            .decode()
            .split("\0")
        )
        sources = [name for name in names if name and Path(name).is_file()]
        if not sources:
            return
        dirty = output(gofmt_bin(), "-l", *sources)
        if dirty:
            raise SystemExit("Files need gofmt:\n" + dirty)
        if args:
            run(*args, "fmt", "--config", str(ROOT / ".golangci.yml"), "--diff", *sources)
    elif action == "deps":
        module_records(ROOT)
        env = dict(os.environ, GO=go_bin())
        run("sh", str(ROOT / "tools/check-deps.sh"), "root", env=env)
        run("sh", str(ROOT / "tools/check-deps.sh"), "sysprobe", env=env)
    else:
        raise ValueError("expected repo deps|fmt")


def bench_guard():
    max_allocs = os.getenv("MAX_ALLOCS", "0")
    max_bytes = os.getenv("MAX_BYTES", "0")
    max_ns = os.getenv("MAX_NS_PER_OP", "").strip()
    is_int = lambda s: bool(re.fullmatch(r"[0-9]+", s))
    is_dec = lambda s: bool(re.fullmatch(r"[0-9]+(?:\.[0-9]+)?", s))
    if not (is_int(max_allocs) and is_int(max_bytes)) or (max_ns and not is_dec(max_ns)):
        raise ValueError(
            f"bench-guard: invalid budget: allocs={max_allocs}, bytes={max_bytes}, ns/op={max_ns or 'unset'}"
        )
    bench_time = os.getenv("BENCH_TIME") or "100ms"
    result = subprocess.run(
        [
            go_bin(),
            "test",
            "-mod=readonly",
            "-run",
            "^$",
            "-bench",
            BENCH_PATTERN,
            "-benchmem",
            "-benchtime=" + bench_time,
            *BENCH_PACKAGES,
        ],
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )
    print(result.stdout, end="")
    result.check_returncode()
    seen = set()
    samples = []
    for line in result.stdout.splitlines():
        parts = line.split()
        if not parts:
            continue
        match = BENCH_LINE_RE.fullmatch(parts[0])
        if not match:
            continue
        fields = dict(zip(parts[1:], parts))
        ns, b_op, allocs = fields.get("ns/op", ""), fields.get("B/op", ""), fields.get("allocs/op", "")
        if not (is_dec(ns) and is_int(b_op) and is_int(allocs)):
            raise SystemExit(f"bench-guard: missing or invalid benchmark metrics: {line}")
        if int(allocs) > int(max_allocs) or int(b_op) > int(max_bytes) or (max_ns and Decimal(ns) > Decimal(max_ns)):
            raise SystemExit(
                f"bench-guard: REGRESSION {parts[0]} allocs={allocs} (limit={max_allocs}), "
                f"B/op={b_op} (limit={max_bytes}), ns/op={ns} (limit={max_ns or 'unbounded'})"
            )
        seen.add(match[1])
        samples.append(Decimal(ns))
    missing = [name for name in REQUIRED_BENCHMARKS if name not in seen]
    if missing:
        raise SystemExit(f"bench-guard: missing required benchmark results: {', '.join(missing)}")
    print(f"bench-guard: OK benchmarks={len(seen)} samples={len(samples)} median={median(samples)} ns/op")


def vuln():
    dirs = discover(Path.cwd())
    go = go_bin()
    prebuilt = os.getenv("GOVULNCHECK_BIN", "").strip()
    with TemporaryDirectory() as tmp:
        if prebuilt:
            scanner = prebuilt
        else:
            run(go, "install", GOVULNCHECK, env=dict(os.environ, GOBIN=tmp))
            scanner = str(Path(tmp) / "govulncheck")
        run(scanner, "-version")
        failed = False
        for name in dirs:
            print(f"check-vulnerabilities: independent / {name}", flush=True)
            result = subprocess.run(
                [scanner, "-show", "verbose", "./..."],
                cwd=name,
                stdout=subprocess.PIPE,
                stderr=subprocess.STDOUT,
                text=True,
            )
            print(result.stdout, end="", flush=True)
            if result.returncode:
                failed = True
                if "from the Go standard library" in result.stdout:
                    print(
                        "check-vulnerabilities: ensure Go toolchain is updated to latest patch release",
                        file=sys.stderr,
                    )
        if failed:
            raise SystemExit(1)


COMMANDS = {
    "modules": modules,
    "repo": repo,
    "bench-guard": bench_guard,
    "vuln": vuln,
}


def dispatch(command, *args):
    fn = COMMANDS[command]
    if fn in (vuln, bench_guard, repo):
        flags = os.getenv("GOFLAGS", "")
        if "-mod=readonly" not in flags.split():
            os.environ["GOFLAGS"] = (flags + " -mod=readonly").strip()
    if command in ("vuln", "bench-guard") and args:
        raise ValueError(f"{command} takes no arguments")
    if command == "repo" and not args:
        raise ValueError(f"missing arguments for {command}")
    return fn(*args)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("command", choices=COMMANDS)
    parser.add_argument("args", nargs=argparse.REMAINDER)
    options = parser.parse_args()
    os.chdir(ROOT)
    os.environ["GOWORK"] = "off"
    os.environ["GOTOOLCHAIN"] = "local"
    try:
        dispatch(options.command, *options.args)
    except ValueError as error:
        parser.error(str(error))
    except OSError as error:
        raise SystemExit(str(error)) from error
    except subprocess.CalledProcessError as error:
        raise SystemExit(error.returncode) from error


if __name__ == "__main__":
    main()
