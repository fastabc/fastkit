#!/usr/bin/env python3
"""Repository tooling regression tests; no project tags or remotes are modified."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import doc_links as links
import fk


class LocalLinksTest(unittest.TestCase):
    def test_examples_and_urls(self):
        text = """[file](../a.md#heading) [external](https://example.test/no)
`[inline](missing)`
```md
[example](missing)
```
~~~
[example](missing)
~~~
[reference]: <a b.md>
![image](image.png)
"""
        self.assertEqual(
            list(links.destinations(text)),
            [
                "../a.md#heading",
                "https://example.test/no",
                "a b.md",
                "image.png",
            ],
        )

    def test_resolution_and_missing_files(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "docs").mkdir()
            (root / "a b.md").write_text("# Heading\n")
            (root / "docs/page.md").write_text(
                "# Heading\n\n"
                "[relative](../a%20b.md#heading) [root](/a%20b.md) "
                "[anchor](#heading) [broken](missing.md) [url](https://example.test/no)"
            )
            self.assertEqual(
                list(links.missing_links(root, ["docs/page.md", "deleted.md", ""])),
                ["docs/page.md: missing missing.md"],
            )

    def test_missing_and_duplicate_anchors(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "target.md").write_text(
                "# Intro\n\n## Section\n\n## Section\n\n## FastKit v0.2.0 release\n"
            )
            (root / "page.md").write_text(
                "[ok1](target.md#section) "
                "[ok2](target.md#section-1) "
                "[ok3](target.md#fastkit-v020-release) "
                "[bad-cross](target.md#missing-section) "
                "[bad-local](#nonexistent)\n"
            )
            self.assertEqual(
                list(links.missing_links(root, ["page.md"])),
                [
                    "page.md: missing anchor target.md#missing-section",
                    "page.md: missing anchor #nonexistent",
                ],
            )


MODULE = "github.com/fastabc/fastkit"
ROOT = Path(__file__).resolve().parents[2]


class RepoFixture(unittest.TestCase):
    """Every command runs in an isolated repository with no project remote."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name).resolve()
        self.repo = self.tmp / "repo"
        self.bin = self.tmp / "bin"
        self.bin.mkdir()
        (self.repo / "tools").mkdir(parents=True)
        for name in (
            "Makefile",
            "tools/fk.py",
            "tools/doc_links.py",
            "tools/check-deps.sh",
            "tools/check-platforms.sh",
            "tools/go-floor.sh",
            "tools/release-policy.json",
            "tools/release_guard.py",
        ):
            shutil.copy2(ROOT / name, self.repo / name)
        self.env = dict(
            os.environ,
            PATH=str(self.bin) + os.pathsep + os.environ["PATH"],
            GOWORK="off",
            GOTOOLCHAIN="local",
            GIT_CONFIG_GLOBAL=os.devnull,
            GIT_CONFIG_NOSYSTEM="1",
            GIT_AUTHOR_NAME="test",
            GIT_AUTHOR_EMAIL="test@example.test",
            GIT_COMMITTER_NAME="test",
            GIT_COMMITTER_EMAIL="test@example.test",
        )
        for key in (
            "GO",
            "FASTKIT_ROOT_MODE",
            "VERSION",
            "BASE",
            "API_VERSION",
            "API_TARGET",
            "API_BASE_POLICY",
            "API_PREFETCH",
            "API_SKIP_PIN_ONLY",
            "API_JOBS",
            "FASTRELEASE",
            "FASTRELEASE_TARGET",
            "FASTRELEASE_VERSION",
            "FASTRELEASE_BASE",
            "FASTRELEASE_TAG",
            "FASTRELEASE_APIDIFF",
            "FASTRELEASE_EVIDENCE",
            "FASTRELEASE_EVIDENCE_SHA256",
            "RELEASE_SHA",
            "API_GO",
            "RELEASE_CHECK",
            "PUBLISHED",
            "MAKEFLAGS",
            "MAKEOVERRIDES",
            "GIT_DIR",
            "GIT_WORK_TREE",
        ):
            self.env.pop(key, None)
        self.git("init", "-q")
        self.write("go.mod", f"module {MODULE}\n\ngo 1.25.0\n")
        self.write("automem/sysprobe/go.mod", f"module {MODULE}/automem/sysprobe\n\ngo 1.25.0\n")

    def write(self, path, text):
        dest = self.repo / path
        dest.parent.mkdir(exist_ok=True, parents=True)
        dest.write_text(text)
        return dest

    def stub(self, name, source):
        path = self.write(
            name,
            "#!/usr/bin/env python3\nimport os,sys,subprocess,shutil\nfrom pathlib import Path\n"
            + textwrap.dedent(source),
        )
        path.chmod(0o755)
        return path

    def invoke(self, *cmd, code=0, **env):
        proc = subprocess.run(
            cmd,
            cwd=self.repo,
            env=dict(self.env, **env),
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
            timeout=120,
        )
        if code is None:
            self.assertNotEqual(proc.returncode, 0, (cmd, proc.stdout))
        else:
            self.assertEqual(proc.returncode, code, (cmd, proc.stdout))
        return proc.stdout

    def git(self, *args):
        return self.invoke("git", *args).strip()

    def cli(self, *args, **kw):
        return self.invoke(sys.executable, "-B", "tools/fk.py", *args, **kw)


class CommandsTest(RepoFixture):
    def test_optional_module_floors_govern_shell_gates(self):
        for name in ("automem/sysprobe", "geo", "objstore/bbolt", "objstore/etcd", "observe/otel"):
            self.write(f"{name}/go.mod", f"module {MODULE}/{name}\n\ngo 1.26.10\n")
            self.write(f"{name}/go.sum", "")
        go = self.stub(
            self.bin / "go",
            """
            args = sys.argv[1:]
            if args == ["env", "GOVERSION"]:
                print(os.environ["TEST_GO"])
            elif args == ["tool", "dist", "list"]:
                print("linux/amd64")
            elif args[0] == "-C":
                print("entered", Path(args[1]).name, args[2])
            else:
                sys.exit(90)
            """,
        )
        for ver in ("go1.25.0", "go1.26.9", "go1.26rc1"):
            for name in ("sysprobe", "geo", "bbolt", "etcd", "otel"):
                out = self.invoke("sh", "tools/check-deps.sh", name, GO=str(go), TEST_GO=ver)
                self.assertIn(f"requires go 1.26.10, active {ver}", out)
            out = self.invoke("sh", "tools/check-platforms.sh", "linux/amd64", GO=str(go), TEST_GO=ver)
            self.assertEqual(out.count("compile-only"), 1)
            self.assertNotIn("entered sysprobe", out)
        for ver in ("go1.26.10", "go1.27.0"):
            out = self.invoke("sh", "tools/check-platforms.sh", "linux/amd64", GO=str(go), TEST_GO=ver)
            compiled = {line.split()[-1] for line in out.splitlines() if line.startswith("==> compile-only")}
            self.assertEqual(compiled, set(fk.discover(self.repo)))
            self.assertIn("entered sysprobe build", out)
        self.write("observe/otel/go.mod", f"module {MODULE}/observe/otel\n\ngo 1.26.0\nrequire go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc v1.48.0\n")
        out = self.invoke("sh", "tools/check-deps.sh", "otel", GO=str(go), TEST_GO="go1.27.0", code=1)
        self.assertIn("uses OTLP/HTTP metrics and traces only", out)
        self.invoke("sh", "tools/check-deps.sh", "root", GO=str(go), TEST_GO="go1.24.0", code=90)
        # Unknown toolchains and malformed/missing manifests cannot count as skips.
        self.invoke("sh", "tools/check-deps.sh", "sysprobe", GO=str(go), TEST_GO="unparseable", code=2)
        self.write("automem/sysprobe/go.mod", f"module {MODULE}/automem/sysprobe\n")
        self.invoke("sh", "tools/check-deps.sh", "sysprobe", GO=str(go), TEST_GO="go1.27.0", code=2)

    def test_floor_parity(self):
        go = self.stub(self.bin / "go", """
            if sys.argv[1:] == ["env", "GOVERSION"]:
                if os.environ["TEST_GO"] == "failed":
                    sys.exit(7)
                print(os.environ["TEST_GO"])
            else:
                print("entered")
        """)
        name = "automem/sysprobe"
        for active, floor, decision in (
            ("go1.26rc1", "1.26.0", "skip"),
            ("go1.26beta2", "1.26.0", "skip"),
            ("go1.26.0", "1.26.0", "run"),
            ("go1.26.9", "1.26.10", "skip"),
            ("go1.26.10", "1.26.9", "run"),
            ("go1.27rc1", "1.26.0", "run"),
            ("invalid", "1.26.0", "error"),
            ("go1.26.1bad", "1.26.0", "error"),
            ("failed", "1.26.0", "error"),
            ("go1.27.0", "", "error"),
            ("go1.27.0", "1.26.0bad", "error"),
            ("go1.27.0", "1.26.0 extra", "error"),
        ):
            with self.subTest(active=active, floor=floor):
                self.write(f"{name}/go.mod", f"module {MODULE}/{name}\n\ngo {floor}\n")
                env = dict(GO=str(go), TEST_GO=active, code=None if decision == "error" else 0)
                py = self.cli("modules", "vet", name, **env)
                shell = self.invoke("sh", "-ec", (
                    '. tools/go-floor.sh; v=$("$GO" env GOVERSION); '
                    'if optional_go_supported automem/sysprobe "$v"; then echo entered; fi'
                ), **env)
                for output in (py, shell):
                    self.assertEqual("entered" in output, decision == "run")

    def test_module_inventory(self):
        dirs = set(fk.discover(ROOT))
        roles = set(json.loads((ROOT / "tools/release-policy.json").read_text())["roles"])
        self.assertEqual(dirs, roles)
        for name in ("README.md", "README.zh.md"):
            readme = (ROOT / name).read_text()
            for sub in dirs - {"."}:
                self.assertIn(f"{MODULE}/{sub}", readme)
        self.write("new/deep/adapter/go.mod", f"module {MODULE}/new/deep/adapter\ngo 1.26.0\n")
        self.assertIn("new/deep/adapter", self.invoke("make", "deps-check", code=None))

    def test_candidate_root_and_real_pins_are_distinct(self):
        self.write("automem/sysprobe/go.mod", f"module {MODULE}/automem/sysprobe\n\ngo 1.25.0\nrequire {MODULE} v0.3.3\n")
        self.write("automem/sysprobe/go.sum", f"{MODULE} v0.3.3 h1:fixture=\n")
        go = self.stub(
            self.bin / "go",
            """
            print("go-args:", sys.argv[1:])
            """,
        )
        for action in ("vet", "test"):
            out = self.cli("modules", action, "automem/sysprobe", GO=str(go))
            self.assertIn("temporary candidate-root binding", out)
            self.assertIn("-modfile=", out)
            pinned = self.cli("modules", action, "automem/sysprobe", GO=str(go), FASTKIT_ROOT_MODE="pinned")
            self.assertNotIn("-modfile=", pinned)
        self.cli("modules", "test", "automem/sysprobe", GO=str(go), FASTKIT_ROOT_MODE="invalid", code=2)
        tidy = self.cli("modules", "tidy-check", "automem/sysprobe", GO=str(go))
        self.assertNotIn("-modfile=", tidy)

    def test_pending_pin_never_falls_back_in_explicit_pinned_tidy(self):
        self.write("observe/otel/go.mod", f"module {MODULE}/observe/otel\n\ngo 1.25.0\nrequire {MODULE} v0.3.8\n")
        go = self.stub(
            self.bin / "go",
            """
            args = sys.argv[1:]
            print("go-args:", args)
            if args in (["mod", "tidy"], ["mod", "tidy", "-diff"]):
                sys.exit(17)
            """,
        )
        for action in ("tidy", "tidy-check"):
            source = self.cli("modules", action, "observe/otel", GO=str(go))
            self.assertIn("temporary candidate-root binding", source)
            self.assertIn("-modfile=", source)
            pinned = self.cli(
                "modules", action, "observe/otel", GO=str(go), FASTKIT_ROOT_MODE="pinned", code=1
            )
            self.assertNotIn("temporary candidate-root binding", pinned)
            self.assertNotIn("-modfile=", pinned)
            self.cli("modules", action, "observe/otel", GO=str(go), FASTKIT_ROOT_MODE="invalid", code=2)

    def test_fastrelease_targets_and_external_evidence(self):
        tool = self.stub(self.bin / "fastrelease", "import json\nprint(json.dumps(sys.argv[1:]))")
        self.env.update(FASTRELEASE=str(tool))

        mat = json.loads(self.invoke("make", "-s", "module-matrix"))
        self.assertEqual(mat[:4], ["modules", "--repo", ".", "--policy-path"])

        chk = json.loads(self.invoke("make", "-s", "fastrelease-check"))
        self.assertEqual(chk[0], "check")
        self.assertNotIn("--strict", chk)
        self.assertNotIn("--published", chk)

        strict = json.loads(
            self.invoke(
                "make",
                "-s",
                "fastrelease-check",
                RELEASE_CHECK="1",
                FASTRELEASE_VERSION="v0.2.1",
                FASTRELEASE_TARGET=".",
            )
        )
        self.assertIn("--strict", strict)
        self.assertEqual(strict[strict.index("--version") + 1], "v0.2.1")
        self.assertEqual(strict[strict.index("--target") + 1], ".")

        pub = json.loads(self.invoke("make", "-s", "fastrelease-check", PUBLISHED="1", VERSION="v0.2.0"))
        self.assertIn("--published", pub)
        self.assertEqual(pub[pub.index("--version") + 1], "v0.2.0")

        plan_all = json.loads(self.invoke("make", "-s", "fastrelease-plan"))
        self.assertEqual(plan_all[0], "plan")
        self.assertEqual(plan_all[plan_all.index("--version") + 1], "auto")
        self.assertNotIn("--target", plan_all)

        plan_root = json.loads(self.invoke("make", "-s", "fastrelease-plan", FASTRELEASE_TARGET="."))
        self.assertEqual(plan_root[plan_root.index("--target") + 1], ".")

        status = json.loads(self.invoke("make", "-s", "fastrelease-status", FASTRELEASE_TARGET="."))
        self.assertEqual(status[0], "status")
        self.assertEqual(status[status.index("--target") + 1], ".")

        evidence = str(self.tmp / "external checksums.json")
        digest = "a" * 64
        for action in ("prefetch", "candidate"):
            args = json.loads(
                self.invoke(
                    "make",
                    "-s",
                    "fastrelease-" + action,
                    FASTRELEASE_VERSION="v0.2.1-candidate.0",
                    FASTRELEASE_TARGET="match-go",
                    FASTRELEASE_EVIDENCE=evidence,
                    FASTRELEASE_EVIDENCE_SHA256=digest,
                )
            )
            self.assertEqual(args[0], action)
            self.assertEqual(args[args.index("--version") + 1], "v0.2.1-candidate.0")
            self.assertIn("--match-go", args)
            self.assertNotIn("--target", args)
            if action == "prefetch":
                self.assertIn("--network", args)
                self.assertEqual(args[args.index("--evidence-out") + 1], evidence)
            else:
                self.assertNotIn("--network", args)
                self.assertIn("--trust-fixtures", args)
                self.assertEqual(args[args.index("--evidence") + 1], evidence)
                self.assertEqual(args[args.index("--evidence-sha256") + 1], digest)

        cand_default = json.loads(self.invoke("make", "-s", "fastrelease-candidate"))
        self.assertEqual(cand_default[cand_default.index("--target") + 1], "all")
        self.assertNotIn("--match-go", cand_default)

        verify_ver = json.loads(
            self.invoke("make", "-s", "fastrelease-verify", VERSION="v0.2.0", FASTRELEASE_TARGET=".")
        )
        self.assertEqual(verify_ver[0], "verify")
        self.assertIn("--published", verify_ver)
        self.assertIn("--network", verify_ver)
        self.assertEqual(verify_ver[verify_ver.index("--version") + 1], "v0.2.0")
        self.assertEqual(verify_ver[verify_ver.index("--target") + 1], ".")

        verify_tag = json.loads(
            self.invoke("make", "-s", "fastrelease-verify", FASTRELEASE_TAG="automem/sysprobe/v0.2.0")
        )
        self.assertEqual(verify_tag[verify_tag.index("--tag") + 1], "automem/sysprobe/v0.2.0")
        self.assertNotIn("--version", verify_tag)
        self.assertNotIn("--target", verify_tag)

    def test_release_qualification_requires_identity_and_historical_base(self):
        self.git("add", ".")
        self.git("commit", "-qm", "baseline")
        self.git("tag", "v0.3.7")
        sha = self.git("rev-parse", "HEAD")

        def qualify(tag=".", base="v0.3.7", version="v0.4.0", commit=sha, code=0):
            return self.invoke(sys.executable, "-B", "tools/release_guard.py", "qualify", tag,
                               "--base", base, "--version", version, "--sha", commit, code=code)

        self.assertIn("target=.", qualify())
        for bad in ["none", "", "latest", "first", "v0.3.6"]:
            self.assertIn("expected explicit BASE", qualify(base=bad, code=1))
        self.assertIn("full frozen HEAD", qualify(commit=sha[:7], code=1))
        self.assertIn("unused explicit stable", qualify(version="auto", code=1))
        self.assertIn("unused explicit stable", qualify(version="v0.3.7", code=1))
        self.assertIn("newer", qualify(version="v0.3.6", code=1))
        self.write("unfrozen.txt", "new")
        self.assertIn("clean checkout", qualify(code=1))

    def test_release_check_pins_ref_and_refuses_head_or_dirty_drift(self):
        self.git("add", ".")
        self.git("commit", "-qm", "candidate")
        self.git("tag", "v0.3.7")
        sha = self.git("rev-parse", "HEAD")
        go = self.stub(self.bin / "go-floor", """
            if sys.argv[1:] == ["env", "GOVERSION"]:
                print("go1.25.0")
            elif "-m" in sys.argv:
                print("github.com/fastabc/fastkit")
        """)
        fr = self.stub(self.bin / "fastrelease", """
            args = sys.argv[1:]
            assert args[args.index("--ref") + 1] == os.environ["RELEASE_SHA"], args
            if args[0] == "candidate":
                if os.environ["DRIFT"] == "head":
                    subprocess.run(["git", "commit", "--allow-empty", "-qm", "changed concurrently"], check=True)
                if os.environ["DRIFT"] == "worktree":
                    Path("untracked.txt").touch()
        """)
        env = dict(FASTRELEASE=str(fr), GO=str(go), RELEASE_SHA=sha, FASTRELEASE_TARGET=".",
                   FASTRELEASE_VERSION="v0.4.0", BASE="v0.3.7", API_PREFETCH="1")
        self.invoke("make", "-s", "release-check", DRIFT="", **env)
        self.assertIn("clean checkout", self.invoke("make", "-s", "release-check", DRIFT="worktree", code=2, **env))
        (self.repo / "untracked.txt").unlink()
        self.assertIn("full frozen HEAD", self.invoke("make", "-s", "release-check", DRIFT="head", code=2, **env))

    def test_first_adapter_source_stage_is_not_a_candidate(self):
        self.write("observe/otel/go.mod", f"module {MODULE}/observe/otel\n\ngo 1.26.0\nrequire {MODULE} v0.4.0\n")
        self.git("add", ".")
        self.git("commit", "-qm", "root candidate")
        self.git("tag", "v0.3.7")
        args = [sys.executable, "-B", "tools/release_guard.py"]
        self.assertEqual(self.invoke(*args, "baseline", "observe/otel").strip(), "first")
        self.assertEqual(self.invoke(*args, "ci-mode", "observe/otel").strip(), "source-before-root")
        self.assertIn("before the root", self.invoke(*args, "qualify", "observe/otel", "--sha", self.git("rev-parse", "HEAD"),
                                                      "--base", "first", "--version", "v0.4.0", code=1))
        self.git("tag", "v0.4.0")
        self.assertEqual(self.invoke(*args, "ci-mode", "observe/otel").strip(), "source-before-root")
        self.git("commit", "--allow-empty", "-qm", "adapter candidate")
        self.assertEqual(self.invoke(*args, "ci-mode", "observe/otel").strip(), "pinned")
        self.assertIn("base=first", self.invoke(*args, "qualify", "observe/otel", "--sha", self.git("rev-parse", "HEAD"),
                                                "--base", "first", "--version", "v0.4.0"))
        self.git("tag", "observe/otel/v0.4.0")
        self.assertEqual(self.invoke(*args, "baseline", "observe/otel").strip(), "v0.4.0")

    def test_api_check_fastrelease_flags(self):
        tool = self.stub(self.bin / "fastrelease", "import json\nprint(json.dumps(sys.argv[1:]))")
        self.env.update(FASTRELEASE=str(tool))

        # Development baseline: no comparison, prefetch or tool execution by default.
        for args in ({}, {"BASE": "none", "API_PREFETCH": "1"}):
            skipped = self.invoke("make", "-s", "api-check", FASTRELEASE="missing-executable", **args)
            self.assertIn("skipped (BASE=none;", skipped)
            self.assertIn("not evaluated", skipped)

        # Explicit API_BASE_POLICY passes --base-policy and omits --base on prefetch.
        custom_policy_prefetched = [
            json.loads(line)
            for line in self.invoke(
                "make",
                "-s",
                "api-check",
                BASE="v0.3.0",
                API_TARGET=".",
                API_BASE_POLICY="tools/custom-base-policy.json",
                API_PREFETCH="1",
            ).splitlines()
        ]
        self.assertEqual([cmd[0] for cmd in custom_policy_prefetched], ["prefetch", "api-check"])
        self.assertNotIn("--base", custom_policy_prefetched[0])
        self.assertEqual(custom_policy_prefetched[0][custom_policy_prefetched[0].index("--target") + 1], ".")
        custom_api = custom_policy_prefetched[1]
        self.assertEqual(custom_api[custom_api.index("--base-policy") + 1], "tools/custom-base-policy.json")
        self.assertIn("--trust-source", custom_api)
        self.assertIn("--tool-network", custom_api)

        # Standard v0.3.0+ baselines prefetch baseline + candidate and check all modules.
        future_prefetched = [
            json.loads(line)
            for line in self.invoke(
                "make",
                "-s",
                "api-check",
                BASE="v0.3.0",
                API_VERSION="v0.3.1",
                API_PREFETCH="1",
                API_SKIP_PIN_ONLY="1",
                API_JOBS="2",
                FASTRELEASE_APIDIFF="/tmp/pinned-apidiff",
            ).splitlines()
        ]
        self.assertEqual([cmd[0] for cmd in future_prefetched], ["prefetch", "api-check"])
        self.assertEqual(future_prefetched[0][future_prefetched[0].index("--base") + 1], "v0.3.0")
        self.assertEqual(future_prefetched[0][future_prefetched[0].index("--target") + 1], "all")
        self.assertIn("--network", future_prefetched[0])

        api = future_prefetched[1]
        self.assertNotIn("--base-policy", api)
        self.assertEqual(api[api.index("--base") + 1], "v0.3.0")
        self.assertEqual(api[api.index("--version") + 1], "v0.3.1")
        self.assertEqual(api[api.index("--target") + 1], "all")
        self.assertIn("--skip-pin-only", api)
        self.assertEqual(api[api.index("--jobs") + 1], "2")
        self.assertEqual(api[api.index("--apidiff") + 1], "/tmp/pinned-apidiff")
        self.assertNotIn("--tool-network", api)

    def test_api_check_aborts_if_prefetch_fails(self):
        tool = self.stub(
            self.bin / "fastrelease",
            """
            print("invoked:" + sys.argv[1], flush=True)
            sys.exit(42 if sys.argv[1] == "prefetch" else 0)
            """,
        )
        out = self.invoke(
            "make", "-s", "api-check", BASE="v0.3.1", FASTRELEASE=str(tool), API_PREFETCH="1", code=None
        )
        self.assertIn("invoked:prefetch", out)
        self.assertNotIn("invoked:api-check", out)

    def test_requested_api_comparison_is_not_masked(self):
        tool = self.stub(self.bin / "fastrelease", "print('rejected:' + sys.argv[1]); sys.exit(1)")
        output = self.invoke(
            "make", "-s", "api-check", BASE="v0.3.1", API_VERSION="v0.3.2", FASTRELEASE=str(tool), code=None
        )
        self.assertIn("rejected:api-check", output)
        self.assertNotIn("skipped", output)

    def test_repo_purity(self):
        self.write("clean.go", "package example\n// generic fast path in FastKit (FastABC and FastRelease)\n")
        self.cli("repo", "purity")
        self.write("leaky.go", "package example\n// leaked fastdash host mention\n")
        err = self.cli("repo", "purity", code=1)
        self.assertIn("leaky.go:2:", err)
        self.write("leaky.go", "package example\n// leaked FastExample host mention\n")
        self.assertIn("leaky.go:2:", self.cli("repo", "purity", code=1))

    def test_bench_guard(self):
        self.stub(
            self.bin / "go",
            """
            print(os.environ["SAMPLE"])
            sys.exit(int(os.getenv("EXIT", 0)))
        """,
        )
        good_lines = [
            "BenchmarkFlatSuffixLookupExact-8 100 10.5 ns/op 0 B/op 0 allocs/op",
            "BenchmarkFlatSuffixMatchBest-8 100 65.0 ns/op 0 B/op 0 allocs/op",
            "BenchmarkMatchWildcardNormalized-8 100 7.2 ns/op 0 B/op 0 allocs/op",
            "BenchmarkHostSetNormalized/exact.example-8 100 8.1 ns/op 0 B/op 0 allocs/op",
            "BenchmarkHostSetNormalized/a.strict.example-8 100 20 ns/op 0 B/op 0 allocs/op",
            "BenchmarkHostSetNormalized/xgamma.example-8 100 20 ns/op 0 B/op 0 allocs/op",
            "BenchmarkHostSetNormalized/x测试.example-8 100 20 ns/op 0 B/op 0 allocs/op",
            "BenchmarkHostSetNormalized/miss.example-8 100 24.0 ns/op 0 B/op 0 allocs/op",
            "BenchmarkMatcherHostAndIP/MatchHost_Hit-8 100 61.0 ns/op 0 B/op 0 allocs/op",
            "BenchmarkMatcherHostAndIP/MatchIP_Hit-8 100 2.1 ns/op 0 B/op 0 allocs/op",
            "BenchmarkTrustedProxyClientAddr-8 100 58.0 ns/op 0 B/op 0 allocs/op",
        ]
        good = "\n".join(good_lines)
        ok_out = self.cli("bench-guard", SAMPLE=good)
        self.assertIn("OK scenarios=11 samples=11", ok_out)

        # Optional latency budget passes when satisfied and fails when exceeded.
        self.cli("bench-guard", SAMPLE=good, MAX_NS_PER_OP="100")
        self.cli("bench-guard", SAMPLE=good, MAX_NS_PER_OP="50", code=None)

        for sample in (
            good.replace("x测试.example", "other.example"),
            good.replace("miss.example", "exact.example"),
            good.replace("0 allocs/op", "1 allocs/op", 1),
            good.replace("0 B/op", "16 B/op", 1),
            "\n".join(good_lines[:-1]),  # missing required benchmark
            good + "\nBenchmarkTrustedProxyClientAddr-2 100 50.0 ns/op 0 B/op",
            "PASS",
        ):
            self.cli("bench-guard", SAMPLE=sample, code=None)

        for env in (
            {"MAX_ALLOCS": "0.5"},
            {"MAX_BYTES": "-1"},
            {"MAX_NS_PER_OP": "5ms"},
        ):
            self.assertIn("invalid budget", self.cli("bench-guard", SAMPLE=good, code=2, **env))
        self.assertIn("compiler failed", self.cli("bench-guard", SAMPLE="compiler failed", EXIT="3", code=3))

    def test_vuln_scans_every_module_after_failure(self):
        scanner = self.stub(
            self.bin / "scanner",
            """
            if sys.argv[1] == "-version":
                sys.exit(0)
            print("scanned:", Path.cwd())
            mode = os.environ["MODE"]
            if Path.cwd().name != "sysprobe" and mode != "clean":
                print("from the Go standard library" if mode == "stdlib" else "other failure", file=sys.stderr)
                sys.exit(3)
        """,
        )
        self.stub(
            self.bin / "go",
            """
            assert sys.argv[1] == "install"
            shutil.copy2(os.environ["SCANNER"], Path(os.environ["GOBIN"]) / "govulncheck")
        """,
        )
        for mode in ("clean", "stdlib", "other"):
            result = self.cli("vuln", MODE=mode, SCANNER=str(scanner), code=0 if mode == "clean" else 1)
            self.assertEqual(result.count("scanned:"), 2)
            self.assertEqual("ensure Go toolchain is updated" in result, mode == "stdlib")

    def test_modules_lint_and_tidy_check(self):
        (self.repo / ".git").rename(self.tmp / "git")
        self.cli("modules", "vet", code=None)
        (self.tmp / "git").rename(self.repo / ".git")

        self.write(".golangci.yml", "")
        lint = self.stub(
            self.bin / "lint stub",
            """
            assert os.environ["GOWORK"] == "off"
            assert os.environ["GOTOOLCHAIN"] == "local"
            assert sys.argv[1:4] == ["argument with spaces", "run", "--config"] and Path(sys.argv[4]).is_file()
            assert sys.argv[5:] == ["--timeout=5m", "./..."]
            print("linted:", Path.cwd())
            sys.exit(int(Path.cwd().name == os.getenv("FAIL_MODULE")))
        """,
        )
        args = ("--", lint, "argument with spaces")
        for fail_mod in ("", "sysprobe"):
            result = self.cli("modules", "lint", *args, FAIL_MODULE=fail_mod, code=1 if fail_mod else 0)
            self.assertEqual(result.count("linted:"), 2)
        result = self.cli("modules", "lint", "automem/sysprobe", *args)
        self.assertEqual(result.count("linted:"), 1)
        self.assertIn("unknown module: missing", self.cli("modules", "lint", "missing", *args, code=2))

        self.stub(
            self.bin / "go",
            """
            assert sys.argv[1:] == ["mod", "tidy", "-diff"]
            print("tidied:", Path.cwd())
            sys.exit(int(os.getenv("TIDY_FAIL", "0")))
        """,
        )
        out = self.cli("modules", "tidy-check")
        self.assertEqual(out.count("tidied:"), 2)
        err = self.cli("modules", "tidy-check", TIDY_FAIL="1", code=1)
        self.assertIn("make tidy", err)

        # Shallow clone without tags must not locally replace a submodule whose go.sum already pins root.
        self.write(
            "automem/sysprobe/go.mod",
            f"module {MODULE}/automem/sysprobe\n\ngo 1.25.0\n\nrequire {MODULE} v0.2.0\n",
        )
        self.write(
            "automem/sysprobe/go.sum",
            f"{MODULE} v0.2.0 h1:fixture=\n{MODULE} v0.2.0/go.mod h1:fixture=\n",
        )
        out_pinned = self.cli("modules", "tidy-check", "automem/sysprobe")
        self.assertEqual(out_pinned.count("tidied:"), 1)

    def test_moved_untracked_format_and_docs(self):
        old = self.write("old.go", "package example\n")
        self.git("add", "old.go")
        old.unlink()
        self.cli("repo", "fmt")
        name = "new package/new.go"
        self.write(name, "package example\nfunc value()int{return 1}\n")
        self.assertIn(name, self.cli("repo", "fmt", code=None))
        self.invoke("gofmt", "-w", name)
        formatter = self.stub(
            self.bin / "formatter stub",
            """
            assert sys.argv[1:3] == ["fmt", "--config"]
            assert sys.argv[4:] == ["--diff", "new package/new.go"]
            sys.exit(int(os.environ["STATUS"]))
        """,
        )
        for code in (0, 1):
            self.cli("repo", "fmt", formatter, STATUS=str(code), code=code)
        self.write("README.md", "[source](new%20package/new.go)\n")
        self.invoke(sys.executable, "-B", "tools/doc_links.py")
        self.write("README.md", "[broken](missing.md)\n")
        self.assertIn(
            "README.md: missing missing.md",
            self.invoke(sys.executable, "-B", "tools/doc_links.py", code=None),
        )


if __name__ == "__main__":
    unittest.main()
