#!/usr/bin/env bash
# chart-test.sh: chart checks. helm lint, golden files of helm template
# (charts/watari/tests/golden; update with UPDATE=1), kubeconform against the
# Kubernetes schemas (the CRD itself is checked by the API server: the
# examples test and the end-to-end run; KUBECONFORM is the path to the
# binary; without it the step is skipped with a warning, CI has it).
set -euo pipefail
cd "$(dirname "$0")/.."
CH=charts/watari
helm lint --strict "$CH" >/dev/null
fail=0
for v in "$CH"/ci/*-values.yaml; do
  name=$(basename "$v" -values.yaml)
  helm lint --strict "$CH" -f "$v" >/dev/null
  # Empty lines are removed: helm 3 and 4 place them differently.
  out=$(helm template egress "$CH" -n egress -f "$v" | grep -v '^[[:space:]]*$')
  golden="$CH/tests/golden/$name.yaml"
  if [ "${UPDATE:-}" = 1 ]; then
    printf '%s\n' "$out" > "$golden"
  elif ! diff -u "$golden" <(printf '%s\n' "$out") >/dev/null; then
    echo "golden $name: helm template output changed (review and update: UPDATE=1 hack/chart-test.sh)"
    diff -u "$golden" <(printf '%s\n' "$out") | head -40 || true
    fail=1
  fi
  kc=${KUBECONFORM:-$(command -v kubeconform || true)}
  if [ -n "$kc" ]; then
    printf '%s\n' "$out" | "$kc" -strict -summary -kubernetes-version "${KUBE_VERSION:-1.30.0}" \
      -skip Egress,ServiceMonitor,HTTPRoute,CustomResourceDefinition
  else
    echo "kubeconform not found: schema check skipped"
  fi
done
# The default names of the install instructions: release "watari" in namespace
# "watari-system" gives objects named "watari-operator..." (no "-egress" in
# between). The goldens above keep the names of an older installation (release
# "egress" in namespace "egress").
# Without the CRD: it does not depend on the release name and is in the goldens above.
out=$(helm template watari "$CH" -n watari-system --set crds.enabled=false | grep -v '^[[:space:]]*$')
golden="$CH/tests/golden/release-watari.yaml"
if [ "${UPDATE:-}" = 1 ]; then
  printf '%s\n' "$out" > "$golden"
elif ! diff -u "$golden" <(printf '%s\n' "$out") >/dev/null; then
  echo "golden release-watari: helm template output changed (review and update: UPDATE=1 hack/chart-test.sh)"
  diff -u "$golden" <(printf '%s\n' "$out") | head -40 || true
  fail=1
fi
for want in "name: watari-operator" "name: watari-operator-controller" "name: watari-operator-controller-nodes" \
  "name: watari-operator-lease" "namespace: watari-system"; do
  grep -qxE "[[:space:]]*${want}" <<<"$out" || { echo "release watari: no line \"$want\""; fail=1; }
done
if grep -qE "watari-egress|^[[:space:]]*name: egress-operator" <<<"$out"; then
  echo "release watari: unexpected object names"; grep -nE "watari-egress|^[[:space:]]*name: egress-operator" <<<"$out" | head -5; fail=1
fi
# Values that must be rejected with a message (not rendered).
reject() {
  local want=$1; shift
  if out=$(helm template egress "$CH" -n egress "$@" 2>&1); then
    echo "accepted although it must fail: $*"; fail=1
  elif ! grep -qF -- "$want" <<<"$out"; then
    echo "rejected without the expected message ($want): $*"; printf '%s\n' "$out" | tail -3; fail=1
  fi
}
reject "clusterWide is no longer supported" --set clusterWide=true
reject "watch.mode: own" --set clusterWide=false
reject "watch.mode: list requires watch.namespaces" --set watch.mode=list
reject "must be one of" --set watch.mode=cluster # the schema (helm 3 and 4 word it differently)
reject "clusterName" --set clusterName=Not_A_Name # the schema: [a-z0-9-]{0,20}
exit $fail
