#!/usr/bin/env bash
# Process sandbox test: prove the controller's Landlock and seccomp sandbox is
# enforced in a real pod, not just applied without error.
#
# The controller only executes its helpers (varnishadm, varnishstat,
# varnishncsa), and they inherit its sandbox. So the deployment is patched to
# run a probe script as "varnishncsa" (--varnishncsa-path). The script runs
# inside the controller's sandbox, tries what the sandbox must deny next to
# what it must allow, and prints one "PROBE <name> allowed|denied" line per
# attempt to stdout, which the controller logs. It uses shell builtins only,
# so it runs the same on busybox ash, dash and bash, and never needs to
# execute anything else.
#
# varnishd runs under its own Landlock domain (--varnishd-landlock): the VCL
# route /sandbox/sa-namespace makes varnishd std.fileread() a file in the
# service account directory, which must come back empty ("(null)" on
# Varnish 6.0).
#
# Run twice: with the sandbox on (the default) the denied probes must fail;
# with --landlock=false --varnishd-landlock=false every probe must succeed,
# which proves the denials come from Landlock and not from file permissions.
# Requires: kubectl, jq, curl
set -eu

PROBE_DIR=/etc/k8s-httpcache-probe

cleanup() {
  kubectl apply -f .github/test/manifest.yaml >/dev/null 2>&1 || true
  kubectl delete configmap k8s-httpcache-sandbox-probe --ignore-not-found >/dev/null 2>&1 || true
  kubectl rollout status deployment/k8s-httpcache --timeout=120s >/dev/null 2>&1 || true
}
trap cleanup EXIT

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

# probe.sh is executed (granted to it alone); other.sh sits next to it in the
# same volume and must not be executable from the sandbox.
# shellcheck disable=SC2016 # the script is expanded in the pod, not here
kubectl create configmap k8s-httpcache-sandbox-probe \
  --from-literal=probe.sh='#!/bin/sh
try() {
  name=$1
  shift
  if ("$@") >/dev/null 2>&1; then echo "PROBE $name allowed"; else echo "PROBE $name denied"; fi
}
# Opening is what Landlock checks (and read fails on a file without a
# trailing newline, such as the service account namespace).
rd() { : <"$1"; }
wr() { : >"$1"; }
# Must be allowed: rules the controller needs.
try read_template rd /etc/k8s-httpcache/vcl.tmpl
try read_sa_token rd /var/run/secrets/kubernetes.io/serviceaccount/namespace
try write_tmp wr /tmp/sandbox-probe
# Must be denied: outside every rule (world-readable, or writable by the
# container user, without the sandbox).
try read_etc_passwd rd /etc/passwd
try read_static_files rd /etc/k8s-httpcache-static/robots.txt
try write_workdir wr /var/lib/varnish/sandbox-probe
try exec_other '"$PROBE_DIR"'/other.sh
echo "PROBE done"
# Stay up: the controller restarts an exiting varnishncsa and gives up after
# repeated crashes. Without executing anything the sandbox denies (sleep is no
# builtin in dash): wait on a child /bin/sh (this script'"'"'s interpreter, so
# allowed) that stops itself; wait returns only when it terminates.
sh -c '"'"'kill -STOP $$'"'"' &
wait
' \
  --from-literal=other.sh='#!/bin/sh
exit 0
' \
  --dry-run=client -o json | kubectl apply -f - >/dev/null

# deploy <extra arg...>: the manifest's deployment with the probe mounted and
# run as varnishncsa, plus extra controller args (before the "--").
deploy() {
  extra='[]'
  # printf with no arguments still prints one (empty) line.
  if [ $# -gt 0 ]; then extra=$(printf '%s\n' "$@" | jq -R . | jq -s .); fi
  kubectl apply -f .github/test/manifest.yaml >/dev/null
  kubectl get deployment k8s-httpcache -o json | jq --arg dir "$PROBE_DIR" --argjson extra "$extra" '
    .spec.template.spec.volumes += [{name: "sandbox-probe", configMap: {name: "k8s-httpcache-sandbox-probe", defaultMode: 493}}]
    | .spec.template.spec.containers[0].volumeMounts += [{name: "sandbox-probe", mountPath: $dir, readOnly: true}]
    | .spec.template.spec.containers[0].args |= (index("--") as $i
      | .[:$i] + ["--varnishncsa-enabled", "--varnishncsa-path=\($dir)/probe.sh"] + $extra + .[$i:])' |
    kubectl apply -f - >/dev/null
  kubectl rollout status deployment/k8s-httpcache --timeout=180s >/dev/null
}

# current_pod is a running pod of the current rollout: pods of the previous
# one may still be draining (Running, but being deleted).
current_pod() {
  kubectl get pods -l app=k8s-httpcache -o json |
    jq -r '[.items[] | select(.metadata.deletionTimestamp == null and .status.phase == "Running")][0].metadata.name // empty'
}

# probes prints the "name result" pairs a pod of the current rollout logged.
probes() {
  pod=$(current_pod)
  [ -n "$pod" ] || fail "no running pod"
  for _ in $(seq 1 30); do
    logs=$(kubectl logs "$pod" 2>/dev/null || true)
    if grep -q 'PROBE done' <<<"$logs"; then
      grep -o 'PROBE [a-z_]* [a-z]*' <<<"$logs" | awk '{print $2, $3}'
      return 0
    fi
    sleep 2
  done
  kubectl logs "$pod" --tail=40 >&2 || true
  fail "the probe never reported (pod $pod)"
}

# varnishd_reads_sa prints what varnishd's std.fileread() of the service
# account namespace file returned to a request ("" when denied: varnishd
# still answers 200). Fails unless the request got a 200, so a broken
# port-forward can't pass for a denial.
varnishd_reads_sa() {
  pod=$(current_pod)
  kubectl port-forward "$pod" 18089:8080 >/dev/null 2>&1 &
  pf=$!
  code=""
  bodyfile=$(mktemp)
  for _ in $(seq 1 30); do
    code=$(curl -s -o "$bodyfile" -w '%{http_code}' http://localhost:18089/sandbox/sa-namespace 2>/dev/null || true)
    [ "$code" = 200 ] && break
    sleep 1
  done
  kill "$pf" 2>/dev/null || true
  wait "$pf" 2>/dev/null || true
  body=$(cat "$bodyfile")
  rm -f "$bodyfile"
  [ "$code" = 200 ] || fail "GET /sandbox/sa-namespace: HTTP '${code}', want 200"
  printf '%s' "$body"
}

expect() { # $1 probes output, $2 name, $3 allowed|denied
  got=$(awk -v n="$2" '$1 == n {print $2}' <<<"$1")
  [ "$got" = "$3" ] || fail "probe $2: got '${got:-missing}', want $3"
  echo "ok: $2 $3"
}

echo "=== Sandbox on (default) ==="
deploy
pod=$(current_pod)
[ -n "$pod" ] || fail "no running pod"
applied=$(kubectl logs "$pod" | grep -o 'msg="process sandbox applied" sandbox=[^ ]*' | head -n 1 || true)
echo "${applied:-no sandbox line}"
[ -n "$applied" ] || fail "no 'process sandbox applied' log line"

# seccomp and no_new_privs, as the kernel reports them for the controller.
status=$(kubectl exec "$pod" -- cat /proc/1/status)
grep -qE '^Seccomp:[[:space:]]+2$' <<<"$status" || fail "controller is not in seccomp filter mode: $(grep '^Seccomp' <<<"$status")"
grep -qE '^NoNewPrivs:[[:space:]]+1$' <<<"$status" || fail "controller has no_new_privs unset"
echo "ok: controller Seccomp: 2 (filter), NoNewPrivs: 1"

out=$(probes)
for p in read_template read_sa_token write_tmp; do expect "$out" "$p" allowed; done
if grep -q 'sandbox=landlock' <<<"$applied"; then
  for p in read_etc_passwd read_static_files write_workdir exec_other; do expect "$out" "$p" denied; done
  kubectl logs "$pod" | grep -q 'msg="sandbox: varnishd confined by Landlock"' ||
    fail "no 'varnishd confined by Landlock' log line"
  sa=$(varnishd_reads_sa)
  # A failed std.fileread() is "" (Varnish 7+), or NULL, which Varnish 6.0
  # renders as "(null)" in resp.body.
  case "$sa" in
    "" | "(null)") ;;
    *) fail "varnishd read the service account directory: got '$sa', want nothing" ;;
  esac
  echo "ok: varnishd confined; its std.fileread() of the service account directory is denied"
else
  echo "SKIP: Landlock is not available on this kernel; denial probes not asserted"
fi

echo "=== Control: --landlock=false --varnishd-landlock=false ==="
deploy --landlock=false --varnishd-landlock=false
out=$(probes)
for p in read_template read_sa_token write_tmp read_etc_passwd read_static_files write_workdir exec_other; do
  expect "$out" "$p" allowed
done
sa=$(varnishd_reads_sa)
[ "$sa" = "default" ] || fail "unconfined varnishd: std.fileread() of the service account namespace got '$sa', want 'default'"
echo "ok: unconfined varnishd reads the service account directory"

echo "Sandbox test passed."
