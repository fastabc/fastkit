# FastKit release qualification

[简体中文](releasing.zh.md) · [Tooling](../tools/README.md) · [Module policy](../tools/release-policy.json) · [Changes](../CHANGELOG.md)

FastKit publishes Go SDKs, not CLI assets or images. CI verifies, never publishes.
Use immutable module tags, a full checkout with current tags, and an exact clean,
SSH-signed candidate SHA. Verify local tag objects against the intended remote.
The offline gate cannot establish remote tag completeness or your trust in the
signing key. Before qualification, fetch all official tags from the verified
origin, compare tag objects with the remote, check the target tag is absent
there and run `git verify-commit "$RELEASE_SHA"` using your trusted SSH signers.
Use an isolated, unmodified checkout. FastRelease archive checks receive the
full frozen SHA; the gate rechecks clean HEAD after all source tests and fixtures.
Recheck remote tag absence before pushing a tag; never force an existing tag.
Set `GO125`, `GO126` and `PROJECT_GO` to the exact minimum and project-toolchain
executables; FastRelease v0.1.5 and the repository's tools are required.

## Stage A: root SDK

For v0.4.0, the root is standard-library only (Go 1.25.0). The five optional
SDKs remain Go 1.26.0. The prior stable version is v0.3.7 for the root, Geo,
bbolt, etcd and sysprobe. The new `observe/otel` adapter has no v0.3.7 API.
Before freezing the root, migrate the actual host entry points using isolated
source bindings and test them, including the real UI shell; these are not
published dependency checks. Keep existing published dependency sums intact.
Do not create an OTel root checksum until the actual root is consumable.

```sh
export GOWORK=off GOTOOLCHAIN=local
unset FASTKIT_ETCD_ENDPOINTS
make test-root GO="$GO125"
make test-submodules GO="$GO126"                 # includes source-bound OTel
make check tools-check check-platforms lint bench-guard vulnerabilities GO="$PROJECT_GO"
export RELEASE_SHA="$(git rev-parse HEAD)" FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.4.0
make fastrelease-plan fastrelease-status
# API is checked against the real base. API_PREFETCH is for a cold dependency cache.
make release-check BASE=v0.3.7 GO="$GO125" API_GO="$PROJECT_GO" API_PREFETCH=1
```

Wait for required native CI on exactly this SHA; distinguish compile-only
platforms from native tests. Authorize and push only the signed root tag at the
verified SHA. Verify its peeled commit, public Go proxy/checksum database and
direct origin with a fresh consumer, then `make fastrelease-verify GO="$GO125"
FASTRELEASE_TARGET=. VERSION=v0.4.0`. Never rewrite a published tag or disable
checksum verification. For fully offline API checks, authenticate and warm the
dependencies and use a preinstalled pinned `FASTRELEASE_APIDIFF` binary.

## Stage B: changed optional SDKs

Once the root is published and verified, pin each changed module to its real
root version and obtain both real checksums in its own `go.sum`. Freeze another
signed SHA and verify CI. Publish and verify only authorized modules. The v0.4.0 cohort includes bbolt and sysprobe as an explicitly authorized final dependency-pin stage.
First-release OTel uses `BASE=first`; historical modules use their real last
stable module tag (for example Geo uses `BASE=v0.3.7`). First release is not
an API-compatibility pass. Before the root is available OTel has source-only
floor vet/race evidence: the independent adapter release gate cannot pass.

```sh
set -eu
export FASTKIT_ROOT_MODE=pinned FASTRELEASE_VERSION=v0.4.0
export RELEASE_SHA="$(git rev-parse HEAD)"
make test-submodules GO="$GO126"
# Choose a single authorized target per run; e.g. geo, objstore/etcd, observe/otel.
export FASTRELEASE_TARGET=geo BASE=v0.3.7
dir="$(mktemp -d)"
export FASTRELEASE_EVIDENCE="$dir/evidence.json"
make -s fastrelease-prefetch GO="$GO126" > "$dir/receipt.json"
FASTRELEASE_EVIDENCE_SHA256="$(jq -er .evidence_sha256 "$dir/receipt.json")"
export FASTRELEASE_EVIDENCE_SHA256
make release-check GO="$GO126" API_GO="$PROJECT_GO" API_PREFETCH=1
```

Keep network prefetch and offline candidate qualification separate; FastRelease
requires an authenticated evidence digest and uses trusted fixtures. Each
module tag points to the exact accepted candidate. After publication unset
candidate evidence (stages have distinct commits), verify the actual module:
`make fastrelease-verify GO="$GO126" FASTRELEASE_TAG="$FASTRELEASE_TARGET/v0.4.0"`.
Record exact SHA, CI, tag, sums, and public consumer result per module.
Create the authorized root GitHub Release titled **v0.4.0**, with only verified
SDKs in its notes. Do not release consumers. See the changelog for historical
cohorts; v0.3.7's five immutable SDK tags remain unchanged.
