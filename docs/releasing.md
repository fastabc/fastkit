# FastKit release qualification

[简体中文](releasing.zh.md) · [Tooling](../tools/README.md) · [Module policy](../tools/release-policy.json) · [Changes](../CHANGELOG.md)

FastKit publishes Go SDKs, not CLI assets or images. CI verifies, never publishes.
Use immutable module tags, a full checkout with current tags, and an exact clean,
SSH-signed candidate SHA. Verify local tag objects against the intended remote.
The gate refuses unsigned or untrusted SSH commits. It cannot establish remote tag completeness or choose your trust roots; configure allowed signers independently of the candidate. Before qualification, fetch all official tags from the verified
origin, compare tag objects with the remote, check the target tag is absent
there and run `git verify-commit "$RELEASE_SHA"` using your trusted SSH signers.
Use an isolated, unmodified checkout. FastRelease archive checks receive the
full frozen SHA; the gate rechecks clean HEAD after all source tests and fixtures.
Recheck remote tag absence before pushing a tag; never force an existing tag.
FastRelease **v0.2.1** is the trusted checker. CI pins the upstream action
commit and Linux archive SHA-256. Use verified tool binaries locally; set
`GO125`, `GO126` and `PROJECT_GO` to the respective Go executables.

## Routine CI: source and pinned tests

The v0.5.0 plan has two dependency layers and three release batches: (1) the root, (2) `automem/sysprobe`, `geo` and `objstore/bbolt`, (3) `objstore/etcd` and `observe/otel`. The last two batches split five sibling SDKs; SDKs in batch 3 do not depend on batch 2. Each has its own published v0.4.0 baseline. Do not replace adapter pins or checksums until the new root can actually be downloaded and verified. The root has zero external
requirements and a Go 1.25.0 floor. All five optional SDKs require Go 1.26.0.
CI discovers each target from frozen source (`make module-matrix`); a
`fastrelease-source` pass tests its external fixture using a synthetic version.
It does not prove tag absence, release readiness or published consumption.
Adapters also run native tests against the actual root pinned in their manifests;
source tests against a temporary root binding remain separate. Native race,
platform, dependency-closure, API and project-specific checks still apply.

## Formal candidate: root first, adapters after publication

Choose the next authorized, unused version and a single target. Finalize both
READMEs, the changelog, installation examples and the six-module cohort before
freezing a candidate. CI checks the current changelog section, links and install
versions; set `FASTRELEASE_DOCS_VERSION` for the new intended version. Use the
real latest stable tag of **that module** as its API base (v0.4.0 today).
Never republish the examples' baseline. For a new SDK missing its first tag,
review onboarding explicitly; current SDKs may not skip API checks.

```sh
export GOWORK=off GOTOOLCHAIN=local
export FASTRELEASE_VERSION=v0.5.0
export RELEASE_SHA="$(git rev-parse HEAD)" FASTRELEASE_TARGET=.
make test-root GO="$GO125"
make test-submodules GO="$GO126"   # source-bound optional modules
make check tools-check check-platforms lint bench-guard vulnerabilities GO="$PROJECT_GO"
make release-check BASE=v0.4.0 GO="$GO125" API_GO="$PROJECT_GO" API_PREFETCH=1
```

Wait for the required CI for that exact SHA. Only on authorization, sign/tag the
root, then verify its actual published archive, Go checksums and origin. Pin each
chosen adapter to the real published root version and both real sums; freeze
a new signed adapter candidate. For example:

```sh
export FASTKIT_ROOT_MODE=pinned FASTRELEASE_TARGET=geo
export RELEASE_SHA="$(git rev-parse HEAD)"
make release-check BASE=v0.4.0 GO="$GO126" API_GO="$PROJECT_GO" API_PREFETCH=1
```

The guarded target enforces identity, API, exact floor, native pinned tests,
frozen documentation/import checks, staged tidy and `qualify --staged` including
an independent consumer. FastRelease authenticates its own temporary evidence.
Published predecessors come from actual tags, never the current root tree.
No `same_commit` or checksum writeback. Never change a signed upstream tag.

## Published verification

Only after the selected SDK has its real immutable tag:

```sh
make fastrelease-verify FASTRELEASE_TARGET=geo VERSION="$FASTRELEASE_VERSION" GO="$GO126"
make release-notes RELEASE_SHA="$RELEASE_SHA" FASTRELEASE_DOCS_VERSION="$FASTRELEASE_VERSION"
```

Published mode resolves the selected tags rather than HEAD. Record each SHA,
CI, Go Sum/GoModSum and actual consumer result. An authorized root GitHub
Release uses the bare version as its title; list only verified SDKs. No CLI,
binary assets, or downstream release is part of this process.
