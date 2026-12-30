#!/usr/bin/env python3
"""FastKit repository checks, multi-module runner, vulnerability scan, and bench guard.

Read-only module discovery, release topology planning, tag status, offline SDK
qualification, and API compatibility checks are owned by fastrelease
(tools/release-policy.json).
"""

import argparse
from decimal import Decimal
import difflib
import json
import os
from pathlib import Path
import re
import shutil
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
REQUIRED_SCENARIOS = (
    *REQUIRED_BENCHMARKS[:3],
    *(f"BenchmarkHostSetNormalized/{case}" for case in (
        "exact.example", "a.strict.example", "xgamma.example", "x测试.example", "miss.example",
    )),
    "BenchmarkMatcherHostAndIP/MatchHost_Hit",
    "BenchmarkMatcherHostAndIP/MatchIP_Hit",
    "BenchmarkTrustedProxyClientAddr",
)
BENCH_PATTERN = "^(" + "|".join(REQUIRED_BENCHMARKS) + ")$"
BENCH_LINE_RE = re.compile(
    r"^(" + "|".join(REQUIRED_BENCHMARKS) + r")(?:/[^\s]+)?(?:-[0-9]+)?$"
)
# Reject host-specific product names without enumerating other repositories.
HOST_PURITY_RE = re.compile(
    r"(?i)\b(?:fast(?!(?:kit|abc|release)\b)[a-z0-9]+|fd_mod_[a-z0-9_]*)\b"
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
        directory = Path(name).parent.as_posix()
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
    active, _ = active_go_version(go_bin())
    for directory in discover(root):
        manifest = root / directory / "go.mod"
        floor, _ = parse_go_floor(manifest.read_text(encoding="utf-8"))
        if directory != "." and active < floor:
            continue  # The shell gates report the skip without entering it.
        mod = mod_manifest(manifest)
        mods[directory] = {
            "path": mod["Module"]["Path"],
            "floor": mod["Go"],
            "requires": {r["Path"]: r["Version"] for r in (mod.get("Require") or [])},
        }
    for directory, mod in mods.items():
        if directory != "." and mod["path"] != mods["."]["path"] + "/" + directory:
            raise SystemExit(f"module path mismatch: {directory}: {mod['path']}")
    return mods


def parse_go_floor(text):
    # Check the directive before invoking a toolchain in an optional module.
    directives = [line.split("//", 1)[0].split() for line in text.splitlines()]
    floors = [parts for parts in directives if parts[:1] == ["go"]]
    if len(floors) != 1 or len(floors[0]) != 2 or not re.fullmatch(r"[0-9]+[.][0-9]+(?:[.][0-9]+)?", floors[0][1]):
        raise ValueError("invalid or missing Go floor")
    raw = floors[0][1]
    parts = tuple(map(int, raw.split(".")))
    return (parts if len(parts) == 3 else (*parts, -2)), raw


def parse_module_meta(path):
    text = path.read_text(encoding="utf-8")
    mod_match = re.search(r"(?m)^\s*module\s+(\S+)", text)
    mod_path = mod_match.group(1) if mod_match else ""
    floor, floor_str = parse_go_floor(text)
    requires = {}
    for line in text.splitlines():
        stripped = line.split("//", 1)[0].strip()
        req = re.match(r"^(?:require\s+)?(\S+)\s+(v\S+)$", stripped)
        if req:
            requires[req.group(1)] = req.group(2)
    return mod_path, floor, floor_str, requires


def active_go_version(go):
    raw = subprocess.check_output([go, "env", "GOVERSION"], text=True).strip()
    m = re.fullmatch(r"go([0-9]+)[.]([0-9]+)(?:[.]([0-9]+)|((?:rc|beta)[0-9]+))?", raw)
    if not m:
        raise ValueError(f"invalid Go toolchain: {raw!r}")
    # Compare only against language and final release floors, never two RCs.
    patch = -1 if m[4] else int(m[3] or 0)
    return (int(m[1]), int(m[2]), patch), raw


def has_git_tag(root, tag):
    res = subprocess.run(
        ["git", "rev-parse", "-q", "--verify", f"refs/tags/{tag}"],
        cwd=root,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return res.returncode == 0


def has_mod_checksum(mod_dir, mod_path, version):
    sum_file = mod_dir / "go.sum"
    if not sum_file.is_file():
        return False
    prefix = f"{mod_path} {version} "
    return any(line.startswith(prefix) for line in sum_file.read_text(encoding="utf-8").splitlines())


def needs_local_root_override(root, directory, root_mod_path):
    if directory == "." or not root_mod_path:
        return False
    _, _, _, requires = parse_module_meta(root / directory / "go.mod")
    pin = requires.get(root_mod_path)
    if not pin:
        return False
    if has_mod_checksum(root / directory, root_mod_path, pin):
        return False
    return not has_git_tag(root, pin)


def use_source_root(root, directory, root_mod_path, action):
    """Source qualification and published dependency checks are distinct.

    A source change may intentionally require a new root API before the root
    is published. Do not rewrite real pins/checksums to simulate publication.
    In explicit pinned mode every action uses the tracked dependency.
    Source-mode tidy uses a temporary binding only for an unpublished pin.
    """
    mode = os.environ.get("FASTKIT_ROOT_MODE", "source")
    if mode not in ("source", "pinned"):
        raise ValueError("FASTKIT_ROOT_MODE must be source or pinned")
    if mode == "pinned" or directory == ".":
        return False
    if action in ("tidy", "tidy-check"):
        return needs_local_root_override(root, directory, root_mod_path)
    _, _, _, requires = parse_module_meta(root / directory / "go.mod")
    return root_mod_path in requires


def run_modfile_action(root, mod_dir, root_mod_path, go, action):
    mod_path = root / mod_dir
    with TemporaryDirectory() as tmp:
        tmp_dir = Path(tmp)
        tmp_mod = tmp_dir / "go.mod"
        tmp_sum = tmp_dir / "go.sum"
        shutil.copy2(mod_path / "go.mod", tmp_mod)
        has_sum = (mod_path / "go.sum").is_file()
        if has_sum:
            shutil.copy2(mod_path / "go.sum", tmp_sum)
        edit = subprocess.run(
            [go, "mod", "edit", f"-modfile={tmp_mod}", f"-replace={root_mod_path}={root}"],
            cwd=mod_path,
        )
        if edit.returncode:
            return edit.returncode
        if action == "vet":
            return subprocess.run(
                [go, "vet", "-mod=readonly", f"-modfile={tmp_mod}", "./..."],
                cwd=mod_path,
            ).returncode
        if action == "test":
            return subprocess.run(
                [go, "test", "-mod=readonly", f"-modfile={tmp_mod}", "-race", "-count=1", "-timeout=5m", "./..."],
                cwd=mod_path,
            ).returncode
        if action in ("tidy", "tidy-check"):
            rc = subprocess.run([go, "mod", "tidy", f"-modfile={tmp_mod}"], cwd=mod_path).returncode
            if rc:
                return rc
            drop = subprocess.run(
                [go, "mod", "edit", f"-modfile={tmp_mod}", f"-dropreplace={root_mod_path}"],
                cwd=mod_path,
            )
            if drop.returncode:
                return drop.returncode
            if action == "tidy":
                shutil.copy2(tmp_mod, mod_path / "go.mod")
                if tmp_sum.is_file():
                    shutil.copy2(tmp_sum, mod_path / "go.sum")
                elif has_sum:
                    (mod_path / "go.sum").unlink()
                return 0
            orig_mod = (mod_path / "go.mod").read_text(encoding="utf-8").splitlines(keepends=True)
            next_mod = tmp_mod.read_text(encoding="utf-8").splitlines(keepends=True)
            orig_sum = (mod_path / "go.sum").read_text(encoding="utf-8").splitlines(keepends=True) if has_sum else []
            next_sum = tmp_sum.read_text(encoding="utf-8").splitlines(keepends=True) if tmp_sum.is_file() else []
            diff_mod = "".join(difflib.unified_diff(orig_mod, next_mod, fromfile="go.mod", tofile="go.mod (tidied)"))
            diff_sum = "".join(difflib.unified_diff(orig_sum, next_sum, fromfile="go.sum", tofile="go.sum (tidied)"))
            if diff_mod or diff_sum:
                sys.stdout.write(diff_mod + diff_sum)
                return 1
            return 0
    raise ValueError(f"unsupported modfile action: {action}")


def run_workspace_command(root, mod_dir, root_mod_path, floor_str, command, **kwargs):
    with TemporaryDirectory() as tmp:
        work_file = Path(tmp) / "go.work"
        sub_path = json.dumps(str(root / mod_dir))
        root_path = json.dumps(str(root))
        work_file.write_text(
            f"go {floor_str or '1.26.0'}\n\nuse {sub_path}\n\nreplace {root_mod_path} => {root_path}\n",
            encoding="utf-8",
        )
        env = dict(kwargs.pop("env", os.environ))
        env["GOWORK"] = str(work_file)
        return subprocess.run(command, cwd=root / mod_dir, env=env, **kwargs)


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
    args = tuple(Path(a).as_posix().rstrip("/") or "." for a in args)
    for name in args:
        if name not in dirs:
            raise ValueError(f"unknown module: {name}")
    selected = args or dirs
    root_mod_path, root_floor, _, _ = parse_module_meta(root / "go.mod")
    active_ver = None
    active_raw = ""
    failed = False
    for name in selected:
        _, floor, floor_str, _ = parse_module_meta(root / name / "go.mod")
        if floor > root_floor:
            if active_ver is None:
                active_ver, active_raw = active_go_version(go)
            if active_ver < floor:
                print(
                    f"modules: {action} / {name} (skipped: requires go {floor_str}, active {active_raw})",
                    flush=True,
                )
                continue
        print(f"modules: {action} / {name}", flush=True)
        if use_source_root(root, name, root_mod_path, action):
            print(f"modules: {name} uses a temporary candidate-root binding", flush=True)
            if action == "lint":
                rc = run_workspace_command(root, name, root_mod_path, floor_str, command).returncode
            else:
                rc = run_modfile_action(root, name, root_mod_path, go, action)
        else:
            rc = subprocess.run(command, cwd=root / name).returncode
        if rc:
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
        discovered = set(discover(ROOT))
        roles = set(json.loads((ROOT / "tools/release-policy.json").read_text())["roles"])
        inventories = {"release policy": roles}
        if args:
            inventories["Makefile"] = {".", *args}
        for source, paths in inventories.items():
            if paths != discovered:
                raise ValueError(f"{source} module mismatch: {sorted(paths ^ discovered)}")
        module_records(ROOT)
        env = dict(os.environ, GO=go_bin())
        run("sh", str(ROOT / "tools/check-deps.sh"), "root", env=env)
        run("sh", str(ROOT / "tools/check-deps.sh"), "sysprobe", env=env)
        if (ROOT / "geo/go.mod").is_file():
            run("sh", str(ROOT / "tools/check-deps.sh"), "geo", env=env)
        if (ROOT / "objstore/bbolt/go.mod").is_file():
            run("sh", str(ROOT / "tools/check-deps.sh"), "bbolt", env=env)
        if (ROOT / "objstore/etcd/go.mod").is_file():
            run("sh", str(ROOT / "tools/check-deps.sh"), "etcd", env=env)
        run("sh", str(ROOT / "tools/check-deps.sh"), "otel", env=env)
    elif action == "purity":
        names = (
            subprocess.check_output(
                ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go"]
            )
            .decode()
            .split("\0")
        )
        violations = []
        for name in names:
            if not name:
                continue
            path = ROOT / name
            if not path.is_file():
                continue
            for lineno, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
                if HOST_PURITY_RE.search(line):
                    violations.append(f"{name}:{lineno}: {line.strip()}")
        if violations:
            raise SystemExit("Host-specific references found in Go sources:\n" + "\n".join(violations))
    else:
        raise ValueError("expected repo deps|fmt|purity")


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
    samples = 0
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
        seen.add(re.sub(r"-[0-9]+$", "", parts[0]))
        samples += 1
    missing = [name for name in REQUIRED_SCENARIOS if name not in seen]
    if missing:
        raise SystemExit(f"bench-guard: missing required benchmark results: {', '.join(missing)}")
    print(f"bench-guard: OK scenarios={len(seen)} samples={samples}")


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
        root_mod_path, _, _, _ = parse_module_meta(Path.cwd() / "go.mod")
        failed = False
        for name in dirs:
            check_source = use_source_root(Path.cwd(), name, root_mod_path, "vuln")
            label = "candidate root" if check_source else "independent"
            print(f"check-vulnerabilities: {label} / {name}", flush=True)
            if check_source:
                _, _, floor_str, _ = parse_module_meta(Path.cwd() / name / "go.mod")
                result = run_workspace_command(
                    Path.cwd(),
                    name,
                    root_mod_path,
                    floor_str,
                    [scanner, "-show", "verbose", "./..."],
                    stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT,
                    text=True,
                )
            else:
                result = subprocess.run(
                    [scanner, "-show", "verbose", "./..."],
                    cwd=Path.cwd() / name,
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
