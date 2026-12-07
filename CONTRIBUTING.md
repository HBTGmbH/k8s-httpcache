# Contributing to k8s-httpcache

Thanks for your interest in contributing! This document covers everything you need to get started.

## Prerequisites

- [Go 1.27+](https://go.dev/dl/)
- [Docker](https://docs.docker.com/get-docker/)
- [kubectl](https://kubernetes.io/docs/tasks/tools/)
- [golangci-lint](https://golangci-lint.run/welcome/install/)
- [nilaway](https://github.com/uber-go/nilaway) for nil-panic static analysis
- [hadolint](https://github.com/hadolint/hadolint) for Dockerfile linting
- [Helm](https://helm.sh/docs/intro/install/) for chart linting
- [kubeconform](https://github.com/yannh/kubeconform) for schema-validating the rendered manifests
- [kube-linter](https://docs.kubelinter.io/) for linting the rendered chart manifests
- [helm-docs](https://github.com/norwoodj/helm-docs) for regenerating the chart README from values.yaml comments
- [pint](https://cloudflare.github.io/pint/) for linting the chart's Prometheus alert rules
- [gitleaks](https://github.com/gitleaks/gitleaks) for secret scanning
- [ShellCheck](https://www.shellcheck.net/) for shell script linting
- [shfmt](https://github.com/mvdan/sh) for shell script formatting
- [typos](https://github.com/crate-ci/typos) for spell checking across all file types
- [hurl](https://hurl.dev/) for E2E test assertions
- A Kubernetes cluster for E2E testing (the CI uses [kind](https://kind.sigs.k8s.io/))
- [curl](https://curl.se/) for HTTP assertions in E2E tests
- [jq](https://jqlang.github.io/jq/) for JSON assertions in E2E tests
- [OpenSSL](https://www.openssl.org/) for certificate generation in the TLS E2E test
- [oha](https://github.com/hatoo/oha) (optional, only needed for the zero-downtime rollout test)

## Local development setup

Clone the repository and build:

```bash
git clone https://github.com/HBTGmbH/k8s-httpcache.git
cd k8s-httpcache
go build .
```

Build a static Linux binary (matching the CI):

```bash
CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags '-s -w -extldflags "-static" -buildid=' -o k8s-httpcache .
```

## Testing

### Unit tests

```bash
go test -race ./...
```

The CI uses [gotestsum](https://github.com/gotestyourself/gotestsum) for nicer output and JUnit reports:

```bash
gotestsum --format testdox -- -race ./...
```

The process sandbox tests (`internal/sandbox`) apply Landlock and seccomp in a
re-executed child of the test binary, and skip the Landlock cases on kernels
without it. On macOS, run them in a Linux container, for example:

```bash
GOOS=linux CGO_ENABLED=0 go test -c -o /tmp/sandbox.test ./internal/sandbox
podman run --rm --user 1000:1000 -v /tmp/sandbox.test:/sandbox.test:ro varnish:9.1.0 /sandbox.test -test.v
```

### Linting

Run all linting checks (aborts on first failure):

```bash
.github/test/lint-all.sh
```

The project uses [golangci-lint](https://golangci-lint.run/) with an extensive rule set (see [`.golangci.yml`](.golangci.yml)). Run it locally:

```bash
golangci-lint run
```

YAML files are linted with [yamllint](https://yamllint.readthedocs.io/) (config in [`.yamllint.yml`](.yamllint.yml)), shell scripts with [ShellCheck](https://www.shellcheck.net/) and formatted with [shfmt](https://github.com/mvdan/sh), and Markdown files with [markdownlint-cli](https://github.com/igorshubovych/markdownlint-cli) (rules in [`.markdownlint.yaml`](.markdownlint.yaml), ignores in [`.markdownlintignore`](.markdownlintignore)). All files are spell-checked with [typos](https://github.com/crate-ci/typos) (jargon allowlist in [`typos.toml`](typos.toml)); `golangci-lint`'s `misspell` only covers `.go` files:

```bash
yamllint --strict .
shellcheck .github/test/*.sh
shfmt -d -i 2 -ci .github/test/*.sh
typos
npx --yes markdownlint-cli --config .markdownlint.yaml "**/*.md"
```

Dockerfiles are linted with [hadolint](https://github.com/hadolint/hadolint) and the Helm chart with `helm lint`. The rendered manifests are additionally checked for security/reliability best practices with [kube-linter](https://docs.kubelinter.io/) (config in [`.kube-linter.yaml`](.kube-linter.yaml)):

```bash
hadolint .github/build/Dockerfile .github/test/*/Dockerfile
helm lint --strict charts/k8s-httpcache
helm template charts/k8s-httpcache --set image.repository=ghcr.io/example/k8s-httpcache \
  | kube-linter lint --config .kube-linter.yaml -
```

The chart's Prometheus alerting rules are linted with [pint](https://cloudflare.github.io/pint/) (config in [`.pint.hcl`](.pint.hcl)), and the repository is scanned for committed secrets with [gitleaks](https://github.com/gitleaks/gitleaks) (false-positive allowlist in [`.gitleaks.toml`](.gitleaks.toml)):

```bash
helm template charts/k8s-httpcache --set image.repository=ghcr.io/example/k8s-httpcache \
  --set prometheusRule.enabled=true --show-only templates/prometheusrule.yaml > /tmp/pr.yaml
pint --offline lint /tmp/pr.yaml
gitleaks dir .
```

The CI also runs [govulncheck](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck) and [deadcode](https://pkg.go.dev/golang.org/x/tools/cmd/deadcode) detection:

```bash
go install golang.org/x/vuln/cmd/govulncheck@latest
govulncheck ./...

go install golang.org/x/tools/cmd/deadcode@latest
deadcode -test ./...
```

A separate [Trivy](https://trivy.dev/) workflow scans the repository for dependency vulnerabilities (defense-in-depth alongside govulncheck) and dependency-license compliance, reporting findings to GitHub code scanning (config in [`trivy.yaml`](trivy.yaml), suppressions in [`.trivyignore`](.trivyignore)):

```bash
# install: https://trivy.dev/latest/getting-started/installation/
trivy fs --scanners vuln,license --config trivy.yaml .
```

When modifying GitHub Actions workflows, run [actionlint](https://github.com/rhysd/actionlint) locally before pushing:

```bash
actionlint
```

### E2E tests

The CI runs E2E tests against a kind cluster. To run them locally:

1. Create a kind cluster:

   ```bash
   kind create cluster --name test --config .github/test/kind-config.yaml
   ```

2. Build and load the test image:

   ```bash
   CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags '-s -w -extldflags "-static" -buildid=' -o k8s-httpcache .
   mkdir -p .docker-context
   cp k8s-httpcache .docker-context/
   docker build -f .github/test/varnish8/Dockerfile -t localhost/k8s-httpcache:test .docker-context
   kind load docker-image localhost/k8s-httpcache:test --name test
   ```

3. Install ingress-nginx and deploy:

   ```bash
   kubectl apply -f https://raw.githubusercontent.com/kubernetes/ingress-nginx/main/deploy/static/provider/kind/deploy.yaml
   kubectl patch configmap -n ingress-nginx ingress-nginx-controller --type merge -p '{"data":{"upstream-keepalive-timeout":"5"}}'
   kubectl wait -n ingress-nginx --for=condition=ready pod --selector=app.kubernetes.io/component=controller --timeout=120s
   kubectl apply -f .github/test/manifest.yaml
   kubectl rollout status deployment/k8s-httpcache --timeout=120s
   ```

4. Run all E2E tests (aborts on first failure):

   ```bash
   .github/test/test-all.sh
   ```

   Or run individual tests:

   ```bash
   .github/test/smoke-test.sh               # HTTP proxying, shard consistency
   .github/test/metrics-test.sh             # Prometheus metrics, broadcast fan-out
   .github/test/debounce-test.sh            # debounce coalescing and debounce-max
   .github/test/shard-test.sh               # shard distribution across pods
   .github/test/values-update-test.sh       # ConfigMap values live update
   .github/test/values-dir-update-test.sh   # values-dir (mounted volume) live update
   .github/test/vcl-update-test.sh          # VCL template live reload, retry & rollback
   .github/test/static-files-test.sh        # static file serving via std.fileread
   .github/test/file-watch-disable-test.sh  # file-watch disable verification
   .github/test/drain-sessions-test.sh      # drain timing verification
   .github/test/drain-test.sh               # connection draining
   .github/test/topology-test.sh            # topology-aware routing
   .github/test/rollout-test.sh             # zero-downtime rollout (requires oha)
   .github/test/sandbox-test.sh             # Landlock/seccomp enforced in the pod: probe denials and a --landlock=false control run
   .github/test/tls-test.sh                 # native Varnish 9 TLS: serve, rotate, fallback (Varnish 9 only)
   ```

   `metrics-test.sh` automatically sets up `kubectl port-forward` for the
   metrics (`:9101`) and broadcast (`:8088`) ports if they are not already
   reachable, and cleans them up on exit.

5. Quick rebuild cycle (no cluster recreation needed):

   ```bash
   mkdir -p .docker-context \
     && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags '-s -w -extldflags "-static" -buildid=' -o k8s-httpcache . \
     && cp k8s-httpcache .docker-context/ \
     && docker build -t localhost/k8s-httpcache:test .docker-context -f .github/test/varnish8/Dockerfile \
     && kind load docker-image localhost/k8s-httpcache:test --name test \
     && kubectl rollout restart deployment/k8s-httpcache \
     && kubectl rollout status deployment/k8s-httpcache --timeout=120s
   ```

6. Clean up:

   ```bash
   kind delete cluster --name test
   ```

## Pull request workflow

1. **Fork and branch** - Create a feature branch from `main`. Use a descriptive name (e.g. `fix-backend-port-resolution`, `add-health-check-endpoint`).

2. **Make your changes** - Keep commits focused. Each commit should compile and pass tests.

3. **Run checks locally** before pushing:

   ```bash
   go test -race ./...
   golangci-lint run
   ```

4. **Open a pull request** against `main`. The PR description should explain *what* changed and *why*. Link any related issues.

5. **CI must pass** - The [Test and Build](.github/workflows/test-and-build.yml) workflow runs unit tests, linting, govulncheck, deadcode analysis, a full build, and E2E tests. All checks must be green before merging.

6. **Review** - A maintainer will review your PR. Please address feedback and keep the PR up to date with `main`.

## Code style

- Follow standard Go conventions ([Effective Go](https://go.dev/doc/effective_go), [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments)).
- The `.golangci.yml` enforces the project's style rules - if the linter is happy, the style is fine.
- Use `gofmt` for formatting (enforced by CI).
- VCL templates use `<<` / `>>` delimiters by default (configurable via `--template-delims`).
- The controller sandboxes itself once varnishd runs (Landlock and seccomp,
  `internal/sandbox`). When the controller, or the varnishadm, varnishstat and
  varnishncsa processes it starts, opens a new file, directory or executable
  after startup, add it to `sandbox.FromConfig` and to the README's
  [Process sandbox](README.md#process-sandbox) section, and run the E2E suite
  (the sandbox is on there).
- varnishd runs under its own Landlock policy (`sandbox.VarnishdLauncherConfig`):
  everything but the controller's credentials, and execution only of an
  allowlist. When a Varnish version runs a new program (`strace -f -e
  trace=execve` on a VCL load shows them), add it there.

## Releasing

Releases are automated with [release-please](https://github.com/googleapis/release-please). Conventional commits on `main` make release-please open a release PR; merging it tags the repo and cuts a GitHub release. For the binary, the `v*` tag triggers CI to build multi-arch binaries and container images, create checksums, and attach them to the release.

### Helm chart

The chart in `charts/k8s-httpcache` is versioned independently of the binary, also via release-please. A conventional commit that changes files **under `charts/k8s-httpcache/**`** (e.g. `feat(chart): ...` or `fix(chart): ...`) makes release-please open a separate *chart* release PR that bumps `version` in `Chart.yaml` and updates `charts/k8s-httpcache/CHANGELOG.md`. Merging that PR tags `k8s-httpcache-v<version>`, cuts a GitHub release, and the `publish-chart` job packages the chart and pushes it to `oci://ghcr.io/hbtgmbh/charts/k8s-httpcache:<version>`.

It is the **changed file path**, not the commit scope, that routes a commit to the chart vs. the binary. `appVersion` is not touched by the automation - bump it by hand when the default image version changes.

### Release automation setup (maintainers)

release-please authenticates with a **GitHub App** token rather than the default `GITHUB_TOKEN`. This is required so the `v*` tag it creates can trigger the `Test and Build` workflow - a `GITHUB_TOKEN` cannot trigger other workflows, which would otherwise leave the binary release tagged but unbuilt.

One-time setup:

1. Create a GitHub App (org or personal) with repository permissions **Contents: Read & write** and **Pull requests: Read & write**.
2. Install the App on this repository.
3. Add two repository secrets: `RELEASE_PLEASE_APP_CLIENT_ID` (the App's Client ID, shown on the App's General settings page) and `RELEASE_PLEASE_APP_PRIVATE_KEY` (a generated private key, PEM contents).

The `Release Please` workflow mints a short-lived installation token from these via `actions/create-github-app-token` (scoped to `contents`/`pull-requests`) and hands it to release-please.
