# k8s-httpcache

[![Test and Build](https://github.com/HBTGmbH/k8s-httpcache/actions/workflows/test-and-build.yml/badge.svg)](https://github.com/HBTGmbH/k8s-httpcache/actions/workflows/test-and-build.yml)
[![CodeQL](https://github.com/HBTGmbH/k8s-httpcache/actions/workflows/codeql.yml/badge.svg)](https://github.com/HBTGmbH/k8s-httpcache/actions/workflows/codeql.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/HBTGmbH/k8s-httpcache)](https://goreportcard.com/report/github.com/HBTGmbH/k8s-httpcache)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](https://github.com/HBTGmbH/k8s-httpcache/blob/main/LICENSE)

A replacement for [kube-httpcache](https://github.com/mittwald/kube-httpcache) with many more additional features (see list below). Already running kube-httpcache? See [Migrating from kube-httpcache](#migrating-from-kube-httpcache).

## Features

- Supports startup/readiness probes without waiting for a non-empty frontend EndpointSlice
  - https://github.com/mittwald/kube-httpcache/issues/36
  - https://github.com/mittwald/kube-httpcache/issues/222
  - https://github.com/mittwald/kube-httpcache/issues/260
- Varnish does not hang on startup when endpoints are not yet available. Endpoints can become available at runtime and the VCL will update accordingly.
  - https://github.com/mittwald/kube-httpcache/issues/168
- Nicer CLI interface. varnishd cmd args can be directly specified after '--'
- Watching for changes of the VCL template in file system and dynamically reloading it at runtime
- Rollback for failed VCL template updates, such that frontend/backend changes still load fine after a failed VCL template was loaded
  - https://github.com/mittwald/kube-httpcache/issues/138
- Automatic retry of failed `vcl.load` calls (aimed at transient failures such as Varnish child process restarts), configurable via `--vcl-reload-retries` and `--vcl-reload-retry-interval`
  - https://github.com/mittwald/kube-httpcache/issues/138
- Supports multiple backend groups
  - https://github.com/mittwald/kube-httpcache/issues/133
- Supports multiple listen addresses with the full Varnish `-a` syntax, including PROXY protocol
  - https://github.com/mittwald/kube-httpcache/issues/206
- Uses `<< ... >>` as default template delimiters to not clash with Helm templating (configurable via `--template-delims`)
- Graceful connection draining on shutdown with active session polling via varnishstat
- [Broadcast server](#broadcast-server) that fans out requests (e.g. PURGE) to all Varnish frontend pods
- Prometheus metrics for VCL reloads, endpoint counts, broadcast stats, and more - plus a built-in [varnishstat exporter](#varnishstat-exporter), so no separate `prometheus-varnish-exporter` sidecar is needed
- [ExternalName service](#externalname-services) support for hostname-based backends
  - https://github.com/mittwald/kube-httpcache/issues/39
- Native [frontend TLS/HTTPS termination](#tls--https) (Varnish Cache 9+, not Vinyl Cache) with certificates from `kubernetes.io/tls` Secrets ([`--tls-cert`](#tls--https)), hot-rotated on renewal without restarting Varnish (cache stays warm), with SNI for multiple certificates
- Template values from Kubernetes ConfigMaps ([`--values`](#values-specification)), Secrets ([`--secrets`](#secrets-specification)), or mounted directories ([`--values-dir`](#values-from-directories)), dynamically reloaded on changes
- Secret values and TLS private keys are automatically [redacted](#security-considerations) from varnishd and varnishncsa output, varnishadm responses, error messages, and Kubernetes Events
- A [process sandbox](#process-sandbox) (Landlock and seccomp) that the controller applies to itself once varnishd runs: file access only to the paths it needs, execution only of varnishadm/varnishstat/varnishncsa, TCP bind only to its own ports
- Cross-namespace backends and values via `namespace/service` syntax
- All [Sprig](http://masterminds.github.io/sprig/) template functions available in VCL templates (including [`env`](http://masterminds.github.io/sprig/os.html) for environment variables), with optional [Sprout](https://docs.atom.codes/sprout) support via `--template-funcs=sprout`
  - https://github.com/mittwald/kube-httpcache/issues/53
- Supports both [Varnish Cache](https://varnish-cache.org/) and [Vinyl Cache](https://vinyl-cache.org/) with [automatic detection](#varnish-cache-vs-vinyl-cache) and configurable binary paths
- Structured logging with configurable format (text/json) and log level
- [Kubernetes Events](#kubernetes-events) for VCL reloads, template changes, rollbacks, TLS certificate loads and rotations, drain lifecycle, access-log subprocess lifecycle, and varnishd crashes - visible via `kubectl describe pod` and `kubectl get events`
- [Discards old VCL objects](#vcl-retention) after each reload, keeping only the most recent `N` (`--vcl-kept=N`, default `0`), to avoid unbounded Varnish memory usage with every successive VCL reload
- [Endpoint change debouncing](#tuning-debounce) to avoid rapid VCL reload cycles, with independent timers for frontend and backend changes (`--frontend-debounce`, `--backend-debounce`)
  - https://github.com/mittwald/kube-httpcache/issues/66
- JSON [status endpoint](#status-endpoint) (`/status`) on the metrics server providing runtime state (version, uptime, endpoint counts, reload metrics, varnishd process status)
- Built-in [`/healthz` and `/readyz`](#health-endpoints) probe endpoints on the metrics server
- [Topology-aware routing](#topology-aware-routing): endpoint zone, node name, and routing hints are exposed in templates, allowing weighted directors that prefer same-zone backends
- [Dynamic backend discovery](#dynamic-backend-discovery) via label selectors (`--backend-selector`), automatically adding and removing backends as matching Services appear or disappear
- [Serving static files](#serving-static-files) (`robots.txt`, health JSON, small HTML/CSS) directly from Varnish via `std.fileread`, declared in the Helm chart's `staticFiles` value
- Optional [access logging](#access-logging) via a managed `varnishncsa` / `vinylncsa` subprocess with auto-restart, configurable log format, VSL query filtering, and stdout line prefixing
- A full [Helm chart](#install-with-helm) published as an OCI artifact

## Container image

The published image at `ghcr.io/hbtgmbh/k8s-httpcache` is a distroless (`FROM scratch`) binary-only image (linux/amd64, linux/arm64). It contains only the statically linked k8s-httpcache binary and no Varnish/Vinyl installation. The binary works with any Varnish Cache or Vinyl Cache base image (Alpine, Debian, Ubuntu, etc.).

Build your own image by copying the binary into a cache base image of your choice:

```dockerfile
# Varnish Cache
FROM varnish:8.0.2-alpine
COPY --from=ghcr.io/hbtgmbh/k8s-httpcache:<version> /usr/local/bin/k8s-httpcache /usr/local/bin/k8s-httpcache
ENTRYPOINT ["/usr/local/bin/k8s-httpcache"]
```

## Install with Helm

The chart is published as an OCI artifact to GitHub Container Registry, so no `helm repo add` is
needed:

```bash
# Install (or upgrade) straight from the registry
helm install my-cache oci://ghcr.io/hbtgmbh/charts/k8s-httpcache --version <x.y.z> \
  --set image.repository=<your-registry>/<your-image> \
  --set image.tag=<tag>

# Inspect the chart's values and metadata before installing
helm show values oci://ghcr.io/hbtgmbh/charts/k8s-httpcache --version <x.y.z>
```

The chart has no default image: `image.repository` is required and must point at an image that contains
both Varnish (or Vinyl) and the k8s-httpcache binary, built as shown in [Container image](#container-image).
`image.tag` defaults to the chart's `appVersion`.

The chart is versioned independently of the binary; see [`charts/k8s-httpcache`](charts/k8s-httpcache)
for the available values.

## Quick start

[`.github/test/manifest.yaml`](.github/test/manifest.yaml) is the end-to-end test setup and a complete example. It creates the following resources:

- **ServiceAccount** - identity for the k8s-httpcache pod
- **Role** - permissions to list/watch services, endpointslices and configmaps, plus `get` on pods and `create`/`patch` on events for [Kubernetes Events](#kubernetes-events)
- **RoleBinding** - binds the Role to the ServiceAccount
- **ClusterRole** + **ClusterRoleBinding** - permissions to read node objects for [topology zone detection](#topology-aware-routing) (not needed when using `--zone`)
- **Deployment** - runs k8s-httpcache with Varnish (3 replicas, graceful connection draining)
- **Service** - exposes HTTP (port 80), the broadcast server (port 8088), and metrics (port 9101)
- **ConfigMaps** - the VCL template, template values (for `--values` and `--values-dir`), and static files
- **Ingress** - routes external traffic to the Service (requires an ingress controller)
- **Sample backends** - `backend` (Deployment + Service), an ExternalName Service `backend-external`, and a cross-namespace `backend-xns` in namespace `test-ns` with its own Role/RoleBinding

The manifest uses the test image `localhost/k8s-httpcache:test` with `imagePullPolicy: Never` and test-oriented varnishd arguments. Before applying it to a real cluster, replace `image:` with your own image (see [Container image](#container-image)) and remove `imagePullPolicy: Never`. Then apply it with:

```bash
kubectl apply -f .github/test/manifest.yaml
```

## Migrating from kube-httpcache

k8s-httpcache is a near drop-in replacement for [kube-httpcache](https://github.com/mittwald/kube-httpcache). The cache (Varnish or Vinyl) and your VCL logic carry over; what changes is how the controller reaches Varnish, plus how the deployment is packaged, configured, and signalled. This guide maps a typical kube-httpcache setup (as of [v0.9.1](https://github.com/mittwald/kube-httpcache/tree/v0.9.1)) to its k8s-httpcache equivalent.

### Deployment model

Both projects have the **same basic shape**: a single container whose entrypoint is a Go controller that watches Kubernetes and runs **`varnishd` as a subprocess** (Varnish is never a separate container, and there is no controller sidecar). Migrating is therefore not about collapsing processes - it is about how that controller reaches Varnish, how the image is built, and how the pod is wired. The differences that matter:

- **Varnish CLI / admin secret.** kube-httpcache drives Varnish over its **TCP management interface** (`-admin-addr` / `-admin-port`; the chart binds `0.0.0.0:6083`) authenticated by an **admin secret** (`-varnish-secret-file`), so the pod carries a mounted `Secret` and an open CLI port. k8s-httpcache starts `varnishd` with **no `-T` / `-S`** and reaches the CLI **locally through Varnish's working directory** (`varnishadm -n`), where `varnishd` keeps its own auto-generated secret - so there is **no management port and no admin `Secret`** to create, mount, or rotate.
- **Container image.** kube-httpcache ships one image that **bundles Varnish and the controller** (`quay.io/mittwald/kube-httpcache`). k8s-httpcache ships a **distroless, binary-only** image that you layer onto the Varnish (or Vinyl) base image of your choice, so you pick the cache version (see [Container image](#container-image)).
- **Endpoint discovery.** kube-httpcache watches `Endpoints`; k8s-httpcache watches **EndpointSlices** (`discovery.k8s.io/v1`). Update RBAC accordingly (see [RBAC](#rbac)).
- **Workload kind.** The kube-httpcache chart defaults to a **StatefulSet** (`useStatefulset.enabled: true`); the k8s-httpcache chart ships a plain **Deployment**. Stable pod identities are not required - peers come from the frontend Service's EndpointSlice (`.Frontends`) and the shard director is rebuilt whenever endpoints change.
- **Cache invalidation.** The built-in [broadcast server](#broadcast-server) (port `8088`) replaces kube-httpcache's signaller (`-signaller-enable`, port `8090`); see [Cache invalidation](#cache-invalidation-signaller-8090--broadcast-8088) below.

One operational note: k8s-httpcache writes rendered VCL (and, with `--tls-cert`, the combined private key + certificate PEM) to `$TMPDIR` (default `/tmp`), so that path must be writable (an `emptyDir`, ideally `medium: Memory` so secrets and keys never touch node disk).

### Flag and configuration mapping

| kube-httpcache (default) | k8s-httpcache | Notes |
|--------------------------|---------------|-------|
| `-frontend-service` / `-frontend-namespace` | `--service-name`, `-s` `[namespace/]service` (+ `--namespace`, `-n`) | The frontend Service is still required: it is the source of `.Frontends` and the broadcast fan-out targets. |
| `-frontend-addr` / `-frontend-port` (`8080`) | `--listen-addr`, `-l` (`http=:8080,HTTP`) | Full varnishd `-a` syntax; repeatable. See [Listen address specification](#listen-address-specification). |
| `-backend-service` / `-backend-namespace` / `-backend-portname` (`http`) | `--backend`, `-b` `name:[namespace/]service[:port]` (repeatable) | Backends are now **named** and you can have [multiple groups](#backend-specification), or auto-discover them with [`--backend-selector`](#dynamic-backend-discovery). kube-httpcache defaulted to the port named `http`; k8s-httpcache uses the first EndpointSlice port when `:port` is omitted, so add `:http` (e.g. `-b origin:my-svc:http`) to keep the old behaviour for multi-port Services. |
| `-varnish-vcl-template` | `--vcl-template`, `-t` | Template syntax differs - see [VCL template translation](#vcl-template-translation). |
| `-varnish-vcl-template-poll` (`false`) | `--file-watch` (default **true**) | kube-httpcache always watched the template; this flag only chose mtime polling over inotify. k8s-httpcache always polls (every `--vcl-template-watch-interval`, `5s`) and adds [rollback](#runtime-reload-and-rollback) on failure. |
| `-varnish-storage` / `-varnish-transient-storage` | varnishd args after `--` (e.g. `-- -s malloc,128M`) | See [Passing arguments to varnishd](#passing-arguments-to-varnishd). |
| `-varnish-additional-parameters` / `-varnish-working-dir` | varnishd args after `--` (e.g. `-- -p …` / `-- -n …`) | |
| `-admin-addr` / `-admin-port` (`6082`) / `-varnish-secret-file` | *(none - admin socket managed internally)* | No admin port to expose, no secret to mount. |
| `-signaller-enable` | broadcast server is on by default (`--broadcast-addr=none` to disable) | |
| `-signaller-addr` / `-signaller-port` (`8090`) | `--broadcast-addr` (`:8088`) | Port changes **8090 → 8088**. See [Broadcast server](#broadcast-server). |
| `-signaller-request-timeout` | `--broadcast-client-timeout` (`3s`) | The signaller worker/retry/queue knobs have no analogue - fan-out is concurrent per request. |
| `-readiness-enable` / `-readiness-addr` (`0.0.0.0:9102`) | `/readyz` and `/healthz` on the metrics server (`--metrics-addr`, `:9101`) | These flags were no-ops in kube-httpcache (kept for backwards compatibility; nothing listened on 9102). k8s-httpcache adds real [health endpoints](#health-endpoints). |
| `-v[N]` | `--log-level` (`DEBUG`/`INFO`/`WARN`/`ERROR`) + `--log-format` (`text`/`json`) | |

Four responsibilities **move** rather than map one-to-one: the Varnish admin port/secret become internal, `-signaller-*` becomes the [broadcast server](#broadcast-server), `-varnish-storage` / `-varnish-additional-parameters` become plain `varnishd` arguments after `--`, and the (non-functional) `-readiness-*` flags are replaced by real metrics-server health endpoints.

### VCL template translation

Your VCL logic carries over. The template data differs in a few mechanical ways:

1. **Delimiters** `{{ … }}` → `<< … >>` (or keep `{{ … }}` by passing `--template-delims="{{ }}"` to minimize the diff).
2. **`.Backends` is a map** keyed by backend name, not a flat slice. A single `range .Backends` becomes a nested `range $name, $bg := .Backends` then `range $bg.Endpoints`.
3. **`.Env.FOO`** → `env "FOO"` (Sprig function).
4. **`.PrimaryFrontend` / `.PrimaryBackend`** do not exist; use `index .Frontends 0` / `index (index .Backends "<name>").Endpoints 0` (guarded with `if`, since the lists can be empty).

The example below also renames the director from `lb` to `backend_<name>` (one per backend group), so update `set req.backend_hint = lb.backend();` in `vcl_recv` accordingly.

**Before** (kube-httpcache - `{{ }}`, `.Backends` slice, `.Host`):

```vcl
{{ range .Backends }}
backend be-{{ .Name }} {
  .host = "{{ .Host }}";
  .port = "{{ .Port }}";
}
{{- end }}

sub vcl_init {
  new lb = directors.round_robin();
  {{ range .Backends -}}
  lb.add_backend(be-{{ .Name }});
  {{ end }}
}
```

**After** (k8s-httpcache - `<< >>`, `.Backends` map):

```vcl
<<- range $name, $bg := .Backends >>
<<- range $bg.Endpoints >>
backend << .Name >>_<< $name >> {
  .host = "<< .Host >>";
  .port = "<< .Port >>";
}
<<- end >>
<<- end >>

sub vcl_init {
  <<- range $name, $bg := .Backends >>
  new backend_<< $name >> = directors.round_robin();
  <<- range $bg.Endpoints >>
  backend_<< $name >>.add_backend(<< .Name >>_<< $name >>);
  <<- end >>
  <<- end >>
}
```

`.Frontends` stays a flat slice, so only the delimiter change applies there. Bump `vcl 4.0;` to `vcl 4.1;` while you are here (recommended; the real constraint is your installed Varnish version). For the full picture - a frontend shard director with self-routing plus PURGE handling - see the [Reference VCL template](#reference-vcl-template) and the [template data model](#data-model).

### Cache invalidation: signaller (`:8090`) → broadcast (`:8088`)

The [broadcast server](#broadcast-server) forwards the request method, path, query, body, **all end-to-end headers, and the `Host` header** to every frontend pod (hop-by-hop headers such as `Connection` are dropped), so your existing PURGE/BAN VCL (the `acl purge` and `req.http.X-Url` / `X-Host` handling) keeps working. Only the port changes:

```bash
# kube-httpcache signaller (port 8090)
curl -X BAN -H "X-Url: /products" -H "X-Host: example.com" http://my-cache:8090/

# k8s-httpcache broadcast server (port 8088) - same method and headers
curl -X BAN -H "X-Url: /products" -H "X-Host: example.com" http://my-cache:8088/
```

Behavioral differences:

- **Synchronous, no retries.** The signaller queued the request, answered `200 Signal request is being broadcasted.` immediately, and retried failed pods in the background (`-signaller-retries`, `-signaller-backoff`). The broadcast server fans out synchronously, does not retry, and returns an aggregated JSON object - `{"pod-name": {"status": 200, "body": "…"}}`. Update any tooling that parsed the old response and check each pod's `status` (see [Response format](#response-format)).
- **No `X-Forwarded-For`.** The signaller set `X-Forwarded-For` to the caller's address; the broadcast server does not add it. VCL that ACL-checked that header must check `client.ip` (or a header the caller sets) instead.

### Helm chart

If you deploy kube-httpcache with its Helm chart, the bundled [`charts/k8s-httpcache`](charts/k8s-httpcache) chart covers the same ground. Key value mappings (kube-httpcache chart [v0.9.1](https://github.com/mittwald/kube-httpcache/tree/v0.9.1)):

| mittwald/kube-httpcache | charts/k8s-httpcache | Notes |
|-------------------------|----------------------|-------|
| `replicaCount` | `replicaCount` | |
| `useStatefulset.enabled: true` | *(Deployment; no toggle)* | The k8s-httpcache chart ships a Deployment. |
| `cache.frontendService` / `cache.frontendWatch` | `serviceName` (→ `--service-name`) | |
| `cache.backendService` / `cache.backendServiceNamespace` | `backends[]` (`{name, service, port}`) | Or `backendDiscovery[]` for label-based discovery. |
| `cache.secret` / `cache.existingSecret` | *(none)* | Delete the admin Secret. |
| `cache.varnishStorage` / `cache.storageSize` / `cache.varnishTransientStorage` / `cache.transientStorageSize` | `varnishdExtraArgs` (e.g. `["-s", "malloc,128M"]`) | Passed to `varnishd` after `--`. For `-s file,…` on the chart's default memory-backed working directory, set `volumes.varnishWorkdir.medium: ""` or the file store counts against pod memory. |
| *(signaller always on in the chart, port `8090`)* | `broadcast` (`enabled`, `addr`) | Port `8090` → `8088`. |
| `cacheExtraArgs: -varnish-additional-parameters` | `varnishdExtraArgs` (e.g. `["-p", "…"]`) | |
| `cacheExtraArgs: -v=N` | `logging.level` / `logging.format` | |
| `vclTemplate` (embedded VCL) | `vclTemplateContent` | Rendered into a ConfigMap. |
| `serviceMonitor.*` | `serviceMonitor.*` | `additionalLabels` → `labels`; `scrapeSignaller` has no analogue. |
| `exporter.enabled` (prometheus-varnish-exporter sidecar) | `metrics.varnishstatExport: true` | Built-in [varnishstat exporter](#varnishstat-exporter). |

### What you gain

Beyond parity, the move unlocks the capabilities listed in [Features](#features): startup and readiness probes that don't wait for a non-empty EndpointSlice, automatic VCL [rollback and reload retries](#runtime-reload-and-rollback), [multiple backend groups](#backend-specification) and [label-based discovery](#dynamic-backend-discovery), [topology-aware routing](#topology-aware-routing), graceful [connection draining](#graceful-shutdown--zero-downtime-deploys), [ConfigMap/Secret template values](#values-specification), and managed [access logging](#access-logging) - plus a built-in [varnishstat exporter](#varnishstat-exporter) that removes the separate `prometheus-varnish-exporter` sidecar a kube-httpcache deployment typically runs.

## Configuration

All configuration is done via CLI flags. Arguments after `--` are passed directly to `varnishd`.

```
k8s-httpcache [flags] [-- varnishd-args...]
```

### Required flags

| Flag | Description |
|------|-------------|
| `--service-name`, `-s` | Kubernetes Service to watch for frontends: `[namespace/]service` |
| `--namespace`, `-n` | Kubernetes namespace (RFC 1123 label; required even when `--service-name` has a `namespace/` prefix). Default namespace for every `[namespace/]` reference: `--service-name`, `--backend`, `--backend-selector`, `--values`, `--secrets`, and `--tls-cert`. Not read from `POD_NAMESPACE` or the service account. |
| `--vcl-template`, `-t` | Path to VCL Go template file |

`--version` / `-v` prints the version and exits.

### Listen, backend, and values flags

| Flag | Default | Description |
|------|---------|-------------|
| `--listen-addr`, `-l` | `http=:8080,HTTP` | Varnish listen address (repeatable; any value replaces the default). See [Listen address specification](#listen-address-specification). |
| `--backend`, `-b` | | Backend service (repeatable). See [Backend specification](#backend-specification). |
| `--backend-selector` | | Label selector for automatic backend discovery (repeatable). See [Dynamic backend discovery](#dynamic-backend-discovery). |
| `--values` | | ConfigMap to watch for template values (repeatable). See [Values specification](#values-specification). |
| `--secrets` | | Secret to watch for template values (repeatable). See [Secrets specification](#secrets-specification). |
| `--tls-cert` | | `kubernetes.io/tls` Secret to install as a frontend TLS certificate (Varnish Cache 9+, not Vinyl Cache; repeatable). See [TLS / HTTPS](#tls--https). |
| `--values-dir` | | Directory to poll for YAML template values (repeatable). See [Values from directories](#values-from-directories). |
| `--values-dir-poll-interval` | `5s` | Poll interval for `--values-dir` directories (only effective when `--values-dir-watch` is enabled; otherwise the directories are read once at startup) |
| `--exclude-annotations` | | Annotation keys or prefixes to exclude from backend annotations (repeatable; trailing `*` for prefix match, e.g. `kubectl.kubernetes.io/*`). `kubectl.kubernetes.io/last-applied-configuration` is always excluded by default. |

### Cache binary paths

These flags control which cache binaries k8s-httpcache uses. See [Varnish Cache vs Vinyl Cache](#varnish-cache-vs-vinyl-cache) for details on auto-detection and priority.

| Flag | Default | Description |
|------|---------|-------------|
| `--varnishd-path` | `varnishd` | Path to varnishd binary (Varnish Cache) |
| `--varnishadm-path` | `varnishadm` | Path to varnishadm binary (Varnish Cache) |
| `--varnishstat-path` | `varnishstat` | Path to varnishstat binary (Varnish Cache) |
| `--vinyld-path` | | Path to vinyld binary (Vinyl Cache 9+; takes precedence over `--varnishd-path`) |
| `--vinyladm-path` | | Path to vinyladm binary (Vinyl Cache 9+; takes precedence over `--varnishadm-path`) |
| `--vinylstat-path` | | Path to vinylstat binary (Vinyl Cache 9+; takes precedence over `--varnishstat-path`) |
| `--vinylncsa-path` | | Path to vinylncsa binary (Vinyl Cache 9+; takes precedence over `--varnishncsa-path`) |
| `--admin-timeout` | `30s` | Max time to wait for the cache admin CLI to become ready |

### Broadcast flags

| Flag | Default | Description |
|------|---------|-------------|
| `--broadcast-addr` | `:8088` | Broadcast server listen address (`none` to disable) |
| `--broadcast-target-listen-addr` | *(first `--listen-addr`)* | Name of the `--listen-addr` to target for fan-out; must be a plain HTTP TCP listener the fan-out can send HTTP to, so `PROXY`, `https`, and unix-socket listeners are rejected at startup (only effective when broadcast is enabled) |
| `--broadcast-drain-timeout` | `30s` | Time to wait for broadcast connections to drain before shutting down (only effective when broadcast is enabled) |
| `--broadcast-shutdown-timeout` | `5s` | Time to wait for in-flight broadcast requests to finish after draining (only effective when broadcast is enabled) |
| `--broadcast-server-idle-timeout` | `120s` | Max idle time for client keep-alive connections to the broadcast server (only effective when broadcast is enabled) |
| `--broadcast-read-header-timeout` | `10s` | Max time to read request headers on the broadcast server (only effective when broadcast is enabled) |
| `--broadcast-read-timeout` | `15s` | Max time to read the entire request (headers + body) on the broadcast server; bounds slow-body clients (`0` disables; only effective when broadcast is enabled) |
| `--broadcast-write-timeout` | `30s` | Max time from end of request headers to end of response write on the broadcast server; bounds slow-read clients. Must exceed `--broadcast-read-timeout` + `--broadcast-client-timeout` (`0` disables; only effective when broadcast is enabled) |
| `--broadcast-client-idle-timeout` | `4s` | Max idle time for connections to Varnish pods in the broadcast client pool (only effective when broadcast is enabled) |
| `--broadcast-client-timeout` | `3s` | Timeout for each fan-out request to a Varnish pod (only effective when broadcast is enabled) |

### Metrics flags

| Flag | Default | Description |
|------|---------|-------------|
| `--metrics-addr` | `:9101` | Listen address for Prometheus metrics (`none` to disable) |
| `--metrics-read-header-timeout` | `10s` | Max time to read request headers on the metrics server |
| `--metrics-read-timeout` | `15s` | Max time to read the entire request on the metrics server (`0` disables) |
| `--metrics-write-timeout` | `15s` | Max time to write the response on the metrics server; bounds slow-read clients (`0` disables) |
| `--metrics-idle-timeout` | `120s` | Max idle time for keep-alive connections to the metrics server (`0` disables) |
| `--varnishstat-export` | `false` | Enable varnishstat Prometheus exporter on `/metrics` |
| `--varnishstat-export-filter` | *(all)* | Counter groups to export (repeatable, or comma-separated: `--varnishstat-export-filter=MAIN,SMA,VBE`); empty exports all |

Responses from `/metrics` are gzip-compressed when the scraper sends `Accept-Encoding: gzip` - which Prometheus does by default; otherwise the response is served uncompressed.

The metrics endpoint exposes the standard Go runtime and process metrics (`go_*`, `process_*`) plus the following application metrics, all prefixed with `k8s_httpcache_`:

| Metric | Type | Labels | Description |
|--------|------|--------|-------------|
| `vcl_reloads_total` | Counter | `result` | VCL reload attempts (`success`, `error`, or `skipped` when the rendered VCL is identical to the active one) |
| `vcl_reload_retries_total` | Counter | | VCL reload retry attempts |
| `vcl_render_errors_total` | Counter | | VCL template render failures |
| `vcl_template_changes_total` | Counter | | VCL template file changes detected on disk |
| `vcl_template_parse_errors_total` | Counter | | VCL template parse failures |
| `vcl_rollbacks_total` | Counter | | Template rollbacks to previous known-good version |
| `endpoint_updates_total` | Counter | `role`, `service` | EndpointSlice updates received (`role` is `frontend` or `backend`; `service` is `--service-name` for the frontend and the backend name for backends) |
| `values_updates_total` | Counter | `configmap` | ConfigMap (`--values`) and `--values-dir` updates received, labeled by the values `name` |
| `secrets_updates_total` | Counter | `secret` | Secret value updates received, labeled by the secrets `name` |
| `tls_cert_updates_total` | Counter | `cert` | TLS certificate Secret updates received, labeled by the `--tls-cert` `name` |
| `tls_cert_reloads_total` | Counter | `cert`, `result` | TLS certificate (re)load attempts (`success`, `error`, `noop`) |
| `tls_cert_operations_total` | Counter | `operation`, `result` | varnishadm TLS operations (`load`, `commit`, `discard`, `rollback`) by result |
| `tls_certs_active` | Gauge | | TLS certificates currently active in the cache |
| `tls_cert_expiry_timestamp_seconds` | Gauge | `cert` | Expiry (`NotAfter`) of the active TLS certificate as a Unix timestamp in seconds. Alert on imminent expiry with `tls_cert_expiry_timestamp_seconds - time() < <threshold>` |
| `endpoints` | Gauge | `role`, `service` | Current ready endpoint count (labels as for `endpoint_updates_total`) |
| `varnishd_up` | Gauge | | Whether the varnishd process is running (1/0) |
| `broadcast_requests_total` | Counter | `method`, `status` | Broadcast HTTP requests |
| `broadcast_fanout_targets` | Gauge | | Number of frontend pods targeted by the last broadcast |
| `broadcast_pod_results_total` | Counter | `outcome` | Per-pod broadcast fan-out results, bucketed into `ok` (HTTP < 400), `http_error` (HTTP ≥ 400), or `transport_error` (no HTTP response received: connection or timeout error). Surfaces partial-fleet invalidation that the aggregate `200` response otherwise hides |
| `build_info` | Gauge | `version`, `goversion` | Build metadata (always 1) |
| `debounce_events_total` | Counter | `group` | Events received per debounce group |
| `debounce_fires_total` | Counter | `group` | Debounce timer fires per group |
| `debounce_max_enforcements_total` | Counter | `group` | Reloads forced by the debounce-max deadline |
| `debounce_latency_seconds` | Histogram | `group` | Wall-clock time from first event in a debounce burst to the reload (buckets set by `--debounce-latency-buckets`) |
| `vcl_render_duration_seconds` | Histogram | | Time to render the VCL template |
| `vcl_reload_duration_seconds` | Histogram | | Time for varnishd VCL reload (`vcl.load` + `vcl.use`), including retries |
| `broadcast_duration_seconds` | Histogram | | Total wall-clock time for broadcast fan-out to all frontend pods |
| `broadcast_pod_duration_seconds` | Histogram | | Per-pod broadcast fan-out request duration (one observation per pod per request) |

The `group` label is `frontend` (`--service-name` endpoint changes), `backend` (`--backend`, `--backend-selector`, `--values`, `--secrets`, `--values-dir`, and VCL template changes), or `tls` (`--tls-cert` Secret changes). The `tls` group is fully decoupled from the others: a certificate rotation never re-renders or reloads VCL, and a VCL reload never touches certificates.

**Counters whose value is `0` are left out of `/metrics` entirely** - this applies to the `k8s_httpcache_*` counters above, the Go runtime/process counters, and the varnishstat counters alike. A counter series appears once it is first incremented, so write alerts and queries that tolerate an absent series (e.g. `rate(k8s_httpcache_vcl_rollbacks_total[5m]) > 0` or `… or vector(0)`).

#### Varnishstat exporter

k8s-httpcache scrapes `varnishstat`, interprets its counters, and exposes them as Prometheus metrics itself - so you don't need a separate `prometheus-varnish-exporter` sidecar. When `--varnishstat-export` is enabled, native Varnish counters from `varnishstat` are exported as `varnish_*` Prometheus metrics on the same `/metrics` endpoint. Use `--varnishstat-export-filter` to limit which counter groups are exported; it takes raw varnishstat group names (e.g. `VBE`, not `backend`), case-insensitively.

Metric names and labels follow the conventions of the de-facto [`prometheus-varnish-exporter`](https://github.com/jonnenauha/prometheus_varnish_exporter), so most Grafana dashboards and Prometheus alerts built for it work unchanged. Known differences:

- No `varnish_version` metric, and no raw `varnish_backend_happy` bitmap (only the derived `varnish_backend_up`)
- Zero-valued counters are omitted (see above)
- Ident label values keep their original case (e.g. `type="Transient"`, where the upstream exporter lowercases to `transient`)
- Groups outside the table below get their own prefix (e.g. `varnish_waiter_*`, `varnish_vcp_*`) instead of being folded into `varnish_main_*`
- `varnish_backend_up` is only emitted once a backend's health is known (see below)
- Additional meta-metrics (`varnish_scrape_duration_seconds`, `varnish_exporter_*`)

When `--varnishstat-export` is enabled, these meta-metrics are emitted regardless of `--varnishstat-export-filter` (`varnish_exporter_json_parse_failures_total` only appears once a parse failure has occurred, since zero counters are omitted):

| Metric | Type | Description |
|--------|------|-------------|
| `varnish_up` | Gauge | Whether the last varnishstat scrape succeeded (1/0) |
| `varnish_scrape_duration_seconds` | Gauge | Duration of the varnishstat scrape |
| `varnish_exporter_total_scrapes` | Counter | Cumulative varnishstat scrape count |
| `varnish_exporter_json_parse_failures_total` | Counter | JSON parse failures during scrapes |

Each varnishstat counter group maps to a metric prefix:

| Group | Metric prefix | Labels | Notes |
|-------|--------------|--------|-------|
| `MAIN` | `varnish_main_*` | | Core cache, session, and worker stats |
| `VBE` | `varnish_backend_*` | `backend`, `server` | Only the newest VCL reload is exported; `server` is always `unknown` on Varnish ≥5.2 |
| `SMA` | `varnish_sma_*` | `type` | Malloc storage (`-s malloc`, including `Transient`) |
| `SMF` | `varnish_smf_*` | `type` | File storage (`-s file`) |
| `LCK` | `varnish_lock_*` | `target` | The four core lock counters, renamed from `lck_*` for readability (see below) |
| `MEMPOOL` | `varnish_mempool_*` | `id` | Per-pool memory statistics |
| `MGT` | `varnish_mgt_*` | | Management process stats |
| *other* (e.g. `WAITER`, `VCP`, `SSY`, `SMU`, VMODs) | `varnish_<group>_*` | `id` | Generic mapping: lowercased group name, ident as `id` |

Special behaviors:

- `varnish_backend_up` (0/1 gauge) comes from bit 0 of the `happy` health-probe bitmap and replaces the raw bitmap. It is only emitted once that backend's bitmap has been non-zero (a probe has run, or Varnish ≥7 marks a probe-less backend healthy). On Varnish 6, backends without a `.probe` never get this series.
- When multiple VCL reloads exist, only backends from the newest reload are exported
- `MAIN.fetch_*` → `varnish_main_fetch{type=...}` and `MAIN.sess_*` → `varnish_main_sessions{type=...}`; `MAIN.s_fetch` / `MAIN.s_sess` are exported as `varnish_main_fetch_total` / `varnish_main_sessions_total`
- `LCK` counters are renamed: `colls` → `lock_collisions`, `creat` → `lock_created`, `destroy` → `lock_destroyed`, `locks` → `lock_operations`; other `LCK` counters (e.g. `dbg_busy`) keep the generic `varnish_lck_*{id=...}` form

#### Status endpoint

The metrics server also serves a `/status` JSON endpoint that returns a snapshot of the current runtime state. This is useful for quick operator inspection without querying Prometheus:

```bash
curl -s http://localhost:9101/status | jq .
```

```json
{
  "version": "1.3.0",
  "goVersion": "go1.27.4",
  "varnishMajorVersion": 8,
  "serviceName": "k8s-httpcache",
  "serviceNamespace": "default",
  "drainEnabled": true,
  "broadcastEnabled": true,
  "startedAt": "2025-01-15T10:30:00Z",
  "uptimeSeconds": 3600.5,
  "frontendCount": 3,
  "backendCounts": {
    "nginx": 2,
    "api": 4
  },
  "valuesCount": 1,
  "secretsCount": 0,
  "lastReloadAt": "2025-01-15T11:29:55Z",
  "reloadCount": 42,
  "varnishdUp": true,
  "tls": {
    "enabled": true,
    "supported": true,
    "configuredCerts": 1,
    "activeCerts": 1,
    "lastReloadAt": "2025-01-15T11:00:00Z",
    "certificates": [
      {
        "name": "frontend",
        "subject": "CN=example.com",
        "dnsNames": ["example.com", "*.example.com"],
        "notAfter": "2026-09-01T00:00:00Z",
        "issuer": "CN=R3,O=Let's Encrypt,C=US"
      }
    ]
  }
}
```

`lastReloadAt` is `null` and `reloadCount` is `0` until the first successful VCL reload after startup; loading the initial VCL is not counted, and neither are failed or skipped (unchanged) reloads. `version` is the release version without a `v` prefix (a commit SHA or `dev` for non-release builds). The `tls` object reports TLS state - `enabled`/`supported` flags, configured vs. active certificate counts, the last certificate (re)load time (`null` if none), and per-certificate metadata (subject, DNS SANs, `notAfter` expiry, issuer) parsed from the loaded leaf certificates; `certificates` is empty when TLS is not configured. Like `/healthz` and `/readyz`, the endpoint only accepts `GET` (other methods, including `HEAD`, get `405`).

#### Health endpoints

The metrics server exposes `/healthz` (liveness) and `/readyz` (readiness) endpoints that report whether varnishd is running. `/healthz` reports healthy once varnishd has started and the initial VCL (and any initial TLS certificates) are loaded, and unhealthy again when the varnishd process exits. `/readyz` additionally verifies that the **first** `--listen-addr` accepts a TCP connection (1s timeout; a wildcard or empty host is dialled as `localhost`), which detects the window where the master is alive but the child worker has crashed and is restarting. Both return `200 ok` when healthy and `503` with a short reason (`varnishd not running`, `not ready`, `not ready: varnish not accepting connections`) when not:

```bash
curl http://localhost:9101/healthz   # ok
curl http://localhost:9101/readyz    # ok
```

Use these in your pod spec to let Kubernetes detect and restart a stuck varnishd process (`livenessProbe`) or stop routing traffic before varnishd is ready (`readinessProbe`). Because `/healthz` returns `503` during startup (which can take up to `--startup-timeout` while waiting for the initial endpoints), pair the liveness probe with a `startupProbe` so the pod is not killed before it finishes starting:

```yaml
startupProbe:
  httpGet:
    path: /healthz
    port: 9101
  periodSeconds: 1
  failureThreshold: 210   # > --startup-timeout (3m)
livenessProbe:
  httpGet:
    path: /healthz
    port: 9101
  periodSeconds: 10
  failureThreshold: 3
readinessProbe:
  httpGet:
    path: /readyz
    port: 9101
  periodSeconds: 5
  failureThreshold: 1
```

Note that `/readyz` cannot verify whether the loaded VCL is correct and Varnish would actually serve traffic as expected. If you need that level of confidence, implement custom readiness logic directly in VCL (e.g. handle a health-check path in `vcl_recv`) and point your `readinessProbe` at Varnish itself.

Both endpoints are available whenever the metrics server is enabled (the default). They are disabled when `--metrics-addr=none`.

### Access logging flags

| Flag | Default | Description |
|------|---------|-------------|
| `--varnishncsa-enabled` | `false` | Enable managed access logging subprocess (see [Access logging](#access-logging)). Alias: `--vinylncsa-enabled`. |
| `--varnishncsa-path` | `varnishncsa` | Path to `varnishncsa` binary (Varnish Cache). For Vinyl Cache, use `--vinylncsa-path` instead. |
| `--varnishncsa-format` | *(Combined)* | Custom log format string (passed as `-F`); see `varnishncsa(1)`. Note: Vinyl Cache uses `%{Vinyl:...}x` instead of `%{Varnish:...}x`. |
| `--varnishncsa-query` | *(all)* | VSL query expression (passed as `-q`) to filter which requests are logged |
| `--varnishncsa-backend` | `false` | Log backend (fetch) requests instead of client requests (passes `-b`) |
| `--varnishncsa-output` | *(stdout)* | Output file path (passed as `-w <file> -a`, i.e. appended); default writes to stdout |
| `--varnishncsa-prefix` | `[access]` + space | Prefix prepended to each log line on stdout (ignored when `--varnishncsa-output` is set) |

### Kubernetes Events

When the `POD_NAME` environment variable is set, k8s-httpcache emits Kubernetes Events visible via `kubectl describe pod` and `kubectl get events`. Set `POD_NAME` using the Downward API:

```yaml
env:
- name: POD_NAME
  valueFrom:
    fieldRef:
      fieldPath: metadata.name
```

The following events are emitted:

| Reason | Type | Description |
|--------|------|-------------|
| `VCLReloaded` | Normal | VCL was loaded/reloaded successfully |
| `VCLTemplateChanged` | Normal | VCL template file change detected on disk |
| `VCLTemplateParseFailed` | Warning | VCL template failed to parse |
| `VCLRenderFailed` | Warning | VCL template render failed |
| `VCLReloadFailed` | Warning | varnishd rejected the new VCL |
| `VCLRolledBack` | Warning | Template rolled back to previous known-good version |
| `TLSCertLoaded` | Normal | Initial frontend TLS certificate(s) loaded at startup |
| `TLSCertReloaded` | Normal | Frontend TLS certificate (re)loaded after a Secret change (rotation) |
| `TLSCertReloadFailed` | Warning | Frontend TLS certificate failed to load (previous certificate stays active) |
| `TLSCertAbsent` | Warning | TLS certificate Secret is empty/deleted; previous certificate kept active |
| `VarnishdExited` | Warning | varnishd process exited unexpectedly |
| `DrainStarted` | Normal | Graceful drain started after receiving a termination signal |
| `DrainCompleted` | Normal | All active connections have drained |
| `DrainTimeout` | Warning | Drain timeout reached, proceeding with forced shutdown |
| `VarnishncsaStartFailed` | Warning | `varnishncsa` failed to start (will retry) |
| `VarnishncsaExited` | Warning | `varnishncsa` exited unexpectedly (will restart) |
| `VarnishncsaRestarted` | Normal | `varnishncsa` restarted after unexpected exit |
| `VarnishncsaCrashLoop` | Warning | `varnishncsa` exceeded maximum consecutive crashes, giving up |

Events require RBAC permission to `create` and `patch` the `events` resource (see [RBAC](#rbac)). If the permission is missing, a single warning is logged and the service continues without event recording.

### Drain flags

| Flag | Default | Description |
|------|---------|-------------|
| `--drain` | `false` | Enable graceful connection draining on shutdown (see [Graceful shutdown](#graceful-shutdown--zero-downtime-deploys)) |
| `--drain-delay` | `15s` | Delay after marking backend sick before polling for active sessions (only effective when `--drain` is enabled) |
| `--drain-poll-interval` | `1s` | Poll interval for active sessions during graceful drain (only effective when `--drain` is enabled) |
| `--drain-timeout` | `0` | Max time to wait for active sessions to reach 0 (only effective when `--drain` is enabled). Default `0` skips session polling. Set to a positive duration (e.g. `30s`) to poll and wait for connections to close. |

### Template flags

| Flag | Default | Description |
|------|---------|-------------|
| `--template-delims` | `<< >>` | Template delimiters as a space-separated pair (e.g. `"<< >>"` or `"{{ }}"`); must be exactly two different tokens |
| `--template-funcs` | `sprig` | Template function library: `"sprig"` ([Sprig](https://masterminds.github.io/sprig/)) or `"sprout"` ([Sprout](https://docs.atom.codes/sprout)) |
| `--zone` | | Topology zone of this Varnish pod (overrides auto-detection from `NODE_NAME`). See [Topology-aware routing](#topology-aware-routing). |

### Timing and logging flags

| Flag | Default | Description |
|------|---------|-------------|
| `--debounce` | `2s` | Default debounce duration for all change events (frontend, backend, and TLS groups; the per-group flags below override it) |
| `--debounce-max` | `0` | Maximum debounce duration before a reload is forced (`0` disables; only effective when events arrive within the `--debounce` window). When greater than `0`, every group's max must be ≥ that group's debounce (checked after inheritance). |
| `--frontend-debounce` | *(uses `--debounce`)* | Debounce duration for frontend (`--service-name`) changes; overrides `--debounce` for the frontend group |
| `--frontend-debounce-max` | *(uses `--debounce-max`)* | Maximum debounce duration for frontend changes; overrides `--debounce-max` for the frontend group |
| `--backend-debounce` | *(uses `--debounce`)* | Debounce duration for backend (`--backend`, `--backend-selector`, `--values`, `--secrets`, `--values-dir`, template) changes; overrides `--debounce` for the backend group |
| `--backend-debounce-max` | *(uses `--debounce-max`)* | Maximum debounce duration for backend changes; overrides `--debounce-max` for the backend group |
| `--tls-cert-debounce` | *(uses `--debounce`)* | Debounce duration for `--tls-cert` Secret changes; overrides `--debounce` for the TLS certificate group |
| `--tls-cert-debounce-max` | *(uses `--debounce-max`)* | Maximum debounce duration for `--tls-cert` changes; overrides `--debounce-max` for the TLS certificate group |
| `--shutdown-timeout` | `30s` | Time to wait for varnishd to exit before sending SIGKILL (`0` waits indefinitely). Also bounds the metrics server drain on shutdown. |
| `--startup-timeout` | `3m0s` | Max time to wait for the initial endpoint snapshot from all watchers before giving up and exiting; guards against a hung startup when the Kubernetes API is unreachable (`0` disables the limit) |
| `--kube-api-timeout` | `30s` | Timeout for one-shot Kubernetes API calls made at startup (node zone lookup, pod UID lookup); does not affect informer watches (`0` disables the limit) |
| `--vcl-template-watch-interval` | `5s` | Poll interval for VCL template file changes (only effective when `--file-watch` is enabled) |
| `--file-watch` | `true` | Watch the **VCL template** file for changes (disable with `--file-watch=false`). Also the default for `--values-dir-watch`. |
| `--values-dir-watch` | follows `--file-watch` | Watch `--values-dir` directories for changes, **independently** of the VCL template. Set explicitly to decouple values-dir reloads from VCL-template reloads. |
| `--vcl-reload-retries` | `3` | Max retry attempts for `vcl.load` failures (`0` disables retries) |
| `--vcl-reload-retry-interval` | `2s` | Wait between `vcl.load` retry attempts |
| `--vcl-kept` | `0` | Number of old VCL objects to retain after reload (`0` discards all) |
| `--debounce-latency-buckets` | `0.01,0.05,0.1,0.25,0.5,1,2.5,5,10` | Comma-separated histogram bucket boundaries (seconds) for `debounce_latency_seconds` |
| `--log-level` | `INFO` | Log level: `DEBUG`, `INFO`, `WARN`, `ERROR` |
| `--log-format` | `text` | Log format: `text`, `json` |

### Process sandbox flags

| Flag | Default | Description |
|------|---------|-------------|
| `--landlock` | `true` | Restrict the controller with Landlock once varnishd runs (see [Process sandbox](#process-sandbox)). Disable with `--landlock=false`. |
| `--seccomp` | `true` | Install the controller's seccomp filter once varnishd runs (see [Process sandbox](#process-sandbox)). Disable with `--seccomp=false`. |
| `--varnishd-landlock` | `true` | Start varnishd under its own Landlock policy: no access to the controller's Kubernetes credentials, execution only of varnishd, the shell, `rm` and the C toolchain (see [Confining varnishd](#confining-varnishd)). Disable with `--varnishd-landlock=false`. |

### Tuning debounce

In a typical Kubernetes deployment, endpoint changes arrive in bursts - for example when a `Deployment` scales up/down or a rolling update replaces pods. The `--debounce` and `--debounce-max` flags control how these bursts are batched into VCL reloads.

**Why two settings?** `--debounce` alone handles short bursts well: it waits for a quiet period before reloading, so a flurry of near-simultaneous changes produces a single reload. But during a sustained stream of events - e.g. a rolling update replacing pods one at a time every few seconds - there is never a quiet period long enough for the debounce timer to fire. `--debounce-max` solves this by putting an upper bound on how long the system will wait. Together, the two settings give you the best of both worlds: short bursts are coalesced into one reload (thanks to `--debounce`), while prolonged activity still triggers periodic reloads (thanks to `--debounce-max`). Setting both to the same value would effectively disable the coalescing benefit - every burst would trigger a reload after exactly that duration, even if waiting just a little longer would have captured all changes in a single reload.

**Recommended starting point:**

```
--debounce=2s --debounce-max=10s
```

- `--debounce=2s` (the default) coalesces rapid-fire endpoint updates into a single reload. Most rolling updates emit several changes within a few seconds, so 2s is a good balance between responsiveness and avoiding unnecessary reloads.
- `--debounce-max=10s` caps the total wait. Without it, a long rolling update (e.g. replacing 100 pods one by one) can keep resetting the debounce timer indefinitely, leaving Varnish with a stale backend list for the entire rollout. With `--debounce-max=10s`, a reload is forced at least every 10 seconds during sustained activity.

**When to adjust:**

| Situation | Suggestion                                                                                     |
|-----------|------------------------------------------------------------------------------------------------|
| Small clusters with few pods | Lower both values (e.g. `--debounce=1s --debounce-max=5s`) for faster convergence              |
| Large clusters or slow rollouts (100+ pods) | Raise `--debounce-max` above the `10s` starting point (e.g. `15s`–`30s`, but below the backends' preStop / grace period) to batch more changes per reload and reduce VCL churn |
| Near-instant convergence required | `--debounce=500ms --debounce-max=2s`, at the cost of more frequent reloads                     |

**Caution:** Setting either value too high can cause Varnish to keep routing requests to pods that have already been terminated or are no longer accepting traffic. During a rolling update, Kubernetes removes old pods while adding new ones - if the VCL reload is delayed too long, Varnish's backend list becomes stale and requests to removed pods will fail with backend connection errors. Ideally, keep `--debounce-max` shorter than any `preStop` sleep or graceful shutdown timeout configured on your backend pods - this ensures Varnish updates its backend list before the old pods actually stop accepting connections.

**Per-source overrides:** By default, all event sources share the same debounce settings. If your frontend and backend update patterns differ - e.g. frontends are stable while backends scale frequently - or the preStop / graceful shutdown timeouts are different between the frontend pods (k8s-httpcache/Varnish) and the backends, you can set independent timers with `--frontend-debounce` / `--frontend-debounce-max` and `--backend-debounce` / `--backend-debounce-max`. The frontend group covers `--service-name` endpoint changes; the backend group covers `--backend`, `--backend-selector`, `--values`, `--secrets`, `--values-dir`, and VCL template changes. When either timer fires, VCL reloads atomically with all latest state, clearing both timers. When not set, these flags inherit from `--debounce` / `--debounce-max`. `--tls-cert` rotations use a separate third group (`--tls-cert-debounce` / `--tls-cert-debounce-max`) that installs certificates without a VCL reload and is not cleared by VCL reloads.

```
--debounce=2s --debounce-max=10s \
--backend-debounce=500ms --backend-debounce-max=2s
```

This gives the backend group a faster 500ms debounce while the frontend group keeps the global 2s/10s settings. The frontend debounce settings must then be synchronized with the preStop / graceful shutdown durations of the k8s-httpcache/Varnish pods, and the backend debounce settings need to fit the backends' preStop / graceful timeouts.

### VCL retention

Every time Varnish reloads, a new VCL object is created (e.g. `kv_reload_1`, `kv_reload_2`, …). The previously active VCL moves to the "available" state. Over time these old objects accumulate and consume memory inside Varnish.

The `--vcl-kept` flag controls how many old VCL objects are retained after each reload:

| Value | Behaviour |
|-------|-----------|
| `0` (default) | All old available VCL objects are discarded immediately after reload |
| `N` (e.g. `3`) | The `N` most recent available VCL objects are kept; older ones are discarded |

Only VCLs created by k8s-httpcache (`kv_reload_N`) in the `available` state are considered. The initial `boot` VCL, VCL labels and their targets, and VCLs loaded by hand are never discarded.

Cleanup runs synchronously right after every successful reload and is best-effort - a failed discard is logged as a warning but does not affect the reload itself.

**When to increase `--vcl-kept`:** Keeping one or more old VCL objects allows Varnish to finish processing in-flight requests that reference the previous VCL before it is discarded. In practice the default of `0` works well because Varnish internally holds a reference to any VCL that has active requests, preventing it from being freed until those requests complete. Increasing `--vcl-kept` can be useful for debugging (e.g. inspecting previous VCL versions via `varnishadm vcl.show`) or as extra safety margin in high-traffic environments.

### Passing arguments to varnishd

Use the `--` separator to pass arguments directly to `varnishd`:

```bash
k8s-httpcache \
  --service-name=k8s-httpcache \
  --namespace=default \
  --vcl-template=/etc/k8s-httpcache/vcl.tmpl \
  --backend=nginx:nginx \
  -- \
  -s default,1M \
  -t 5s \
  -p default_grace=0s \
  -p timeout_idle=75s
```

### Varnish Cache vs Vinyl Cache

k8s-httpcache supports both [Varnish Cache](https://varnish-cache.org/) (versions 6, 7, 8, 9 and trunk) as well as the new [Vinyl Cache](https://vinyl-cache.org/). Compared to Varnish Cache, Vinyl Cache renamed all executables from `varnish*` to `vinyl*`:

| Varnish Cache | Vinyl Cache |
|---------------|----------------|
| `varnishd` | `vinyld` |
| `varnishadm` | `vinyladm` |
| `varnishstat` | `vinylstat` |
| `varnishncsa` | `vinylncsa` |

**Selection priority:**

1. **Explicit vinyl flags** (`--vinyld-path`, `--vinyladm-path`, `--vinylstat-path`, `--vinylncsa-path`) - always take precedence. When any vinyl flag is set, all binaries without a vinyl flag default to the vinyl names (e.g. setting only `--vinyld-path` also switches admin, stat, and ncsa to `vinyladm`, `vinylstat`, `vinylncsa`), and any `--varnish*-path` flags are ignored.
2. **Explicit varnish flags** (`--varnishd-path`, `--varnishadm-path`, `--varnishstat-path`, `--varnishncsa-path`) - honoured when no vinyl flags are set. Auto-detection is skipped.
3. **Auto-detection** - when no path flags are set explicitly, k8s-httpcache checks whether `vinyld` is available on `PATH`. If found, all binaries switch to their vinyl names. Otherwise, the varnish defaults are used.

In most cases, no path flags are needed - auto-detection handles the selection based on your container image. If your image contains both Varnish and Vinyl binaries and you want to force one, set the appropriate flags.

**Vinyl Cache differences to be aware of:**

- Access log format tags use `%{Vinyl:...}x` instead of `%{Varnish:...}x` (see `vinylncsa(1)`)
- HTTP response headers change: `X-Varnish` becomes `X-Vinyl`, the `Server` and `Via` headers say `Vinyl-Cache`
- Filesystem paths change (e.g. `/var/lib/varnish` becomes `/var/lib/vinyl-cache`, `/etc/varnish` becomes `/etc/vinyl-cache`)
- The daemon runs as user `vinyl` instead of `varnish`

### Varnish 6 notes

In the official `varnish:6.0` image, `varnishd`, `varnishadm`, `varnishstat`, and `varnishncsa` on `$PATH` are wrapper scripts that always inject `-n /var/lib/varnish`. That breaks `varnishd -V` (used to detect the version at startup), and the [process sandbox](#process-sandbox) does not let a wrapper run the programs it starts. Point every path flag at the real binary:

```
--varnishd-path=/usr/sbin/varnishd
--varnishadm-path=/usr/bin/varnishadm
--varnishstat-path=/usr/bin/varnishstat
--varnishncsa-path=/usr/bin/varnishncsa   # only with --varnishncsa-enabled
```

Varnish 6 also does not default to `/var/lib/varnish` as working directory. Pass `-n` explicitly via the `--` separator; k8s-httpcache forwards the `-n` value to varnishadm, varnishstat, and varnishncsa automatically, so all of them use the same working directory. Use `/var/lib/varnish`, the directory the image's wrappers hard-code:

```
-- -n /var/lib/varnish
```

> **Note:** Vinyl Cache does not have the wrapper-script issue described above.

## Backend specification

Format: `name:[namespace/]service[:port]`

| Part | Required | Description |
|------|----------|-------------|
| `name` | yes | Template key used in VCL (e.g. `nginx`, `api`); must be unique across `--backend` flags and must not contain `:`. Names are not otherwise validated - a name with `-` or `.` must be accessed as `index .Backends "my-api"` in templates and is awkward in VCL identifiers, so prefer letters, digits, and `_`. |
| `namespace/` | no | Kubernetes namespace; defaults to `--namespace` if omitted |
| `service` | yes | Kubernetes Service name (RFC 1123 label) |
| `port` | no | Numeric port (1-65535), named port (IANA service name: lowercase alphanumerics and `-`, at most 15 characters), or omitted for first EndpointSlice port |

### Port resolution

- **Numeric port** (e.g. `:3000`) - used as-is as the **pod (target) port**, not the Service `port`, since endpoints are pod addresses
- **Named port** (e.g. `:http`) - the Service port name, resolved to its target port number via the EndpointSlice
- **Omitted** - the first port from the EndpointSlice is used

If a named port matches nothing (or the EndpointSlice declares no port), endpoints are rendered with port `0` and a warning is logged. If the Service does not exist, the backend has no endpoints and a warning is logged.

### Examples

```
--backend=nginx:nginx              # first EndpointSlice port
--backend=api:my-svc:3000          # numeric port
--backend=api:my-svc:http          # named port
--backend=api:staging/my-svc:8080  # cross-namespace with numeric port
```

### Cross-namespace backends

Use the `namespace/service` syntax to reference a service in another namespace:

```
--backend=api:other-ns/my-service:8080
```

This requires a Role and RoleBinding in the target namespace granting list/watch on services and endpointslices to the k8s-httpcache ServiceAccount. See [RBAC](#rbac).

### ExternalName services

When a backend points to an ExternalName service, the hostname from the `externalName` field is used directly as the endpoint, and the endpoint's `.Name` is `external`. Specify a numeric port; if omitted, port 80 is used with a warning. Named ports cannot be resolved (there is no EndpointSlice to resolve them from): an error is logged and the backend has no endpoints.

## Dynamic backend discovery

The `--backend-selector` flag enables automatic backend discovery using Kubernetes label selectors. Instead of listing each backend explicitly with `--backend`, you specify a label selector and k8s-httpcache watches for matching Services, automatically adding and removing backends as Services appear or disappear.

Format: `[namespace//]selector[:port]`

| Part | Required | Description |
|------|----------|-------------|
| `namespace//` | no | Kubernetes namespace to watch. Use `*//` to watch all namespaces (needs [cluster-wide RBAC](#cluster-wide-backend-discovery)). Defaults to `--namespace` when omitted. An empty namespace (`//…`) is rejected. |
| `selector` | yes | Kubernetes label selector (e.g. `app=myapp`, `tier=backend,env=prod`). Standard `key=value` and set-based syntax are supported. Must not be empty. |
| `:port` | no | Port override applied to all discovered Services: numeric (e.g. `8080`) or named (e.g. `http`). Everything after the last `:` is treated as the port. When omitted, the first EndpointSlice port is used. |

### How discovery works

Discovered Services are merged into `.Backends` keyed by their Service name. For example, a Service named `api_v2` matching the selector appears in templates as `.Backends.api_v2`, exactly like an explicit `--backend=api_v2:api_v2` would. Service names containing `-` (e.g. `api-v2`) must be accessed with `index .Backends "api-v2"`, since Go templates do not allow `-` in field names.

Explicit `--backend` names take priority - if a discovered Service has the same name as an explicit backend, the discovered Service is skipped. This lets you pin specific backends while still discovering the rest dynamically.

Because backends are keyed by the bare Service name, same-named Services in different namespaces (e.g. with `*//` or overlapping selectors) collide: within one selector the lowest `namespace/name` wins, and across selectors the first one to claim the name wins. The others are skipped with a warning and adopted only when the winner goes away.

Service labels and annotations are available on each `BackendGroup` via `.Labels` and `.Annotations`. This enables conditional VCL logic based on Service metadata:

```vcl
<< range $name, $bg := .Backends >>
  << if eq (index $bg.Labels "tier") "premium" >>
    # premium backend logic
  << end >>
<< end >>
```

Annotations work the same way:

```vcl
<< range $name, $bg := .Backends >>
  << if index $bg.Annotations "example.com/cache-ttl" >>
    # annotation-based routing logic
  << end >>
<< end >>
```

Both explicit `--backend` and discovered `--backend-selector` backends have their Service labels and annotations available on the `BackendGroup` (`.Labels` and `.Annotations`). A missing key prints as `<no value>`, so use `index $bg.Labels "tier" | default ""` when rendering a value directly into VCL.

### Lifecycle

- **Startup**: All Services matching the selector at startup are discovered during the initial reconciliation and included in the first VCL render.
- **New Services**: When a new matching Service appears, a child EndpointSlice watcher is spawned and a VCL reload is triggered once its endpoints are known.
- **Removed Services**: When a matching Service is deleted or its labels no longer match the selector, its `BackendGroup` is removed from `.Backends` and a VCL reload is triggered.
- **Label/annotation changes**: When a Service's labels or annotations change (but still match the selector), the `BackendGroup`'s `.Labels` and `.Annotations` are updated and a VCL reload is triggered.

ExternalName services discovered via `--backend-selector` follow the same rules as explicit ExternalName backends: the `externalName` hostname is used directly, and a numeric `--backend-selector` port override is required (otherwise port 80 is used with a warning).

### Examples

```
# Discover backends in the default namespace matching app=myapp
--backend-selector=app=myapp

# Discover backends in a specific namespace with a port override
--backend-selector=staging//tier=backend:8080

# Discover backends across all namespaces
--backend-selector=*//app.kubernetes.io/part-of=my-system

# Multiple selectors can be combined
--backend-selector=app=api --backend-selector=app=worker
```

## Listen address specification

Format: `[name=][host]:port[,proto...]`

| Part | Required | Description |
|------|----------|-------------|
| `name=` | no | Identifier for the listen address (used by `--broadcast-target-listen-addr`); must be non-empty and unique |
| `host` | no | Bind address (IP or hostname; IPv6 in brackets, e.g. `[::1]:8080`); omit to listen on all interfaces |
| `port` | yes | Numeric port (1-65535) |
| `proto` | no | Protocol passed to Varnish (`HTTP`, `PROXY`, or `https` - the latter needs Varnish 9+); Varnish accepts at most one protocol per listen address. k8s-httpcache passes the value through without validating it and matches `PROXY`/`https` case-insensitively for its own checks. |

Any `--listen-addr` replaces the default `http=:8080,HTTP`; it is not added to it.

Unix domain sockets are also accepted (`[name=]/path/to.sock[,proto...]` or an abstract socket `@name`) and passed through to varnishd. A socket cannot be the first `--listen-addr` (the [readiness probe](#health-endpoints) dials the first listener over TCP) or the broadcast target.

### Examples

```
--listen-addr=http=:8080,HTTP                # named, all interfaces, HTTP protocol (default)
--listen-addr=:9090                           # unnamed, all interfaces
--listen-addr=admin=127.0.0.1:6082           # named, loopback only
--listen-addr=proxy=0.0.0.0:8080,PROXY       # PROXY protocol (e.g. behind an NLB or HAProxy)
```

A `PROXY` listener expects a PROXY-protocol preamble and drops plain HTTP sessions, and an `https` listener expects a TLS handshake, so neither can be the [broadcast](#broadcast-server) fan-out target (the fan-out speaks plain HTTP): keep an `HTTP` listener as the first `--listen-addr` (or name one with `--broadcast-target-listen-addr`). Otherwise startup fails with a message pointing at the offending listener, unless the broadcast server is disabled with `--broadcast-addr=none`.

## Values specification

Format: `name:[namespace/]configmap`

| Part | Required | Description |
|------|----------|-------------|
| `name` | yes | Template key, accessible as `.Values.<name>.<key>` |
| `namespace/` | no | Kubernetes namespace; defaults to `--namespace` if omitted |
| `configmap` | yes | Kubernetes ConfigMap name to watch |

Each ConfigMap `data` value (which Kubernetes stores as a string) is YAML-parsed into its natural type: plain strings stay strings, integers become `int64`, other numbers `float64`, booleans become booleans, and structured YAML (maps, lists) becomes nested `map[string]any` / `[]any`. The parsed data is exposed under `.Values.<name>`. When the ConfigMap is updated, the VCL template is re-rendered and Varnish is reloaded (after debounce). If the ConfigMap does not exist, an empty map is used. `binaryData` is ignored; only `data` is read.

Parsing follows YAML 1.1 rules, so watch for these edge cases:

- `yes`/`no`/`on`/`off`/`y`/`n` become booleans and `null`/`~` becomes nil (rendered as `<no value>`) - quote such values if you mean the string
- Values that YAML parsing would alter (leading zeros like `0755`, trailing decimal zeros like `1.10`, hex like `0x1F`, exponents like `1e3`, and empty values) are kept verbatim as strings
- A value that is not valid YAML is passed through as the raw string

`name` must be unique across `--values` and `--values-dir` (they share `.Values`).

### Examples

```
--values=tuning:my-tuning-cm           # default namespace
--values=config:staging/app-config     # cross-namespace
```

Using values in a VCL template (flat string value):

```vcl
sub vcl_backend_response {
  set beresp.ttl = << index .Values.tuning "ttl" | default "120" >>s;
}
```

Structured YAML values are also supported. For example, given a ConfigMap:

```yaml
data:
  server: |
    host: example.com
    port: 8080
```

The nested fields are accessible in the template:

```vcl
set req.http.X-Origin = "<< .Values.config.server.host >>:<< .Values.config.server.port >>";
```

### Cross-namespace values

Use the `namespace/configmap` syntax to reference a ConfigMap in another namespace. This requires a Role and RoleBinding granting `list` and `watch` on `configmaps` in the target namespace. See [RBAC](#rbac).

## Secrets specification

Format: `name:[namespace/]secret`

| Part | Required | Description |
|------|----------|-------------|
| `name` | yes | Template key, accessible as `.Secrets.<name>.<key>` |
| `namespace/` | no | Kubernetes namespace; defaults to `--namespace` if omitted |
| `secret` | yes | Kubernetes Secret name to watch |

Each Secret `data` value (which Kubernetes stores as `[]byte`) is converted to a string and YAML-parsed into its natural type, just like `--values` (including the YAML 1.1 edge cases). The parsed data is exposed under `.Secrets.<name>`; `name` must be unique across `--secrets` flags. When the Secret is updated, the VCL template is re-rendered and Varnish is reloaded (after debounce). If the Secret does not exist, an empty map is used.

### Examples

```
--secrets=auth:my-api-keys              # default namespace
--secrets=creds:staging/origin-tokens   # cross-namespace
```

Using secrets in a VCL template:

```vcl
sub vcl_backend_fetch {
  set bereq.http.Authorization = "Bearer << index .Secrets.auth "api-key" >>";
}
```

### Cross-namespace secrets

Use the `namespace/secret` syntax to reference a Secret in another namespace. This requires a Role and RoleBinding granting `list` and `watch` on `secrets` in the target namespace. See [RBAC](#rbac).

### Security considerations

Secret values are rendered directly into VCL and passed to Varnish, so it is important to understand where they can appear:

- **Rendered VCL on disk.** The rendered VCL is written to a temporary file that Varnish reads during `vcl.load`. The file is deleted immediately after use. In a Kubernetes deployment, the `/tmp` directory should be an `emptyDir` volume with `medium: Memory` (see [Security context](#security-context)) so that rendered VCL is never written to persistent storage.
- **Request and response headers.** If your VCL template sets a secret value as an HTTP header (e.g. `bereq.http.Authorization`), that header is visible to backend services and may appear in their access logs. Similarly, secrets placed on response headers (e.g. `resp.http.*`) are visible to clients and any intermediary proxies that log headers. Only set secrets on headers that are strictly necessary, and ensure that both upstream and downstream services treat those headers as sensitive.
- **Varnish process output and error messages.** When VCL compilation fails, `varnishd` and `varnishadm` may include VCL source lines - containing rendered secrets - in their error output. k8s-httpcache automatically redacts all known secret values (6 bytes or longer) from varnishd and varnishncsa output, varnishadm responses, error messages, and Kubernetes Events. TLS private keys from `--tls-cert` are redacted as well. This protects against accidental exposure in logs, but the redactor only covers values it knows about - secrets must be loaded via `--secrets` to be redacted. Values read from mounted directories via `--values-dir` are **not** redacted, even if the directory is a mounted Secret.
- **Varnish shared memory log (VSL).** Varnish logs request and response headers to its shared memory log, accessible via `varnishlog` / `varnishncsa`. If a secret is set on a header, it will appear in VSL. This is outside the control of k8s-httpcache. If you expose VSL tooling, be aware that header values may contain secrets.

### Process sandbox

On Linux, k8s-httpcache sandboxes itself with [Landlock](https://docs.kernel.org/userspace-api/landlock.html) and a seccomp filter once varnishd has started (and every listener is bound). Container seccomp profiles such as Kubernetes `RuntimeDefault` can't restrict which files a process opens or executes, so k8s-httpcache adds this on top. Both layers are on by default. `--landlock=false` and `--seccomp=false` turn one off, with a startup warning.

The sandbox covers the controller and the `varnishadm`, `varnishstat` and `varnishncsa` processes it starts, which inherit it. varnishd is started before it and gets a separate, looser policy of its own (see [Confining varnishd](#confining-varnishd)).

- **Landlock** (best effort):
  - Files are limited to what the configuration needs: read-write for the temp directory (`$TMPDIR`, default `/tmp`: rendered VCL files and the TLS certificate directory) and the directory of `--varnishncsa-output`; read-write (no create) for `/dev/null`; read-only for the directory holding `--vcl-template`, every `--values-dir`, varnishd's working directory (read from the running varnishd, so `-n`, `VARNISH_DEFAULT_N`/`VINYL_DEFAULT_N` and the image's built-in default all apply), the directory holding varnishd's `-S` secret file (varnishadm reads it), the service account directory (`/var/run/secrets/kubernetes.io/serviceaccount`), the kubeconfig file when running outside a cluster, the resolver files in `/etc` (and the directory a symlinked `/etc/resolv.conf` points into), `/proc/self` and `/proc/stat` (the process metrics), and what the dynamic loader reads to start the helpers: `/lib`, `/lib64`, `/usr/lib`, `/usr/lib64`, `/usr/local/lib`, `/usr/share/zoneinfo`, `/etc/ld.so.cache`, `/etc/localtime`, plus the directories from `LD_LIBRARY_PATH`, the helpers' RPATH/RUNPATH, `/etc/ld.so.conf` (and its includes) and `/etc/ld-musl-*.path`, so a Varnish installed under `/opt` works too, and `TZ`/`TZDIR` when they name a file or directory. Symlinks are resolved at startup. The template, values and secret files are granted as the directory that holds them, so ConfigMap and Secret volumes keep working across updates.
  - Only the `--varnishadm-path`/`--vinyladm-path` and `--varnishstat-path`/`--vinylstat-path` binaries (and `--varnishncsa-path`/`--vinylncsa-path` with `--varnishncsa-enabled`) can be executed, found on `PATH` like the controller runs them, plus their ELF interpreter (the dynamic loader), or a `#!` script's interpreter. Nothing a wrapper script runs in turn is allowed (startup warns about a script helper), so point the path flags at the real binaries; see [Varnish 6 notes](#varnish-6-notes).
  - With Landlock ABI 4+, TCP `bind` is limited to the metrics and broadcast ports. Outgoing connections are not restricted (the API server, broadcast fan-out, varnishd's admin port).
  - With ABI 6+, the sandbox can't connect to abstract unix sockets outside it. Signals are **not** scoped: the controller must keep signalling varnishd.
- **seccomp:** `listen` fails with `EPERM` (every listener already listens; Landlock checks only `bind`, and `listen` on an unbound socket would bind a random port without one), and so do Multipath TCP sockets (Landlock's TCP rules don't cover MPTCP), `io_uring_setup` (io_uring can create sockets out of seccomp's sight), and all syscalls made through another ABI (i386 `int 0x80`, x32 on amd64, AArch32 on arm64). `execve` stays allowed (Landlock limits what can be executed).

What this stops: a compromised controller (for example through the broadcast server or a malicious API response) can't read files outside the list (other mounted secrets, the cache's storage files), can't write outside the temp directory, can't run anything but the cache's own CLI tools, and can't open a new listener. What it doesn't stop: anything the controller itself may do, including reading the service account token and talking to the Kubernetes API with its RBAC. Treat it as one layer next to the read-only, non-root, no-capabilities container and a NetworkPolicy.

#### Confining varnishd

varnishd parses untrusted HTTP traffic, and it runs in the same container, as the same user, as the controller. Code execution in varnishd would otherwise give an attacker the controller's Kubernetes credentials. With `--varnishd-landlock` (the default, on Linux), the controller starts varnishd through its own binary: that process confines itself with Landlock and then executes varnishd, which keeps the confinement, as do the cache child and the C compiler varnishd runs for every VCL load.

- **Files:** varnishd (and everything it starts) can't access the service account directory (`/var/run/secrets/kubernetes.io/serviceaccount`) or, outside a cluster, the kubeconfig. Everything else stays as accessible as before, so VCL keeps working unchanged: `std.fileread()`, `include`, vmods, `-s file` storage, its working directory. (Landlock can only grant, so "everything else" is a rule on every directory entry along the denied path's ancestors, `/`, `/run` and `/run/secrets`; a file created later directly in one of those directories is not accessible to varnishd.) Without a mounted token (`automountServiceAccountToken: false`) nothing is denied.
- **Execution:** only varnishd, the shell and `rm` (varnishd runs `cc_command` through `/bin/sh -c` and cleans its working directory with `rm -rf`; without the shell it doesn't start), and the C toolchain of every compiler driver found on `PATH` (`cc`, `gcc`, `clang`, and the programs a `-p cc_command=...` names): the driver, `cc1`, `collect2`, `as` and `ld` as the driver reports them (`-print-prog-name`), each with its ELF interpreter. A `cc_command` program that isn't found is a startup warning; a VCL compile that needs another program fails with `Permission denied` (turn the confinement off, or put that program in `cc_command`). On Alpine-based images `sh`, `rm` and most other tools are the same `/bin/busybox` binary, so execution is limited much less there.
- **Process memory:** Landlock doesn't let a confined process ptrace a process outside its domain, so varnishd can't read the controller's memory, environment or open files through `/proc/<pid>/` either (and from there the token).

This stops code running in varnishd from taking the controller's Kubernetes identity and from running arbitrary programs (on Debian-based images). It doesn't stop that code from doing anything varnishd itself may do: reading the rendered VCL (and the secrets in it) and the TLS keys, serving or poisoning cached content, or connecting wherever the network allows. Landlock doesn't restrict memory mapped as executable, so it isn't a barrier to code execution itself. The log shows `sandbox: varnishd confined by Landlock` with the denied paths and the executable files when varnishd starts.

Landlock needs `CONFIG_SECURITY_LANDLOCK` and `landlock` in the active LSM list (most distribution kernels; check `cat /sys/kernel/security/lsm`). Each ABI level adds restrictions, and k8s-httpcache uses whatever the kernel offers:

| ABI | Kernel | Adds |
|---|---|---|
| 1 | 5.13 | file system rules (incl. execute) |
| 2 | 5.19 | renaming and linking across directories |
| 3 | 6.2 | truncation |
| 4 | 6.7 | TCP bind |
| 5 | 6.10 | `ioctl` on device files |
| 6 | 6.12 | abstract unix socket scope (k8s-httpcache doesn't scope signals) |
| 7+ | 6.15+ | audit-log controls and further rights; from ABI 9, connecting to pathname unix sockets is denied too |

ABI 6+ also needs the kernel's fix for the signal-scoping erratum; otherwise k8s-httpcache (via go-landlock) uses ABI 5. Distribution kernels may backport features. Without Landlock, or without seccomp, the controller logs a warning and runs anyway. That includes a container runtime whose seccomp profile still blocks the `landlock_*` syscalls (older Docker and containerd default profiles). After varnishd started, the log shows what is active: `msg="process sandbox applied" sandbox=landlock:v6+seccomp` (`sandbox=seccomp` without Landlock, `sandbox=off` with both layers disabled, or on other operating systems). The line before it, `sandbox: Landlock enforced`, lists the enforced ABI, the kernel's ABI and every path and port granted.

If something fails with `permission denied` on Linux, the controller or a helper opened a path that isn't on the list (for example a kubeconfig with an exec credential plugin when running outside a cluster, or a helper binary that is a script with an unusual interpreter). Set `--landlock=false` to confirm, and please report it.

## Serving static files

Varnish can serve small static assets - `robots.txt`, a health/version JSON, a
maintenance page, a bit of CSS - directly from memory via the `std` VMOD's
[`std.fileread`](https://varnish-cache.org/docs/trunk/reference/vmod_std.html#std-fileread),
with no backend involved. The Helm chart lets you declare those files in
`values.yaml`; you add a small snippet to your VCL to route requests to them.

### Declare the files in the chart

The `staticFiles` value renders a ConfigMap and mounts it read-only into the
Varnish container:

```yaml
staticFiles:
  enabled: true
  # Sibling of /etc/k8s-httpcache (the VCL mount) - must not be nested under it.
  mountPath: /etc/k8s-httpcache-static
  files:
    robots.txt: |
      User-agent: *
      Disallow:
    health.json: |
      {"status":"ok"}
```

Each key becomes a file under `mountPath` (e.g.
`/etc/k8s-httpcache-static/robots.txt`). To load a file from disk at install
time instead of inlining it, use `--set-file`:

```sh
helm upgrade --install my-release oci://ghcr.io/hbtgmbh/charts/k8s-httpcache \
  --set staticFiles.enabled=true \
  --set-file 'staticFiles.files.robots\.txt=./robots.txt'
```

To mount a ConfigMap you manage yourself (for example one synced by an external
tool), set `staticFiles.existingConfigMap` instead of `files`; its keys are the
filenames available under `mountPath`.

### Serve them from VCL

Add a branch to `vcl_recv` and a `vcl_synth` in `vclTemplateContent`. The
`import std;` line is already present in the default template. A sentinel status
code (`700`) plus a reason string (`"static"`) keeps this separate from the
readiness and PURGE synth responses:

```vcl
sub vcl_recv {
  call handle_readiness;

  if (req.url == "/robots.txt") {
    return (synth(700, "static"));
  }
  # ... existing PURGE / routing ...
}

sub vcl_synth {
  if (resp.reason == "static") {
    set resp.status = 200;
    set resp.reason = "OK";
    if (req.url == "/robots.txt") {
      set resp.http.Content-Type = "text/plain; charset=utf-8";
      set resp.body = std.fileread("/etc/k8s-httpcache-static/robots.txt");
    }
    return (deliver);
  }
}
```

Set the body with `set resp.body = ...;`, not `synthetic(...)`: Varnish 9.1
removed `synthetic()`, while `set resp.body` works on every supported version.

Defining `sub vcl_synth` only *prepends* to Varnish's built-in handler, so synth
responses whose reason is not `"static"` (readiness, PURGE, errors) fall through
to the default behaviour unchanged. For several files, extend the inner `if`:

```vcl
sub vcl_synth {
  if (resp.reason == "static") {
    set resp.status = 200;
    set resp.reason = "OK";
    if (req.url == "/robots.txt") {
      set resp.http.Content-Type = "text/plain; charset=utf-8";
      set resp.body = std.fileread("/etc/k8s-httpcache-static/robots.txt");
    } else if (req.url == "/health.json") {
      set resp.http.Content-Type = "application/json";
      set resp.body = std.fileread("/etc/k8s-httpcache-static/health.json");
    }
    return (deliver);
  }
}
```

### Caveats

- **Updates require a pod restart.** `std.fileread` reads each file once and caches
  its content for the **varnishd process lifetime** - the cache is keyed by path and
  is **not refreshed by a VCL reload** ([upstream docs](https://varnish-cache.org/docs/trunk/reference/vmod_std.html#std-fileread)),
  so only restarting the varnishd process re-reads the file. The chart therefore rolls
  the pods on a content change: a `checksum/static` pod annotation means a `helm
  upgrade` with changed `staticFiles.files` triggers a rolling restart that picks up
  the new content. Changes to an `existingConfigMap` are **not** detected - restart
  the pods yourself (e.g. `kubectl rollout restart`). True no-restart hot-reload
  is not possible with `std.fileread`; it would require embedding the content directly
  in the VCL or a custom Varnish image with a re-reading VMOD (e.g. `libvmod-file`).
- **Text only.** VCL strings are NUL-terminated, so `std.fileread` truncates a
  file at its first `0x00` byte. Binary assets (`favicon.ico`, images) are not
  supported this way - serve them from a real backend instead.

## TLS / HTTPS

Varnish Cache **9.0** introduced native, in-core TLS. k8s-httpcache uses it to terminate HTTPS at the frontend, loading certificates from Kubernetes `kubernetes.io/tls` Secrets and rotating them **without restarting Varnish** (the cache stays warm).

> **Requires Varnish Cache major version ≥ 9** (and a TLS-enabled build). Starting with `--tls-cert` on an older version is a fatal error. **Vinyl Cache has no native TLS:** `vinyld` (9.1) rejects the `https` listener protocol with `Unknown protocol 'https'` and exits at startup, so terminate TLS in front of Vinyl Cache (an ingress controller, a load balancer, or a sidecar) instead.

### How it works

1. Declare an HTTPS listener via `--listen-addr` using the `https` protocol token, e.g. `--listen-addr=https=:8443,https` (required - `--tls-cert` without an `https` listener fails at startup). The listener starts even before any certificate is loaded.
2. Point `--tls-cert` at a `kubernetes.io/tls` Secret (keys `tls.crt`, `tls.key`, optional `ca.crt`) - typically produced by [cert-manager](https://cert-manager.io/).
3. At startup, k8s-httpcache combines the key and certificate into a single PEM and installs it via `varnishadm tls.cert.load` + `tls.cert.commit` **before the pod becomes Ready**.
4. When the Secret changes (cert-manager renews the certificate), the new certificate is staged, committed, and the superseded one is discarded - all at runtime, with no varnishd restart and no cold cache. Discarded certificates keep serving in-flight TLS sessions until they finish.

Format: `name:[namespace/]secret`

| Part | Required | Description |
|------|----------|-------------|
| `name` | yes | Logical label used in logs, metrics, and events, and to track the certificate across rotations (not used for SNI matching - Varnish matches SNI against the certificate's SANs) |
| `namespace/` | no | Kubernetes namespace; defaults to `--namespace` if omitted |
| `secret` | yes | `kubernetes.io/tls` Secret name to watch |

### Example

```
--listen-addr=http=:8080,http
--listen-addr=https=:8443,https
--tls-cert=frontend:my-tls                 # default namespace
--tls-cert=api:certs/api-tls               # cross-namespace
```

With the Helm chart:

```yaml
listenAddrs:
  - http=:8080,http
  - https=:8443,https
tlsCerts:
  - name: frontend
    secret: my-tls
# container.httpsPort (default 8443) must match the https listener port;
# service.httpsPort (default 443) is the port the Service exposes.
```

Keep an HTTP listener first (or set `broadcast.targetListenAddr`): the broadcast fan-out speaks plain HTTP, so an `https` listener cannot be its target.

### SNI and multiple certificates

Pass `--tls-cert` multiple times to serve several certificates; Varnish selects the right one per connection using the certificate's SAN and the client's SNI. Each certificate is tracked independently, so rotating one never disturbs another.

### Certificate not present yet

If the referenced Secret does not exist at startup, the pod still becomes Ready (the HTTP listener works) but HTTPS handshakes fail until the Secret appears, at which point the certificate is loaded hot. If a Secret is later emptied or deleted, the previously-committed certificate is kept active (a `TLSCertAbsent` event is emitted) rather than dropping TLS for live clients.

A Secret that exists at startup but holds an invalid certificate/key pair is **fatal**: varnishd is stopped and k8s-httpcache exits, so the pod never becomes Ready. A failed rotation at runtime keeps the previous certificate active and is retried automatically with backoff.

### Cross-namespace certificates

Use the `namespace/secret` syntax to reference a Secret in another namespace. This requires `list` and `watch` on `secrets` in that namespace (the Helm chart wires this automatically; see [Cross-namespace RBAC](#cross-namespace)).

### Backend (origin) TLS

Connecting to an origin over HTTPS is a pure VCL concern in Varnish 9 - no controller configuration is needed. Add `.ssl = 1` to the backend definition in your VCL template (Varnish resolves `.host` once, when the VCL is loaded - an unresolvable host fails the VCL load):

```vcl
backend secure_origin {
    .host = "origin.example.com";
    .port = "443";
    .ssl = 1;          # speak HTTPS to the backend
}
```

### Observability

TLS operations are fully instrumented and decoupled from VCL reloads:

- **Metrics** (`k8s_httpcache_`): `tls_cert_updates_total{cert}`, `tls_cert_reloads_total{cert,result}` (`success`/`error`/`noop`), `tls_cert_operations_total{operation,result}` for the underlying `load`/`commit`/`discard`/`rollback` varnishadm calls, the `tls_certs_active` gauge, and the `tls_cert_expiry_timestamp_seconds{cert}` gauge for expiry alerting. The debounce metrics also carry a `tls` group label.
- **Events**: `TLSCertLoaded`, `TLSCertReloaded`, `TLSCertReloadFailed`, and `TLSCertAbsent` (see [Kubernetes Events](#kubernetes-events)).

## Values from directories

Format: `name:/path/to/dir`

| Part | Required | Description |
|------|----------|-------------|
| `name` | yes | Template key, accessible as `.Values.<name>.<key>` (must be unique across both `--values` and `--values-dir`) |
| `path` | yes | Filesystem directory path to poll for YAML files |

The `--values-dir` flag is an alternative to `--values` for cases where a ConfigMap is already mounted into the container's filesystem. Instead of watching the ConfigMap via the Kubernetes API, k8s-httpcache polls the mounted directory for `.yaml` and `.yml` files.

**Behavior:**

- The directory must exist at startup, or startup fails
- Files must have a `.yaml` or `.yml` extension (case-sensitive); other files are ignored
- Subdirectories are skipped (the scan is not recursive)
- Dotfiles (names starting with `.`) are skipped - Kubernetes mounts ConfigMaps with a `..data` symlink and timestamped `..<timestamp>` directories
- The filename without its last extension becomes the key (e.g. `server.yaml` → key `"server"`, `foo.bar.yaml` → `"foo.bar"`). If both `a.yaml` and `a.yml` exist, `a.yml` wins.
- Each file is YAML-parsed into its natural type, identical to `--values` parsing
- The directory is polled at the `--values-dir-poll-interval` (default `5s`) when `--values-dir-watch` is enabled (it follows `--file-watch` by default); otherwise it is read once at startup. A file that becomes unreadable keeps its last value.
- The parsed data is exposed under `.Values.<name>`, same as `--values`
- Values are not [redacted](#security-considerations), even when the directory is a mounted Secret

### Examples

```
--values-dir=tuning:/etc/config/tuning
--values-dir=config:/var/run/configmap
```

Given a ConfigMap mounted at `/etc/config/tuning` with files:

```
/etc/config/tuning/ttl.yaml     → contents: "300"
/etc/config/tuning/server.yaml  → contents: "host: example.com\nport: 8080"
```

The values are accessible in templates as `.Values.tuning.ttl` (300) and `.Values.tuning.server.host` ("example.com").

## VCL template

The VCL template is a standard Go [`text/template`](https://pkg.go.dev/text/template) with custom delimiters `<<` and `>>` by default (instead of `{{ }}`) to avoid clashes with Helm templating. Use `--template-delims` to change the delimiters (e.g. `--template-delims="{{ }}"` for standard Go template syntax).

### Data model

The template receives the following data:

| Field | Type | Description |
|-------|------|-------------|
| `.Frontends` | `[]Frontend` | Varnish peer pods from the watched service EndpointSlice |
| `.Backends` | `map[string]any` (of `BackendGroup`) | Named backend groups keyed by the `name` from `--backend` or by Service name for `--backend-selector` discovered backends |
| `.Values` | `map[string]any` (of `map[string]any`) | Template values keyed by the `name` from `--values` or `--values-dir`. Each value is YAML-parsed, so structured data (maps, lists, numbers) is accessible. |
| `.Secrets` | `map[string]any` (of `map[string]any`) | Secret values keyed by the `name` from `--secrets`. Each value is YAML-parsed like `.Values`. |
| `.LocalZone` | `string` | Topology zone of the Varnish pod (empty if `NODE_NAME` is not set or zone detection fails). See [Topology-aware routing](#topology-aware-routing). |

The maps are exposed as `map[string]any` so that Sprig/Sprout dict functions (`keys`, `hasKey`, `pick`, …) work on them directly. A key containing `-` or `.` must be accessed with `index`, e.g. `index .Backends "api-v2"`.

Each `BackendGroup` has:

| Field | Type | Description |
|-------|------|-------------|
| `.Endpoints` | `[]Endpoint` | All ready endpoints for this backend (or, when none are ready, the endpoints that are still serving while terminating) |
| `.Labels` | `map[string]any` (string values) | Kubernetes Service labels. Updated dynamically when Service labels change. Useful for conditional VCL logic based on Service metadata. See [Dynamic backend discovery](#dynamic-backend-discovery). |
| `.Annotations` | `map[string]any` (string values) | Kubernetes Service annotations. Updated dynamically when Service annotations change. `kubectl.kubernetes.io/last-applied-configuration` is excluded by default; use `--exclude-annotations` to exclude additional keys. See [Dynamic backend discovery](#dynamic-backend-discovery). |
| `.LocalEndpoints` | `[]Endpoint` | Same-zone endpoints (where `.Zone == .LocalZone` or `.ForZones` contains `.LocalZone`). Empty when `LocalZone` is empty. See [Topology-aware routing](#topology-aware-routing). |
| `.RemoteEndpoints` | `[]Endpoint` | Other-zone endpoints (all remaining). Endpoints with unknown zone and no matching `.ForZones` hint are included here. Empty when `LocalZone` is empty. See [Topology-aware routing](#topology-aware-routing). |

Each `Frontend` / `Endpoint` has:

| Field | Type | Description |
|-------|------|-------------|
| `.Host` | `string` | Pod IP address, or hostname for ExternalName services |
| `.Port` | `int32` | Resolved port number |
| `.Name` | `string` | Pod name. `external` for ExternalName services; for endpoints without a pod reference (selector-less Services), a name derived from the address with non-alphanumeric characters replaced by `_`. |
| `.Zone` | `string` | Topology zone from `topology.kubernetes.io/zone` (EndpointSlice) |
| `.NodeName` | `string` | Node hosting this endpoint |
| `.ForZones` | `[]string` | Zone names from `endpoint.hints.forZones` ([Topology Aware Routing](https://kubernetes.io/docs/concepts/services-networking/topology-aware-routing/)) |

### Template functions

All [Sprig](https://masterminds.github.io/sprig/) template functions are available by default (the same library used by Helm). Alternatively, pass `--template-funcs=sprout` to use [Sprout](https://docs.atom.codes/sprout), a modernized fork with additional registries. Note that some function names differ in Sprout (e.g. `toUpper`/`toLower` instead of `upper`/`lower`); see the [Sprout documentation](https://docs.atom.codes/sprout) for details.

> **Breaking change for `--template-funcs=sprout`.** Sprout 1.1.0 removed its tolerance for the Sprig argument order. Ten functions — `get`, `set`, `unset`, `hasKey`, `pick`, `omit`, `append`, `prepend`, `slice`, `without` — now take the map or list as their **last** argument and return an error when called the Sprig way. Templates that worked on earlier releases must be migrated:
>
> ```text
> << get .Backends "api" >>          # Sprig order: still correct under --template-funcs=sprig
> << get "api" .Backends >>          # Sprout order, or equivalently:
> << .Backends | get "api" >>
> ```
>
> The default `sprig` library is unaffected. See the [Sprout migration guide](https://docs.atom.codes/sprout/migration-from-sprig) for the full table.

A few commonly useful template functions for VCL templates (examples use the default Sprig argument order; under `--template-funcs=sprout` the map argument moves last, as described above):

| Function | Description |
|----------|-------------|
| `replace` | `replace old new src` - e.g. `<< replace "-" "_" $name >>` to make a backend name VCL-safe |
| `upper` / `lower` | Convert to upper/lower case (`toUpper` / `toLower` in Sprout) |
| `trimPrefix` / `trimSuffix` | Strip a prefix or suffix |
| `contains` / `hasPrefix` / `hasSuffix` | String predicates for `if` guards |
| `default` | `default "fallback" (index .Values.tuning "ttl")` - use a default when a value is empty |
| `join` | `join ", " (keys .Backends \| sortAlpha)` - join a list with a separator |
| `quote` / `squote` | Wrap in double/single quotes |
| `keys` | `keys .Backends \| sortAlpha` - list of map keys |
| `hasKey` | `hasKey .Backends "api"` - check if a key exists |
| `get` | `get .Backends "api"` - get a value by key (`""` if missing) |
| `values` | `values .Backends` - list of map values |
| `pick` | `pick .Backends "api" "worker"` - subset of a map by key names |
| `omit` | `omit .Backends "internal"` - map without the named keys |

`keys` and `values` return their elements in **random order** on every render. Since every render that differs from the active VCL triggers a reload, unsorted output causes needless reloads - always pipe `keys` through `sortAlpha`, and prefer `range $name, $bg := .Backends` (which iterates in sorted key order) over `range values …`.

See the [full Sprig function reference](https://masterminds.github.io/sprig/) or the [Sprout documentation](https://docs.atom.codes/sprout) for the complete list.

### Runtime reload and rollback

The VCL template file is watched for changes. When a change is detected, k8s-httpcache re-renders the template and reloads Varnish. If the new template fails to parse, the old one simply stays in use. If it fails to render, or varnishd rejects the VCL it produces (e.g. a VCC compile error), the previous working template is restored automatically and re-rendered with the current endpoints, so that endpoint updates continue to work. Other reload failures (e.g. admin CLI timeouts) are retried without a rollback.

### Reference VCL template

The following template (based on [`.github/test/manifest.yaml`](.github/test/manifest.yaml)) demonstrates shard-based routing, multiple backend groups, and PURGE handling. Note that drain VCL is **not** included here - when `--drain` is enabled, k8s-httpcache automatically injects the necessary VCL (see [Graceful shutdown](#graceful-shutdown--zero-downtime-deploys)).

```vcl
vcl 4.1;

import directors;
import std;

<<- range .Frontends >>
backend << .Name >> {
  .host = "<< .Host >>";
  .port = "<< .Port >>";
}
<<- end >>

<<- range $name, $bg := .Backends >>
<<- range $bg.Endpoints >>
backend << .Name >>_<< $name >> {
  .host = "<< .Host >>";
  .port = "<< .Port >>";
}
<<- end >>
<<- end >>

acl purge {
  "localhost";
  "127.0.0.1";
  "::1";
}

sub vcl_init {
  <<- if .Frontends >>
  new cluster = directors.shard();
  <<- range .Frontends >>
  cluster.add_backend(<< .Name >>);
  <<- end >>
  cluster.reconfigure();
  <<- end >>

  <<- range $name, $bg := .Backends >>
  new backend_<< $name >> = directors.round_robin();
  <<- range $bg.Endpoints >>
  backend_<< $name >>.add_backend(<< .Name >>_<< $name >>);
  <<- end >>
  <<- end >>
}

sub vcl_recv {
  if (req.method == "PURGE") {
    if (!client.ip ~ purge) {
      return (synth(405, "Not allowed"));
    }
    return (purge);
  }

  <<- if .Frontends >>
  if (!req.http.X-Shard-Routed) {
    set req.backend_hint = cluster.backend(by=URL);
    set req.http.x-shard = req.backend_hint;
    if (req.http.x-shard != server.identity) {
      set req.http.X-Shard-Routed = "true";
      return(pass);
    }
  }
  <<- end >>

  <<- range $name, $_ := .Backends >>
  if (req.url ~ "^/<< $name >>/") {
    set req.backend_hint = backend_<< $name >>.backend();
  }
  <<- end >>
}

sub vcl_purge {
  return (synth(200, "Purged"));
}
```

## Topology-aware routing

In multi-zone Kubernetes clusters, you may want Varnish to prefer backends in the same zone to reduce latency and cross-zone data transfer costs. k8s-httpcache exposes topology information from EndpointSlices so you can write zone-aware VCL templates.

### Setup

There are two ways to set the local topology zone. Choose one:

**Option A: Explicit `--zone` flag** (no extra RBAC needed)

If you deploy one instance per zone and already know the zone, pass it directly:

```yaml
args: ["--zone", "europe-west3-a", ...]
```

**Option B: Auto-detect from `NODE_NAME`** (requires node read access)

1. **Set the `NODE_NAME` environment variable** via the downward API so k8s-httpcache can detect the local zone:

   ```yaml
   env:
   - name: NODE_NAME
     valueFrom:
       fieldRef:
         fieldPath: spec.nodeName
   ```

2. **Grant node read access** - see [Node access for zone auto-detection](#node-access-for-zone-auto-detection) in the RBAC section.

When `--zone` is set, it takes precedence and `NODE_NAME` / node RBAC are not needed. If neither `--zone` nor `NODE_NAME` is set, the ClusterRole is missing, or the node has no `topology.kubernetes.io/zone` label, zone detection fails gracefully: `.LocalZone` will be empty, each `BackendGroup`'s `.LocalEndpoints` and `.RemoteEndpoints` will both be empty, and templates should fall back to `.Endpoints` (see the `if .LocalZone` guard in the [fallback director example](#example-fallback-director-preferring-same-zone-backends)).

   Zone-aware routing also requires that the **backend pods' nodes** have the `topology.kubernetes.io/zone` label. Kubernetes populates `.Zone` on each endpoint from the node hosting that pod. If the backend nodes lack zone labels, all endpoints will have an empty `.Zone` and land in `.RemoteEndpoints` even when `.LocalZone` is correctly detected - the local director will always be empty and the fallback director will only use the remote round-robin.

   [ExternalName service](#externalname-services) backends resolve to a DNS hostname rather than pod IPs, so their endpoints have no associated node. As a result, `.Zone`, `.NodeName`, and `.ForZones` will always be empty for ExternalName backends. They are included in `.Backends` as usual, but when zone splitting is active they will always land in `.RemoteEndpoints` (never in `.LocalEndpoints`).

### Available template fields

Top-level fields:

| Field | Description |
|-------|-------------|
| `.LocalZone` | Zone of the Varnish pod (from `--zone` flag, or auto-detected from the node's `topology.kubernetes.io/zone` label) |

Per-`BackendGroup` fields (on each group in `.Backends`):

| Field | Description |
|-------|-------------|
| `.LocalEndpoints` | Same-zone endpoints (where `.Zone == .LocalZone` or `.ForZones` contains `.LocalZone`). Empty when `.LocalZone` is empty. |
| `.RemoteEndpoints` | Other-zone endpoints. Endpoints with unknown zone and no matching `.ForZones` hint land here. Empty when `.LocalZone` is empty. |

Per-endpoint fields (on each `Frontend` / `Endpoint`):

| Field | Description |
|-------|-------------|
| `.Zone` | Topology zone from `topology.kubernetes.io/zone` (EndpointSlice) |
| `.NodeName` | Node hosting the endpoint |
| `.ForZones` | Zone hints from Kubernetes Topology Aware Routing (`service.kubernetes.io/topology-mode: Auto`) |

### Example: weighted director preferring same-zone backends

```vcl
sub vcl_init {
  new lb = directors.random();
  <<- range .Backends.myapp.Endpoints >>
  lb.add_backend(<< .Name >>_myapp,
    << if and $.LocalZone (eq .Zone $.LocalZone) >>10<< else >>1<< end >>);
  <<- end >>
}
```

This gives backends in the same zone a weight of 10, while remote backends get a weight of 1. If `NODE_NAME` is not set or zone detection fails, `.LocalZone` is empty and all backends get the same weight. The `and $.LocalZone` guard matters: without it, endpoints whose `.Zone` is also empty (ExternalName backends, nodes without a zone label) would match `eq "" ""` and get weight 10.

### Example: fallback director preferring same-zone backends

Each `BackendGroup` has `.LocalEndpoints` and `.RemoteEndpoints` - pre-filtered views of `.Endpoints` split by zone - so you can build separate directors without inline conditionals. An endpoint is considered local if its `.Zone` matches `.LocalZone` or if its `.ForZones` hints include `.LocalZone` (Kubernetes Topology Aware Routing). When `.LocalZone` is empty, both lists are empty and you should fall back to `.Endpoints`.

The pattern works with any number of `--backend` groups. For each group, a local and remote [round-robin director](https://varnish-cache.org/docs/trunk/reference/vmod_directors.html) can be created, then combined via a [fallback director](https://varnish-cache.org/docs/trunk/reference/vmod_directors.html) that prefers the local director. The backends are declared from `.Endpoints` (which contains all endpoints regardless of zone), so every pod is reachable; only the director routing favors same-zone pods.

When `.LocalZone` is empty (e.g. `NODE_NAME` not set), both `.LocalEndpoints` and `.RemoteEndpoints` are empty. A round-robin director with zero backends returns `NULL` for every request, so the template must guard the fallback pattern with `if .LocalZone` and fall back to a plain round-robin over `.Endpoints`:

```vcl
vcl 4.1;

import directors;

<<- range $name, $bg := .Backends >>
<<- range $bg.Endpoints >>
backend << .Name >>_<< $name >> {
  .host = "<< .Host >>";
  .port = "<< .Port >>";
}
<<- end >>
<<- end >>

sub vcl_init {
  <<- range $name, $bg := .Backends >>
  <<- if $.LocalZone >>

  new local_<< $name >> = directors.round_robin();
  <<- range $bg.LocalEndpoints >>
  local_<< $name >>.add_backend(<< .Name >>_<< $name >>);
  <<- end >>

  new remote_<< $name >> = directors.round_robin();
  <<- range $bg.RemoteEndpoints >>
  remote_<< $name >>.add_backend(<< .Name >>_<< $name >>);
  <<- end >>

  new backend_<< $name >> = directors.fallback();
  backend_<< $name >>.add_backend(local_<< $name >>.backend());
  backend_<< $name >>.add_backend(remote_<< $name >>.backend());

  <<- else >>

  new backend_<< $name >> = directors.round_robin();
  <<- range $bg.Endpoints >>
  backend_<< $name >>.add_backend(<< .Name >>_<< $name >>);
  <<- end >>

  <<- end >>
  <<- end >>
}

sub vcl_recv {
  <<- range $name, $_ := .Backends >>
  if (req.url ~ "^/<< $name >>/") {
    set req.backend_hint = backend_<< $name >>.backend();
  }
  <<- end >>
}
```

With `--backend api=... --backend web=...` and pods spread across two zones, this creates `local_api`, `remote_api`, `backend_api` (fallback), `local_web`, `remote_web`, `backend_web` (fallback). Each `backend_*` director prefers same-zone pods via round-robin and falls back to the remote round-robin only when all local pods are unhealthy. When `.LocalZone` is empty, it degrades gracefully to a plain round-robin over all endpoints.

> **Note on shard routing:** When [frontend sharding](#reference-vcl-template) is combined with zone-aware backend directors, shard routing can still cause cross-zone traffic. The shard director selects the owning Varnish pod by URL hash - if the selected pod is in a different zone, the request is forwarded there before the backend director runs. The zone-aware fallback director then picks a backend local to *that* pod, not the pod that originally received the request. This is by design (it preserves cache efficiency), but means that cross-zone hops between Varnish pods are not eliminated by zone-aware backend routing alone.

### Kubernetes Topology Aware Routing hints

When the Service has `service.kubernetes.io/topology-mode: Auto`, the kube-proxy allocates zone hints on each endpoint. These are available as `.ForZones` (a list of zone names, from `endpoint.hints.forZones`). You can use them to filter endpoints that Kubernetes recommends for your zone:

```vcl
<<- range .Backends.myapp.Endpoints >>
<<- if has $.LocalZone .ForZones >>
backend << .Name >>_myapp { .host = "<< .Host >>"; .port = "<< .Port >>"; }
<<- end >>
<<- end >>
```

## Broadcast server

The broadcast server fans out incoming HTTP requests (e.g. PURGE) to all Varnish frontend pods and returns an aggregated JSON response.

Default listen address: `:8088`. Disable with `--broadcast-addr=none`.

### Usage

Send a request to the broadcast server and it will forward it to every Varnish pod:

```bash
curl -X PURGE http://k8s-httpcache:8088/path/to/purge
```

Forwarding details:

- **Targets** are the ready endpoints of the `--service-name` Service (falling back to serving-but-terminating endpoints when none are ready), reached over plain `http://` on the port of the [`--broadcast-target-listen-addr`](#broadcast-flags) listener (not the EndpointSlice port).
- The method, path (including the raw, escaped path), query string, `Host` header, and request body (up to 1 MiB) are forwarded unchanged.
- All end-to-end headers are copied; hop-by-hop headers (`Connection`, `Keep-Alive`, `TE`, `Transfer-Encoding`, `Upgrade`, `Proxy-*`, `Trailer`, and any header named in `Connection`) are dropped.
- Redirects returned by a pod are not followed.
- Each pod request is bounded by `--broadcast-client-timeout` and is not retried.

### Response format

Once the fan-out has completed, the server always answers **HTTP 200** with a JSON object mapping pod names to their individual responses - even if some or all pods failed, so check each pod's `status`:

```json
{
  "pod-name-1": {
    "status": 200,
    "body": "Purged"
  },
  "pod-name-2": {
    "status": 200,
    "body": "Purged"
  }
}
```

A pod that could not be reached (connection error or timeout) is reported with `"status": 0` and a `"body"` starting with `request error:`. Pod response bodies are truncated at 1 MiB. Keys are pod names; a pod without a name is keyed by `host:port`, and pods sharing a name are keyed as `name@host:port`. The `k8s_httpcache_broadcast_pod_results_total{outcome}` metric counts per-pod outcomes, so partial failures are visible in monitoring.

If no frontends are available, the server returns HTTP 503 with:

```json
{
  "error": "no frontends available"
}
```

A request body larger than 1 MiB is rejected with HTTP 413 (`{"error": "request body exceeds 1048576 bytes"}`), and a body that cannot be read with HTTP 400.

## Access logging

k8s-httpcache can run a managed `varnishncsa` / `vinylncsa` subprocess alongside the cache daemon to stream HTTP access logs. This is a convenience option for simple setups. For production deployments, consider running the access log binary as a separate sidecar container instead - this lets log tailers use the container name to distinguish access logs from application output without relying on line prefixes.

Enable it with `--varnishncsa-enabled`:

```
k8s-httpcache --varnishncsa-enabled ...
```

By default, access logs are written to stdout using Varnish's Combined log format (equivalent to Apache's `%h %l %u %t "%r" %s %b "%{Referer}i" "%{User-agent}i"`). Each line is prefixed with `[access]` (plus a trailing space) so you can distinguish access log lines from application log lines:

```
[access] 10.244.0.5 - - [27/Feb/2026:14:30:01 +0000] "GET /api/v1/data HTTP/1.1" 200 1234 "https://example.com" "curl/8.5.0"
2026/02/27 14:30:01 INFO VCL reloaded
```

### Lifecycle

- The subprocess shares Varnish's working directory (`-n`) automatically
- If `varnishncsa` exits unexpectedly, it is automatically restarted after a 5-second delay
- Kubernetes Events are emitted for start failures, unexpected exits, and restarts (see [Kubernetes Events](#kubernetes-events))
- If `varnishncsa` crashes 3 times in a row (start failures, or exits within 1 minute of starting), k8s-httpcache shuts down with a non-zero exit code so Kubernetes can restart the pod. A run that lasts at least 1 minute resets the count.
- On shutdown, `varnishncsa` receives SIGTERM before `varnishd` is stopped, and SIGKILL if it has not exited after 5 seconds
- Its output is [redacted](#security-considerations) like varnishd's

### Examples

Log only 5xx responses:

```
k8s-httpcache --varnishncsa-enabled --varnishncsa-query='RespStatus >= 500'
```

Use a custom format showing cache hit/miss:

```
# Varnish Cache
k8s-httpcache --varnishncsa-enabled --varnishncsa-format='%h %s %{Varnish:hitmiss}x %U'

# Vinyl Cache (renamed format tag)
k8s-httpcache --vinylncsa-enabled --varnishncsa-format='%h %s %{Vinyl:hitmiss}x %U'
```

Log backend (fetch) requests instead of client requests:

```
k8s-httpcache --varnishncsa-enabled --varnishncsa-backend
```

Write to a file instead of stdout (prefix is ignored when writing to a file):

```
k8s-httpcache --varnishncsa-enabled --varnishncsa-output=/var/log/varnish/access.log
```

See [Access logging flags](#access-logging-flags) for the full flag reference.

## Graceful shutdown / zero-downtime deploys

k8s-httpcache has built-in support for graceful connection draining. Enable it with `--drain`:

```
k8s-httpcache --drain --drain-delay=15s ...
```

### How it works

When `--drain` is enabled, k8s-httpcache automatically injects drain VCL into the rendered template output. The injected VCL adds a dummy backend named `drain_flag` that serves as a health flag, and a `sub vcl_deliver` that checks the backend's health status and sets `Connection: close` on all responses when draining is active, signalling clients to close their connections. Do not name one of your own backends `drain_flag`.

On SIGTERM (e.g. during a rolling update; SIGINT and SIGHUP trigger the same sequence), the shutdown sequence is:

1. **Start draining** - the injected backend is marked sick via `varnishadm backend.set_health drain_flag sick`, causing Varnish to send `Connection: close` on all responses.
2. **Wait for endpoint removal** (`--drain-delay`, default `15s`) - sleep to allow Kubernetes to remove the pod from Service endpoints and load balancers. A second signal skips this wait (and the session polling below).
3. **Stop helpers** - the broadcast server drains (up to `--broadcast-drain-timeout` + `--broadcast-shutdown-timeout`) and the `varnishncsa` subprocess, if enabled, is stopped.
4. **Shutdown** - SIGTERM is forwarded to varnishd (SIGKILL after `--shutdown-timeout`), and finally the metrics server is shut down.

### Waiting for connections to close

By default (`--drain-timeout=0`), session polling is skipped and shutdown proceeds immediately after the drain delay. This is the safe default because some clients hold long-lived connections (e.g. WebSockets, streaming) that may never close on their own.

To wait for all connections to close before shutting down, set `--drain-timeout` to a positive duration:

```
k8s-httpcache --drain --drain-delay=15s --drain-timeout=30s ...
```

This adds a step between 2 and 3: poll `varnishstat` for active sessions every `--drain-poll-interval` (default `1s`) until all connections are closed or the timeout is reached. A second signal aborts this wait.

**Important:** When using `--drain-timeout`, ensure that your clients' keep-alive/idle timeout is lower than the configured drain timeout. This ensures clients close the connection (in response to `Connection: close`) before the server shuts down, avoiding a race condition where a client sends a new request just as the server is closing the connection on its side.

### Injected VCL details

The drain VCL is injected transparently around your template output:

- A `sub vcl_deliver` is injected **before your `sub vcl_deliver`** so the `Connection: close` header is always set during draining, even if your `vcl_deliver` returns early. This requires at least one backend to be declared before your `vcl_deliver`. If your `vcl_deliver` precedes all of your backends, the injected sub is instead placed after your backends and a warning is logged - in that layout draining may not set `Connection: close` when your `vcl_deliver` returns early, so declare a backend before your `vcl_deliver` to guarantee it.
- The drain backend declaration is injected after one of your backends (never first) so it does not become Varnish's default backend, and before the injected `vcl_deliver` that references it (avoiding forward-reference errors on Varnish 6). If the rendered VCL declares no backends at all (e.g. no endpoints yet), `drain_flag` is the only - and therefore default - backend.
- `import std;` is added automatically if not already present in your template.

### Pod spec requirements

Set `terminationGracePeriodSeconds` to accommodate the worst-case sequential shutdown budget: drain delay + drain timeout + broadcast drain timeout (default 30s) + broadcast shutdown timeout (default 5s) + varnishncsa stop (5s, when access logging is enabled) + shutdown timeout (default 30s) + metrics drain (equal to the shutdown timeout, or 5s when that is `0`). With the values above (15s + 30s + 30s + 5s + 30s + 30s) that is up to 140 seconds (145 seconds with access logging), so use e.g. `150`:

```yaml
terminationGracePeriodSeconds: 150
```

When `POD_NAME` is set and the pod object can be read (see [RBAC](#rbac)), the controller logs a warning at startup if this budget exceeds the pod's grace period. With `--shutdown-timeout=0` it always warns, since varnishd is then waited for indefinitely.

## RBAC

### Minimum permissions

k8s-httpcache needs `list` and `watch` on `services` and `endpointslices` in its own namespace. If using `--values`, it also needs `list` and `watch` on `configmaps`. If using `--secrets` or `--tls-cert`, it also needs `list` and `watch` on `secrets`. Leave out the rules you don't need:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: k8s-httpcache
  namespace: default
rules:
- apiGroups: [""]
  resources: ["services"]
  verbs: ["list", "watch"]
- apiGroups: ["discovery.k8s.io"]
  resources: ["endpointslices"]
  verbs: ["list", "watch"]
- apiGroups: [""]
  resources: ["configmaps"]   # only with --values
  verbs: ["list", "watch"]
- apiGroups: [""]
  resources: ["secrets"]      # only with --secrets or --tls-cert
  verbs: ["list", "watch"]
```

To enable [Kubernetes Events](#kubernetes-events), add:

```yaml
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["events"]
  verbs: ["create", "patch"]
```

The `pods` `get` permission allows the event recorder to look up the pod UID so that events appear in `kubectl describe pod`; it is also used for the startup check against `terminationGracePeriodSeconds` (see [Pod spec requirements](#pod-spec-requirements)). The `events` permissions are needed to actually create the events. Both are optional - if omitted, a single warning is logged and the service continues without event recording.

### Node access for zone auto-detection

To auto-detect the topology zone from `NODE_NAME` (see [Topology-aware routing](#topology-aware-routing)), add a ClusterRole and ClusterRoleBinding with `get` on `nodes`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: k8s-httpcache-nodes
rules:
- apiGroups: [""]
  resources: ["nodes"]
  verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: k8s-httpcache-nodes
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: k8s-httpcache-nodes
subjects:
- kind: ServiceAccount
  name: k8s-httpcache
  namespace: default
```

This is **not needed** when using `--zone` to set the topology zone explicitly.

### Cluster-wide backend discovery

`--backend-selector=*//…` watches Services in **all** namespaces and EndpointSlices in every namespace where a matching Service is found, so it needs a ClusterRole and ClusterRoleBinding (the Helm chart creates these when a `backendDiscovery` entry sets `allNamespaces`):

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: k8s-httpcache-discovery
rules:
- apiGroups: [""]
  resources: ["services"]
  verbs: ["list", "watch"]
- apiGroups: ["discovery.k8s.io"]
  resources: ["endpointslices"]
  verbs: ["list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: k8s-httpcache-discovery
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: k8s-httpcache-discovery
subjects:
- kind: ServiceAccount
  name: k8s-httpcache
  namespace: default
```

### Cross-namespace

To watch resources in other namespaces - cross-namespace `--backend`, `--backend-selector=ns//…`, `--service-name=ns/…`, `--values`, `--secrets`, or `--tls-cert` - create a Role and RoleBinding in each target namespace with the rules that apply (services/endpointslices for backends and the frontend Service, configmaps for values, secrets for secrets and TLS certificates). The RoleBinding must reference the ServiceAccount from the k8s-httpcache namespace:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: k8s-httpcache
  namespace: other-namespace
rules:
- apiGroups: [""]
  resources: ["services"]
  verbs: ["list", "watch"]
- apiGroups: ["discovery.k8s.io"]
  resources: ["endpointslices"]
  verbs: ["list", "watch"]
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["list", "watch"]
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: k8s-httpcache
  namespace: other-namespace
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: k8s-httpcache
subjects:
- kind: ServiceAccount
  name: k8s-httpcache
  namespace: default  # <-- namespace where k8s-httpcache runs
```

## Security context

The recommended security context runs as the cache user (UID/GID 1000 - the `varnish` user in the official `varnish` images, both Alpine and Debian based), non-root, with a read-only root filesystem and all capabilities dropped. For Vinyl Cache or other base images, check the user's IDs (e.g. `id vinyl`) and adjust:

```yaml
securityContext:
  allowPrivilegeEscalation: false
  privileged: false
  runAsUser: 1000
  runAsGroup: 1000
  runAsNonRoot: true
  readOnlyRootFilesystem: true
  capabilities:
    drop:
    - ALL
```

Writable directories (`/tmp` and the cache working directory `/var/lib/varnish`) are provided as `emptyDir` volumes backed by memory:

```yaml
containers:
- name: k8s-httpcache
  # ...
  volumeMounts:
  - name: tmp
    mountPath: /tmp
  - name: varlibvarnish
    mountPath: /var/lib/varnish
volumes:
- name: tmp
  emptyDir:
    sizeLimit: 256Mi
    medium: Memory
- name: varlibvarnish
  emptyDir:
    sizeLimit: 512Mi
    medium: Memory
```

Vinyl Cache uses `/var/lib/vinyl-cache` as its working directory. Either mount the volume there instead, or keep `/var/lib/varnish` and pass `-- -n /var/lib/varnish`.
