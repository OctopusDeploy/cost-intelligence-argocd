# Docker, Makefile, CI, release (Dockerfile, ui/Dockerfile, Makefile, .github/**, scripts/)

## Dockerfile
- Builder is `golang:<go.mod version>-alpine` on `$BUILDPLATFORM` with `GOOS/GOARCH` from `TARGETOS/TARGETARCH`: cross-compile, no emulation. Flag anything that makes the build need the target arch (CGO, `RUN` of the built binary in the builder).
- `go.mod` is copied and downloaded before `COPY . .` for layer caching; keep that order. `vendor/` is not tracked, so a `-mod=vendor` flag would break the build.
- Runtime stage runs as uid 1000 (`USER 1000`), copies only the binary. Flag `USER root`, a package added to the final image without need, a `latest` tag, a build secret in an `ARG`/`ENV`, or `COPY . .` into the final stage.
- `HEALTHCHECK` uses `curl` on `/health`: if `curl` is removed from `apk add`, or the port changes, the check breaks. The Kubernetes probes are separate and live in the chart.
- `.hadolint.yaml` ignores must not grow without a reason. Base tags (the `alpine` and `golang` tags) move with `go.mod`'s Go version.
- UI image (`ui/Dockerfile`) serves `index.js` to the init container the post-install hook injects into `argocd-server`: a changed path or port there breaks the extension install.

## Makefile and scripts
- `make lint` aggregates `lint-go lint-ui lint-helm lint-prometheus lint-actions lint-manifests lint-dockerfile lint-shell lint-mock lint-notifications`. A new check that is not wired into `lint` and CI is not running. A removed one is a finding.
- Shell: `set -euo pipefail`, quoted expansions, no `curl | sh`, no secrets in `echo`.
- `go.mod`/`go.sum` move together; a major bump of `chi`, `lib/pq`, `golang-migrate`, `client-go` needs the change that adapts to it. Dependabot PRs are in the same shape as any other: read the diff, check the changelog of the dependency for breaking changes, and check `typescript`, `webpack` and `webpack-cli` bumps against the React-16-via-`window.React` setup.

## GitHub Actions (`.github/workflows/ci.yml`, `release.yml`)
- Actions are pinned by commit SHA with a version comment. A tag or branch pin (`@v4`, `@main`) is a finding; a SHA with a mismatched comment is a finding.
- `permissions:` is least-privilege per job (read by default; `packages: write`/`contents: write` only in release). `pull_request_target`, or `${{ github.event.* }}` / `${{ inputs.* }}` interpolated into a `run:` is script injection (zizmor/actionlint). `persist-credentials: false` on checkout where a later step does not push.
- CI jobs: Go test and lint, UI, Helm lint and template, workflows/manifests/Dockerfiles/shell/mock, Prometheus rules, Security (govulncheck, gitleaks, `npm audit`). A change that makes one `continue-on-error`, skips it on a path filter that excludes what it covers, or loosens `--audit-level` is a finding.
- Release: chart published to `oci://ghcr.io/octopusdeploy/charts/...`, multi-arch images. Version, tag, chart `version`/`appVersion` and `CHANGELOG.md` must agree. Anything that publishes needs the tag trigger, not a branch.
- `.github/CODEOWNERS` and `dependabot.yml` changes affect who must approve and what is auto-proposed.

## Container GitHub Actions (`action.yml`, `Dockerfile.*`)
- **Build context:** GitHub Actions runs `docker build` with the **Dockerfile's parent directory** as build context. A Dockerfile in a subdirectory (`action/Dockerfile`) cannot `COPY` files from repo root (`go.mod`, `pkg/`); place it at repo root (e.g. `Dockerfile.pr-cost`) or use a pre-built image.
- **Fork pull requests:** GitHub withholds repository secrets on `pull_request` events from forks. Any fork-skip check must run *before* validating required secrets/inputs, and be tested with empty secret env vars.
- **GitHub PR API parity (rule 8):** the GitHub facts (renames, merge base, comment size, comment ownership by author and marker, which identity each token type posts as) are in `references/external-contracts.md`, which L8 loads. The fallback this line used to recommend, "`GET /user` 403 means `github-actions[bot]`", is wrong for GitHub App installation tokens (#166 round 2).

## Commit and PR hygiene (CONTRIBUTING.md)
- Commits signed off (`Signed-off-by:`; DCO). A missing sign-off is worth one line, not a finding.
- `CHANGELOG.md` `[Unreleased]` updated for anything a user would notice, with breaking changes under **Breaking** (pre-1.0 a minor may break). The PR template's "What and why / How it was tested / Checklist" is filled in and links the issue.
