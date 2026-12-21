# Build, CI and release

The entry points a contributor uses, what CI does with them, how a version is cut, and which file
carries which pinned version. Read it before you push, before you cut a release, and whenever a bump
touches more than one file at once.

Two neighbouring pages own the parts deliberately missing here. **Which suite exists, what each one
proves, what it costs and which of the twelve CI jobs runs it** is
[testing.md](testing.md#what-ci-runs) — this page never re-enumerates the jobs. **Which file is
generated from which source, and the drift between `config/rbac/` and the chart** is
[package-map.md](package-map.md#what-is-wrong-today). What a released setting *does* is
[configuration.md](../operations/configuration.md), and the complete value list is
[README.md](../../README.md).

This page names files and targets on purpose, so it goes stale when they move: whoever renames a
target, a workflow job or a pin updates it in the same change.

## The targets you actually need

`make help` prints the authoritative list; the [Makefile](../../Makefile) is the source. These are
the non-test entry points. The test, e2e and sweep targets are
[testing.md](testing.md#the-layers)'s, one per layer, and the two whose names mislead — `make test`
and `make test-unit` — are picked apart in that page's
[what is wrong today](testing.md#what-is-wrong-today-and-what-this-page-could-not-verify).

| Target | What it runs | When you need it |
|---|---|---|
| `make build` | `make fmt`, `make vet`, then builds `bin/manager` | Checking that it compiles |
| `make run` | `make fmt`, `make vet`, then the manager against your current kubeconfig with `--zap-log-level=debug` | Driving the operator from your host |
| `make fmt` / `make vet` | `gofmt -s -w .` / untagged `go vet ./...` | Before pushing |
| `make lint` | `go vet ./...`, `gofmt -l .`, then golangci-lint v2 with the config in [`.golangci.yml`](../../.golangci.yml) | What the CI linter job runs |
| `make lint-fix` | golangci-lint with `--fix` | Mechanical cleanups |
| `make cyclo` | gocyclo, failing above `CYCLO_THRESHOLD ?= 15` `# default` | Before splitting a function you just grew |
| `make gosec` | builds gosec from [`hack/tools/`](../../hack/tools/go.mod), then runs it over the whole tree | Same scan CI runs |
| `make vuln` | govulncheck over the whole tree | Same scan CI runs |
| `make generate-all` | `manifests`, `generate`, `sync-helm-crd` | **After any change under `api/v1/`** — see the merge gate below |

`make lint` and `make vet` are **untagged**, and [`.golangci.yml`](../../.golangci.yml) sets no
`build-tags`, so neither ever compiles a suite behind a build tag. `go vet -tags integration ./...`
by hand is the only check that the real-API suites still build.

## What CI is

**[`release.yml`](../../.github/workflows/release.yml)** — "Test and Release" — runs on every push
and pull request to `main`, and on manual dispatch. Twelve jobs, all `runs-on: self-hosted`; the job
list and what each one executes is [testing.md](testing.md#what-ci-runs).

**[`build.yml`](../../.github/workflows/build.yml)** — "Release Docker & Helm" — runs **only** when a
GitHub release is published, in two jobs. `build` builds and pushes the multi-tag image to Docker Hub
for `linux/amd64` and `linux/arm64` with `provenance: true` and `sbom: true`, attaches an SBOM and
runs Docker Scout. What each tag resolves to is therefore an OCI index, not a single image; a node
of either architecture pulls its own variant from the same tag and the chart needs no change.

Two properties of that multi-platform build are worth knowing:

- **Nothing is emulated.** [`Containerfile`](../../Containerfile) pins its builder stage to
  `--platform=$BUILDPLATFORM`, so the stage runs once on the runner's own architecture and reaches
  the other one through `GOARCH` — the cross-compile the `CGO_ENABLED=0` build already supported.
  The final stage is `distroless/static`, which executes no command, so no `RUN` ever needs QEMU.
  Dropping the `--platform` prefix would silently move `go build` under emulation for every
  non-native platform. That prefix is also why `make docker-build` sets `DOCKER_BUILDKIT=1`: the
  classic builder cannot parse it. BuildKit in turn needs the buildx CLI plugin, which the
  self-hosted runner image does not ship, so the `E2E Tests` job of `release.yml` installs it with
  `docker/setup-buildx-action` and the `docker` driver; that driver builds inside the daemon, where
  the job's following `docker save` finds the image. A local `make docker-build` needs the plugin
  as well.
- **Only the amd64 variant is scanned and catalogued.** The `container-malware-scan` job of
  `release.yml` builds `linux/amd64` alone, because `load: true` cannot import an index into the
  Docker daemon; the SBOM and the Docker Scout step in `build.yml` likewise resolve the tag to the
  runner's architecture. Both variants are built from one source tree and one
  `distroless/static-debian13` base, so the finding sets are expected to agree — but that is an
  expectation, not something CI verifies.

`release-helm-gh`, which needs `build`, checks the generated artefacts (below), rewrites the chart's
`version`, `appVersion` and `image.tag` from the release tag with `sed`, packages the chart and
force-pushes it to the `gh-pages` branch that serves the Helm repository. Those three values are
therefore never bumped by hand ([package-map.md](package-map.md#the-tree)).

**[`renovate.yml`](../../.github/workflows/renovate.yml)** runs the dependency bot; its policy is
[`renovate.json`](../../renovate.json), and the pins it reaches and
[how its pull requests reach `main`](#how-a-renovate-pull-request-reaches-main) are in the
[pins section](#toolchain-and-dependency-pins) of this page.

## How a version is cut

**Commit messages decide the version**, because the last job of `release.yml` is
semantic-release. Conventional commits are therefore a correctness requirement, not a style
preference: `fix:` cuts a patch, `feat:` a minor, a `BREAKING CHANGE:` footer a major, and a commit
outside the convention cuts nothing at all.

The **Semantic Release** job runs only on a push to `main` and only after every one of the other
eleven jobs has passed. It runs `npx semantic-release` with [`.releaserc.json`](../../.releaserc.json):
conventional-commit analysis, release notes, a GitHub release, and a
`chore(release): <version> [skip ci]` commit whose only asset is
[`.github/badges/coverage.json`](../../.github/badges/coverage.json) — the badge the combined-coverage
job produced earlier in the same run. Publishing that release is what triggers `build.yml`.
[`package.json`](../../package.json) exists only to pin those Node dev-dependencies, and
[`package-lock.json`](../../package-lock.json) fixes the whole tree under them; the job installs it
with `npm ci`. No JavaScript ships.

### The release tooling is checked before the merge

Because the Semantic Release job runs only after the merge, a broken set of release plugins used to
surface on `main` alone — and it did, in both possible ways. From 2026-07-10 to 2026-10-12,
`conventional-changelog-conventionalcommits` 10.2.1 and then 10.3.0 rendered release notes without a
single entry: every GitHub release from v1.5.3 to v1.19.15 carries a version header and nothing
else, and the job stayed green throughout. On 2026-10-12, 10.4.1 failed the job outright with
`Missing helper: "conventional-changelog-conventionalcommits requires conventional-changelog-writer@9
or newer"`. Both have one cause: from 10.0.0 the preset needs `conventional-changelog-writer` 9,
while `@semantic-release/release-notes-generator` 14.1.1, the newest on 2026-10-12, still depends on
writer `^8`.

From 2026-10-12 to 2026-12-07 [`package.json`](../../package.json) therefore held the preset at
9.3.1 and a package rule in [`renovate.json`](../../renovate.json) capped it below 10. semantic-release
26 ended the cause: it ships `@semantic-release/commit-analyzer` 14 and
`@semantic-release/release-notes-generator` 15, both built on writer 9. `package.json` now pins
semantic-release 26, the preset at 10.4.1 and `@semantic-release/git` and `@semantic-release/github`,
and deliberately not commit-analyzer or release-notes-generator. semantic-release 26 loads a plugin
through `@semantic-release/core`, from the core's own install first and from the project only when
that finds nothing; the walk up from the core reaches the project root before a copy nested under
`node_modules/semantic-release`, so a root pin of either would shadow the bundled version and pull
writer 8 back in. `npm ls conventional-changelog-writer --all` shows a single version.

The **Release Tooling Check** job runs `make release-notes-check` on every pull request: an
`npm ci` and `npm audit signatures` exactly like the Semantic Release job, then
[`hack/release-notes-check.mjs`](../../hack/release-notes-check.mjs), which loads the installed
commit-analyzer and release-notes-generator the way `@semantic-release/core` does (it prints the
version and path of each), runs them with their configuration from
[`.releaserc.json`](../../.releaserc.json) on three synthetic commits and fails unless the release
type is `minor` and the `Features` and `Bug Fixes` sections with both entries appear in the notes.
It asserts on the rendered entries rather than on exit status, because the empty-notes failure
exits zero.

The second half of the target,
[`hack/release-publish-check.mjs`](../../hack/release-publish-check.mjs), covers what the first leaves
out: `@semantic-release/git` and `@semantic-release/github`, which push the badge commit and create the
GitHub release. It runs the installed `semantic-release` with [`.releaserc.json`](../../.releaserc.json)
from start to finish in a temporary repository. A `git` `insteadOf` rule sends the pushes for the real
repository URL to a local bare repository, and `GITHUB_API_URL` points at a fake API on localhost, so
the run needs no token and reaches nothing outside the machine. It fails unless exactly one published,
non-draft release for `v1.1.0` with both entries arrives, the last commit on `main` is
`chore(release): 1.1.0 [skip ci]` and changes only the badge, and the tag sits on that commit. Verified
on 2026-12-21: it passes with semantic-release 26.0.2, git 11.0.1 and github 12.0.11 and with 26.0.3,
12.0.0 and 13.0.2, and fails when the git plugin is patched to commit nothing, the github plugin to
throw, or the release to be a draft.

The job is a required status check on `main`, so Renovate's automerge of an npm bump, majors
included, waits for both halves. Verified on 2026-10-12, before the second half existed: the target
fails with the preset at 10.3.0 (no entries) and at 10.4.1 (`Missing helper`) under
release-notes-generator 14.1.1 and passes at 9.3.1; on 2026-12-07 it passes with 10.4.1 under the
plugins semantic-release 26 ships, and fails with `Missing helper` once release-notes-generator
14.1.1 is pinned at the project root.

**Both jobs install from [`package-lock.json`](../../package-lock.json) with `npm ci`.** Until
2026-12-07 the repository had no lockfile, and both ran `npm install`, so every run resolved the
semver ranges of the whole tree again: a release could load a transitive version that no pull
request had checked, without any commit to this repository. With the lockfile the Semantic Release
job installs exactly the tree the Release Tooling Check proved, and a change to that tree arrives
only as a pull request that changes `package-lock.json`. Renovate writes the lockfile with npm 11
(`constraints.npm` in [`renovate.json`](../../renovate.json)), the major the Node of `.nvmrc` bundles
(26.14.0 ships npm 11.21.3): npm 12 up to 12.2.3 cannot write a lockfile for a tree that contains
npm itself, which `@semantic-release/npm` pulls in (`EALLOWREMOTE`, npm/cli#9800). The constraint
moves by hand, with the Node update that bundles npm 12: Renovate also reads `renovate.json` as a
package file and proposed `^12.0.0` for it on 2026-12-08, green, because no check uses the constraint.
A package rule switches that one update off.

**semantic-release and its plugins move in one pull request, majors included** (`separateMajorMinor:
false` for `semantic-release` and `@semantic-release/*`). semantic-release depends on
`@semantic-release/github` itself: 26.0.3 requires version 13 while `package.json` still pinned 12, and
with the major waiting in a pull request of its own, npm 11 wrote a lockfile without
`@semantic-release/commit-analyzer`, which `npm ci` rejected. With all three moved together the
lockfile is complete (both cases reproduced on 2026-12-21).

`.github/badges/coverage.json` is therefore a generated file that lives in git: written by CI,
committed by semantic-release, and never hand-edited.

### Node is pinned in `.nvmrc`

Both Node jobs of `release.yml` — the Release Tooling Check and Semantic Release — install the exact
version in [`.nvmrc`](../../.nvmrc) through `node-version-file`, so the check proves the plugins on the
Node the release will use. `make release-notes-check` refuses to start when the `node` on `PATH` has
a different major than `.nvmrc`; locally only the major has to match, because a system package
manager cannot be held at a patch release.

Both jobs used `node-version: "lts/*"` until 2026-11-08, which resolves at job start. Node 26.13.0,
released 2026-10-28, was the first LTS release of the 26 line: the pull request runs of 2026-11-01
still resolved to 24, and from 2026-11-02 every pull request resolved to 26.13.0 and failed the
required Release Tooling Check in `Setup Node.js`, whatever it changed — six Renovate pull requests
stopped automerging on that alone. The Node 26 linux-x64 binary references `libatomic.so.1`, which
the 24 binary does not (verified on 2026-11-08 by comparing the two binaries from
`actions/node-versions`); the self-hosted runner image does not ship that library, so setup-node's
version probe exits with code 127. Both jobs therefore install `libatomic1` before setup-node.

Renovate moves `.nvmrc` through its nvm manager. Every update, a major included, automerges behind the
Release Tooling Check, which installs exactly that version, and uses the commit type `chore`, so a Node
bump does not cut a release of an unchanged operator. After a Node major, `constraints.npm` in
[`renovate.json`](../../renovate.json) may have to follow by hand, as described above.

### `make generate-all` is a merge gate

The `Code Linting` job of `release.yml` — a required check on `main` — runs `make generate-all` after
`make lint` and fails if that changed a tracked file or added an untracked one:

> `::error::Generated CRDs / DeepCopy / Helm chart CRD are out of sync with the committed tree.`

So **after any change under [`api/v1/`](../../api/v1/), run `make generate-all` and commit its
output**, or the pull request stays red. Two things follow from that gate:

- **A controller-gen bump from Renovate fails it too.** controller-gen stamps its own version into
  every CRD it writes (`controller-gen.kubebuilder.io/version`), and the Renovate pull request
  changes only the pin in the [`Makefile`](../../Makefile). It therefore cannot automerge: someone
  runs `make generate-all` on its branch and pushes the regenerated CRD and its Helm copy. Before
  the gate existed, the bump to v0.23.0 merged green on 2026-10-16 with only the Makefile line
  changed, and every release from v1.19.20 to v1.20.0 then failed to publish its chart — seven
  releases with an image and a GitHub release but no chart on `gh-pages`.
- **The chart-publishing job of `build.yml` keeps its own copy of the check**, after the image
  push. A tree that passed the merge gate should not trip it; it stays as the last line before a
  chart is published.

## Toolchain and dependency pins

The Go version literal lives in **five** files, and Renovate matches every one of them: all five
managers emit `depName: golang` from the `golang-version` datasource, and a package rule groups that
datasource into a single "Go version" pull request so they cannot drift apart. Verified on
2026-09-19 by reading each file and the custom managers in [`renovate.json`](../../renovate.json).

The Containerfile line is also an image reference, so Renovate's built-in dockerfile manager reads
it too, as `golang` from the `docker` datasource, outside the group. Until 2026-11-12 that opened a
second pull request for the same line, for 1.27.0, 1.27.1 and 1.27.4, and either one could merge
first. For 1.27.0 the Containerfile moved on 2026-08-24 and the rest of the group on 2026-08-27; for
those three days the image was built with Go 1.27.0 while CI tested with 1.26.6. A package rule now
switches the `docker` lookup of `golang` off, so the line moves only inside the group. Verified on
2026-11-12 with a local dry run against a tree set back to 1.27.3: the dockerfile dependency
reported `skipReason: disabled`, and `go.mod`, the Containerfile and both workflows proposed 1.27.4
in `renovate/go-version`.

The group needs the matching `golang:<version>-alpine` image to exist, because E2E and the
Container Malware Scan build the Containerfile on every pull request. Docker Hub publishes it after
the Go release; until it does, the group's pull request fails in those two jobs and needs a rerun.
No run on `renovate/go-version` up to 2026-11-12 failed in either job — its failures were Code
Linting and the GoSec scan — but that is an observation, not something the configuration
guarantees.

| File | Literal | Form | Matched by |
|---|---|---|---|
| [`go.mod`](../../go.mod) | `go <version>` | full version | custom regex manager on `^go\.mod$` |
| [`Containerfile`](../../Containerfile) | `FROM --platform=$BUILDPLATFORM golang:<version>-alpine` | full version | custom regex manager on `^Containerfile$` / `^Dockerfile$`, whose pattern tolerates the optional `--platform` prefix; the dockerfile manager's own `docker` lookup of the same image is switched off |
| [`.github/workflows/release.yml`](../../.github/workflows/release.yml) | `GO_VERSION: '<version>'` | full version | custom regex manager on `^\.github/workflows/.*\.ya?ml$` |
| [`.github/workflows/build.yml`](../../.github/workflows/build.yml) | `GO_VERSION: '<version>'` | full version | the same manager |
| [`.github/release-template.hbs`](../../.github/release-template.hbs) | `go-<major>.<minor>-blue` | major.minor only, via `extractVersionTemplate` | custom regex manager on that file, with `loose` versioning |

The table shows patterns, not values, because Renovate automerges Go patch releases and a literal
here would be stale after the next one. The badge's manager needs `loose` versioning: `semver`
rejects a two-part value such as `1.26` with `skipReason: invalid-value`, and until 2026-10-11 that
left the badge at `1.26` while `go.mod` moved through `1.27.x`, without any pull request touching it.
A local Renovate dry run with `loose` proposes `1.27` inside `renovate/go-version`.

[README.md](../../README.md) is deliberately not in that table: verified on 2026-09-19 it carries
four badges — build status, coverage, Go Report Card and licence — and no Go-version badge, so the
front page holds no Go literal to bump.

Renovate additionally groups every `golang.org/x/*` module bump into the same pull request, so
govulncheck sees a consistent set — in [`go.mod`](../../go.mod) and in the gosec tool module alike,
which is what the next section depends on.

### A tool binary is named after its pin and its toolchain

The Makefile installs kustomize, controller-gen, setup-envtest, golangci-lint, gocyclo and
govulncheck into `bin/` as `<tool>-<version>-<go version>`, for example
`bin/controller-gen-v0.23.0-go1.27.3` (`# example`). A bump of the pin or of the Go toolchain
changes that name, so the file is missing and
the next target that needs the tool installs it; a binary from an older pin stays in `bin/`, but no
target runs it any more. `rm -rf bin` clears the leftovers. The toolchain is part of the name because
a tool built with an older Go can fail on code that targets a newer one — the gosec section below is
such a case.

Until 2026-10-28 the binaries had unversioned names and `go-install-tool` installed only when the
file was absent, so a pin bump never reached a machine that already had the tool, while CI, on fresh
runners, always used the pin. On a development machine that day controller-gen was v0.21.0 against a
pin of v0.23.0, and golangci-lint v2.13.1 against v2.15.0. `make cyclo` ran whichever gocyclo was on
`PATH`, and `make vuln` whichever govulncheck was on `PATH`, installing `@latest` when there was
none — v1.8.0 on that machine, v1.9.0 on a fresh runner. Both now run the pinned binary from `bin/`.

### gosec is built from a tool module

gosec loads the packages it scans through `golang.org/x/tools`, and that importer has to read the
export data the Go toolchain in use writes. A gosec release pins one `golang.org/x/tools`, and a
gosec release can lag a Go release: gosec v2.29.0 carries `golang.org/x/tools v0.49.0`, which cannot
decode what Go 1.27.2 writes — every package fails with `export data version 5 is greater than
maximum supported version 4`. Reproduced on 2026-10-11 with `go install …/gosec@v2.29.0` under Go
1.27.2. **gosec then prints `Issues : 0`**; only its non-zero exit code marks the scan as failed, so
the summary line alone reads like a clean run.

So `make gosec` does not `go install` a tag. It builds the scanner from
[`hack/tools/go.mod`](../../hack/tools/go.mod), a module holding nothing but a `tool` directive for
gosec, with `golang.org/x/tools` raised above what gosec itself requires, and it rebuilds on every
run, so a gosec that happens to be on `PATH` is never used. Renovate treats that module as gosec's
dependency graph, not ours: two package rules in [`renovate.json`](../../renovate.json) switch every
entry in it off except gosec itself and `golang.org/x/*`, and the existing grouping rule puts the
latter into the Go version pull request. A Go bump therefore arrives together with the newest
`golang.org/x/tools`. Go records a tool's module as `// indirect`, so gosec is an indirect dependency
in that file — the re-enabling rule names it explicitly, and carries no `matchUpdateTypes`, because
Renovate decides `enabled` per dependency before it knows any update type. Both rules were checked on
2026-10-11 with a local `renovate --platform=local` dry run of the version the workflow uses (44):
`golang.org/x/tools` landed in `renovate/go-version`, gosec in a branch of its own, and every other
entry of the file stayed disabled.

The coupling cannot help when no `golang.org/x/tools` that reads the new export data exists yet; the
Go version pull request then fails the GoSec job and waits until one is released.

### The untagged Kubernetes modules move with the release line, not on their own

Three modules in [`go.mod`](../../go.mod) carry no semver tag and appear only as a pseudo-version:
`k8s.io/kube-openapi`, `k8s.io/utils` and `sigs.k8s.io/json`. They have no release contract of their
own. Every `k8s.io/*` release pins one commit of each, and only that combination is compiled
upstream — `k8s.io/api`, `k8s.io/apimachinery`, `k8s.io/client-go` and `k8s.io/apiextensions-apiserver`
at `v0.37.0` all name the same three pseudo-versions, and [`go.mod`](../../go.mod) carries exactly
those.

Renovate classifies a pseudo-version update as a digest and would otherwise walk each of them to the
newest commit on master, where they compile against Kubernetes master alone. That is not a
hypothetical: `kube-openapi` master moved `pkg/schemaconv` to `sigs.k8s.io/structured-merge-diff/v7`
while `k8s.io/apimachinery v0.37.0` still constructs its type converter from
`structured-merge-diff/v6`, so `go build` failed inside apimachinery itself. Six of the then eleven CI
jobs ([testing.md](testing.md#what-ci-runs)) went red on that single error and two more were skipped
behind them. The grouping rule matches these modules too, so one unbumpable module also blocks every
other Kubernetes update sharing the pull request.

A package rule in [`renovate.json`](../../renovate.json) therefore disables updates for those three
module paths. They still move — `gomodTidy` raises them whenever a `k8s.io/*` bump lifts the minimum
version — but only as a consequence of the release line, never ahead of it.

**A Kubernetes minor arrives through controller-runtime.** controller-runtime compiles against one
Kubernetes minor and supports the next only in a release of its own: Kubernetes v0.37.0 is from
2026-08-26, controller-runtime v0.25.0, the first to require it, from 2026-09-03. v0.38.0, from
2026-12-16, moved to `structured-merge-diff/v7`, and controller-runtime v0.25.3, the newest on
2026-12-21, does not compile against it. Renovate had put v0.38.0 into the group's pull request, where
it stayed red and would have held back every other update of the group. Two package rules therefore
switch minor updates of `k8s.io/*` off and look patches up separately (`separateMinorPatch`), so the
patches of the current line keep arriving. The next minor comes with the controller-runtime release
that requires it: `go get` raises `k8s.io/*` to the versions in its `go.mod`, in the same pull request.

**Security note.** Switching those updates off means a fix published in one of the three no longer
arrives on its own. What catches it instead is the vulnerability job: `make vuln` runs govulncheck on every pull
request and fails the pipeline if our code calls a known vulnerability, in a direct or an indirect
module. The residual gap is a vulnerability that govulncheck does not report as called; raising the
pin by hand is then the only route, and nothing prompts for it.

The other pinned versions, none of which is a Go version:

| Pin | Where | Bumped by |
|---|---|---|
| `ENVTEST_K8S_VERSION = 1.33.0` | [`Makefile`](../../Makefile) | by hand |
| `k8s.io/kube-openapi`, `k8s.io/utils`, `sigs.k8s.io/json`, each a pseudo-version | [`go.mod`](../../go.mod) | `go mod tidy`, only when a `k8s.io/*` release raises the minimum — Renovate is switched off for these three module paths, for the reason above |
| `KUBERNETES_VERSION: '1.33.4'` — the kubectl and Kind node image of the e2e job | [`release.yml`](../../.github/workflows/release.yml) | by hand |
| `KUSTOMIZE_VERSION`, `CONTROLLER_GEN_VERSION`, `GOLANGCI_LINT_VERSION`, `GOCYCLO_VERSION`, `GOVULNCHECK_VERSION` | [`Makefile`](../../Makefile), each under a `# renovate:` comment | the Makefile custom regex manager. A controller-gen bump cannot automerge in practice: it fails the [merge gate](#make-generate-all-is-a-merge-gate) until it is regenerated |
| gosec, and the `golang.org/x/tools` it is built with | [`hack/tools/go.mod`](../../hack/tools/go.mod) | Renovate's gomod manager, restricted to those two by package rules: gosec in a pull request of its own, `golang.org/x/*` inside the Go version pull request |
| Node, an exact version | [`.nvmrc`](../../.nvmrc), read by both Node jobs of [`release.yml`](../../.github/workflows/release.yml) and, as a major, by `make release-notes-check` | Renovate's nvm manager ([why it is pinned](#node-is-pinned-in-nvmrc)) |
| `aquasecurity/trivy-action`, and the Trivy it installs | the `container-malware-scan` job of [`release.yml`](../../.github/workflows/release.yml) | nobody, deliberately: both scans use `trivy-action@master`, so the action and the Trivy version it defaults to move with every commit to the action's `master`. A pin was tried and reverted on 2026-11-08, because Renovate cannot look up anything under `aquasecurity/`: the organization has an IP allow list, and GitHub rejects the GitHub App token `renovate.yml` runs with ("Although you appear to have the correct authorization credentials, the `aquasecurity` organization has an IP allow list enabled", seen in a `logLevel: debug` run of the workflow). A pinned tag or version would therefore never move. The Dependency Dashboard lists the action as a lookup failure for that reason, not because of the `master` ref. A local dry run with a personal token does not reproduce the rejection |
| semantic-release, `@semantic-release/git`, `@semantic-release/github`, `conventional-changelog-conventionalcommits` — and deliberately not commit-analyzer or release-notes-generator, which semantic-release ships | [`package.json`](../../package.json), the full tree in [`package-lock.json`](../../package-lock.json) | Renovate's npm manager, which writes the lockfile with npm 11 (`constraints.npm`); semantic-release and `@semantic-release/*` in one pull request. A root pin of a bundled plugin shadows it, for the reason in [the release tooling section](#the-release-tooling-is-checked-before-the-merge) |
| `ENVTEST_VERSION = release-0.24` | [`Makefile`](../../Makefile), under a `# renovate:` comment like the five above | by hand — the manager's regex captures `v[\d.]+` only, so the `release-N.NN` form never matches and the comment above it has no effect |
| The runtime base `gcr.io/distroless/static-debian13:nonroot` | [`Containerfile`](../../Containerfile) | nobody, in two ways. The `nonroot` tag floats, so each build takes whatever distroless last published for it, with no digest Renovate could move. And the `-debianNN` suffix moves by hand: distroless builds only the current Debian release and stopped building debian12 on 2026-08-11, after which `static-debian12:nonroot` still pulled without error but kept the package set it had then. Up to v1.20.1 every image shipped the outdated `ca-certificates` and `tzdata` that way (`DLA-4845-1`, `DLA-4792-1`, `DLA-4854-1`). Check the distroless README for the current release before relying on the suffix |
| The rclone image used by clone Jobs | the chart's [`values.yaml`](../../deploy/helm/stackit-s3-provisioner/values.yaml), and `DefaultCloneImage` in [`internal/controller/clone.go`](../../internal/controller/clone.go) as the fallback | Renovate, both of them: the chart value through the `helm-values` manager, `DefaultCloneImage` through a custom regex manager that exists to keep the fallback in step with the chart tag. The same manager moves the tag quoted as the default in the [README](../../README.md) reference and in [cloning.md](../operations/cloning.md), so all four land in one `renovate/rclone-rclone-1.x` pull request; a major waits for review, because no required check starts the image; until 2026-11-09 both pages were left on 1.75.0 after the bump to 1.76.0. The Makefile deliberately reads the image out of the rendered chart rather than pinning it a third time |

### How a Renovate pull request reaches `main`

[`renovate.yml`](../../.github/workflows/renovate.yml) runs once a day and on `workflow_dispatch`. It is
scheduled for 02:00 Europe/Berlin, but GitHub starts it hours later: between 05:53 and 06:51 UTC on
2026-12-20 and 2026-12-21.

**Every update automerges, majors included**: `automerge` is set at the top level of
[`renovate.json`](../../renovate.json), not per manager, so a manager added later follows the same
policy. Renovate arms GitHub's auto-merge (`platformAutomerge`), and GitHub squashes the pull request
the moment the eleven required checks pass; the `main` ruleset does not require the branch to be up to
date, so a green pull request never waits for a rebase. Until 2026-12-21 majors of everything but
GitHub Actions waited for a review, and two of them sat green and unmerged for weeks.

Automerge is only as good as the required checks, so an update that no required check exercises is an
exception with its own package rule:

| Exception | What happens instead | Why |
|---|---|---|
| A major of `rclone/rclone` | the pull request waits for a review | no required check starts the image: the e2e job runs without the cloud, and the clone Job is simulated in the other suites. The minor and patch updates that do automerge have the same gap |
| The `npm` constraint in `renovate.json` | no pull request; by hand | no check uses it ([above](#the-release-tooling-is-checked-before-the-merge)) |
| A minor of `k8s.io/*` | arrives with controller-runtime | it does not compile before that ([above](#the-untagged-kubernetes-modules-move-with-the-release-line-not-on-their-own)) |

**A red pull request is assigned.** `assignees` names the maintainer, and Renovate assigns an
automerging pull request only when it finds its checks red (`assignAutomerge` stays at its default,
`false`), so GitHub's assignment notification means that an update needs a hand. Renovate looks at the
checks when it runs, so the assignment comes with the next daily run, not with the failure.

`rebaseWhen` is left at Renovate's default, `auto`. Read in Renovate 44's source, `auto` resolves
per branch: to `behind-base-branch` when the branch automerges, to `conflicted` otherwise. It would
also pick `behind-base-branch` for a base branch that must be up to date before merging, which the
`main` ruleset does not require. The consequence:

- An **automerge** pull request that is behind `main` is rebased on the next run, which reruns
  every check. A pull request that went red on something transient — a runner that "lost
  communication with the server", seen on 2026-11-05 — heals on the first run after `main` has moved.
- A pull request that **needs review** (a major of rclone) is rebased only when it conflicts, so it is
  not rebuilt every night while it waits.
- **Renovate never reruns failed checks on an unchanged branch.** If `main` has not moved, a red
  automerge pull request stays red; `gh run rerun --failed` or the rebase checkbox in the pull
  request description restarts it.

Until 2026-11-09 `renovate.json` set `rebaseWhen: "conflicted"`, so Renovate rebuilt a red automerge
pull request only once it conflicted with `main`.

## What is wrong today

- **A red Renovate pull request is reported up to a day late.** The assignment that reports it is made
  by the next daily run ([above](#how-a-renovate-pull-request-reaches-main)), and a red run on `main`
  after the merge is not reported by it at all. Until 2026-12-21 there was no report of any kind: from
  2026-11-02 to 2026-11-08 all six open Renovate pull requests sat red on the same failing check, and
  that was found by looking.
- **The Container Malware Scan floats.** `trivy-action@master` changes the scanner under a pull
  request that changes nothing, in a required check — the failure mode that pinning Node removed from
  the Release Tooling Check. It stays that way because a pin cannot be maintained
  ([pin table](#toolchain-and-dependency-pins)); if a `master` commit breaks the action, every pull
  request turns red until it is fixed upstream or the job is pinned by hand.
- **A fixed base image reaches users only with an unrelated release.** The base is not pinned to a
  digest, so a distroless rebuild changes nothing in the tree. No pull request and no release follow
  from it, and the fix ships only when some other `fix:` or `feat:` commit cuts the next release.
- **The Release Tooling Check publishes against a fake.** The GitHub API it talks to answers two
  requests with fixed data, and the push goes to a local repository. A bump that breaks against the real
  GitHub alone, such as a change in how the App token authenticates or an additional API call that
  needs another permission, still shows up only as a red Semantic Release job on `main`, after the
  merge.
- **Releases v1.5.3 to v1.19.15 keep their empty notes.** The fix applies to the next release on;
  nothing rewrites the notes of the 71 releases already published.
- **Nothing type-checks the build-tagged suites**, because every lint and vet target is untagged.
  The consequence for a contributor is a manual `go vet -tags integration ./...`
  ([testing.md](testing.md#what-is-wrong-today-and-what-this-page-could-not-verify)).
- **Not verified in this pass, and this is the gap:** no release was cut while writing this page.
  Everything above is read off the two workflow files, [`.releaserc.json`](../../.releaserc.json),
  the [`Makefile`](../../Makefile) and [`renovate.json`](../../renovate.json) on 2026-09-19; no claim
  here rests on having watched a publish run.
