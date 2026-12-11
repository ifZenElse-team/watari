#!/usr/bin/env bash
# chart-test.sh: chart checks.
#
#   - helm lint;
#   - golden files of helm template for every charts/watari/ci/*-values.yaml
#     (charts/watari/tests/golden; update with UPDATE=1);
#   - kubeconform against the Kubernetes schemas and, for the custom
#     resources the chart renders (ServiceMonitor, PodMonitor, PrometheusRule,
#     HTTPRoute), the schemas of the CRDs catalog (CRD_SCHEMAS overrides the
#     location; KUBECONFORM is the path to the binary; without it the step is
#     skipped with a warning, CI has it). The Egress CRD and the examples are
#     checked by the Go tests (hack/gen, internal/operator);
#   - values that must be rejected (messages of the templates and the schema);
#   - values of the previous charts render (helm upgrade --reuse-values,
#     charts/watari/tests/previous);
#   - the chart as a subchart (global values), NOTES.txt, the package contents.
#
# PACKAGE=<chart.tgz> checks a packaged chart instead (the release workflow):
# lint and template of the archive itself, and its default image must be
# IMAGE (repository) with the tag APP_VERSION.
set -euo pipefail
cd "$(dirname "$0")/.."
CH=charts/watari
fail=0
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# The archive holds what a user needs and nothing of the tests.
package_contents() {
  local list
  list=$(tar -tzf "$1")
  for want in watari/Chart.yaml watari/values.yaml watari/values.schema.json watari/README.md watari/templates/crd.yaml; do
    grep -qxF "$want" <<<"$list" || { echo "package: no $want"; fail=1; }
  done
  if grep -qE '^watari/(ci|tests)/' <<<"$list"; then
    echo "package: test files are packaged (.helmignore)"; grep -E '^watari/(ci|tests)/' <<<"$list" | head -5; fail=1
  fi
}

if [ -n "${PACKAGE:-}" ]; then
  : "${IMAGE:?IMAGE is the image repository the package must default to}" "${APP_VERSION:?APP_VERSION is the tag of the release}"
  helm lint --strict "$PACKAGE" >/dev/null
  package_contents "$PACKAGE"
  out=$(helm template watari "$PACKAGE" -n watari-system)
  want="image: \"${IMAGE}:${APP_VERSION}\""
  grep -qF -- "$want" <<<"$out" || { echo "package: the operator image is not $want"; grep -n 'image:' <<<"$out" | head -3; fail=1; }
  grep -qF -- "value: \"${IMAGE}:${APP_VERSION}\"" <<<"$out" || { echo "package: WATARI_IMAGE is not ${IMAGE}:${APP_VERSION}"; fail=1; }
  meta=$(helm show chart "$PACKAGE")
  grep -qF -- "image: ${IMAGE}:${APP_VERSION}" <<<"$meta" || { echo "package: artifacthub.io/images does not name ${IMAGE}:${APP_VERSION}"; fail=1; }
  if helm show all "$PACKAGE" | grep -n 'registry\.example\.com/watari:' ; then
    echo "package: the placeholder image is still referenced"; fail=1
  fi
  exit $fail
fi

helm lint --strict "$CH" >/dev/null

kc=${KUBECONFORM:-$(command -v kubeconform || true)}
crd_schemas=${CRD_SCHEMAS:-'https://raw.githubusercontent.com/datreeio/CRDs-catalog/main/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json'}
# The schemas are downloaded: a failed download is retried.
conform() {
  local i
  for i in 1 2 3; do
    if "$kc" -strict -summary -kubernetes-version "${KUBE_VERSION:-1.30.0}" \
      -schema-location default -schema-location "$crd_schemas" -skip CustomResourceDefinition <<<"$1"; then
      return 0
    fi
    sleep $((i * 3))
  done
  return 1
}

# golden <name> <output>: compare with (or, with UPDATE=1, write) a golden file.
golden() {
  local file="$CH/tests/golden/$1.yaml"
  if [ "${UPDATE:-}" = 1 ]; then
    printf '%s\n' "$2" > "$file"
  elif ! diff -u "$file" <(printf '%s\n' "$2") >/dev/null; then
    echo "golden $1: helm template output changed (review and update: UPDATE=1 hack/chart-test.sh)"
    diff -u "$file" <(printf '%s\n' "$2") | head -40 || true
    fail=1
  fi
}

for v in "$CH"/ci/*-values.yaml; do
  name=$(basename "$v" -values.yaml)
  helm lint --strict "$CH" -f "$v" >/dev/null
  # Empty lines are removed: helm 3 and 4 place them differently.
  out=$(helm template watari "$CH" -n watari-system -f "$v" | grep -v '^[[:space:]]*$')
  golden "$name" "$out"
  if [ -n "$kc" ]; then
    conform "$out" || { echo "kubeconform $name: failed"; fail=1; }
  else
    echo "kubeconform not found: schema check skipped"
  fi
done
# A golden without values is stale.
for g in "$CH"/tests/golden/*.yaml; do
  name=$(basename "$g" .yaml)
  [ "$name" = release-watari ] || [ -f "$CH/ci/$name-values.yaml" ] || { echo "golden $name: no $CH/ci/$name-values.yaml"; fail=1; }
done

# The default names of the install instructions: release "watari" in namespace
# "watari-system" gives objects named "watari-operator..." (the release name
# already names the product, so it is not repeated).
# Without the CRD: it does not depend on the release name and is in the goldens above.
out=$(helm template watari "$CH" -n watari-system --set crds.enabled=false | grep -v '^[[:space:]]*$')
golden release-watari "$out"
for want in "name: watari-operator" "name: watari-operator-controller" "name: watari-operator-controller-nodes" \
  "name: watari-operator-lease" "namespace: watari-system"; do
  grep -qxE "[[:space:]]*${want}" <<<"$out" || { echo "release watari: no line \"$want\""; fail=1; }
done
if grep -qiE "watari-watari|egress-operator|egress-controller" <<<"$out"; then
  echo "release watari: unexpected object names"; grep -niE "watari-watari|egress-operator|egress-controller" <<<"$out" | head -5; fail=1
fi
# Other release names: "<release>-watari-operator" for a release that does
# not name the product (nameOverride replaces "watari" there).
for pair in "watari:watari-operator" "my-watari:my-watari-operator" "prod:prod-watari-operator" \
  "watari-operator:watari-operator" "egress:egress-watari-operator"; do
  got=$(helm template "${pair%%:*}" "$CH" -n watari-system --show-only templates/deployment.yaml | awk '$1 == "name:" { print $2; exit }')
  [ "$got" = "${pair##*:}" ] || { echo "release ${pair%%:*}: the operator is named $got, not ${pair##*:}"; fail=1; }
done
got=$(helm template prod "$CH" -n watari-system --set nameOverride=proxy --show-only templates/deployment.yaml | awk '$1 == "name:" { print $2; exit }')
[ "$got" = prod-proxy-operator ] || { echo "nameOverride=proxy: the operator is named $got, not prod-proxy-operator"; fail=1; }

# Values that must be rejected with a message (not rendered).
# reject_chart <chart> <message> <helm args...>; reject: the chart of the tree.
reject_chart() {
  local chart=$1 want=$2; shift 2
  if out=$(helm template watari "$chart" -n watari-system "$@" 2>&1); then
    echo "accepted although it must fail: $chart $*"; fail=1
  elif ! grep -qF -- "$want" <<<"$out"; then
    echo "rejected without the expected message ($want): $chart $*"; printf '%s\n' "$out" | tail -3; fail=1
  fi
}
reject() { reject_chart "$CH" "$@"; }
# accept_chart <chart> <helm args...>: renders; the output is in $out.
accept_chart() {
  local chart=$1; shift
  if ! out=$(helm template watari "$chart" -n watari-system "$@" 2>&1); then
    echo "rejected although it must render: $chart $*"; printf '%s\n' "$out" | tail -3; fail=1
  fi
}
reject "clusterWide is no longer supported" --set clusterWide=true --set watch.mode=own
reject "watch.mode: own" --set clusterWide=false
reject "egress.* is no longer supported" --set egress.create=true
reject "egress.* is no longer supported" --set egress.spec.copies.count=2
reject "egress.* is no longer supported" --set egress=yes
# A leftover that asks for nothing is ignored: clusterWide that agrees with
# watch.mode, the egress block of the earlier defaults.
accept_chart "$CH" --set clusterWide=true
accept_chart "$CH" --set clusterWide=false --set watch.mode=own
accept_chart "$CH" --set egress.create=false --set egress.name=watari --set egress.namespace= --set-json 'egress.spec={}'
reject "watch.mode: list requires watch.namespaces" --set watch.mode=list
reject "serviceAccount.create: false requires serviceAccount.name" --set serviceAccount.create=false
# The web UI is exposed only with everything named: the object, its namespace, the host, TLS.
ui="--set uiIngress.enabled=true"
reject "uiIngress.egressName" $ui
reject "uiIngress.tls" $ui --set uiIngress.egressName=x
reject "uiIngress.egressNamespace" $ui --set uiIngress.egressName=x --set 'uiIngress.tls[0].secretName=t'
reject "uiIngress.host" $ui --set uiIngress.egressName=x --set 'uiIngress.tls[0].secretName=t' --set uiIngress.egressNamespace=team-a
route="--set uiHTTPRoute.enabled=true"
reject "uiHTTPRoute.egressName" $route
reject "uiHTTPRoute.parentRefs" $route --set uiHTTPRoute.egressName=x
reject "uiHTTPRoute.egressNamespace" $route --set uiHTTPRoute.egressName=x --set 'uiHTTPRoute.parentRefs[0].name=gateway'
# The schema (helm 3 and 4 word the errors differently: the test looks for the place).
reject "must be one of" --set watch.mode=cluster
reject "clusterName" --set clusterName=Not_A_Name # [a-z0-9-]{0,20}
reject "noSuchValue" --set noSuchValue=1
reject "limit" --set resources.limit.memory=64Mi
reject "storage" --set resources.requests.storage=1Gi
reject "efect" --set 'tolerations[0].efect=NoSchedule'
reject "tolerations" --set 'tolerations[0].operator=Exist'
reject "nam" --set 'imagePullSecrets[0].nam=registry-credentials'
reject "intervall" --set metrics.serviceMonitor.intervall=1m
reject "interval" --set metrics.podMonitor.interval=soon
reject "secretname" --set 'uiIngress.tls[0].secretname=t'
reject "parentRefs" --set 'uiHTTPRoute.parentRefs[0].nmae=gateway'
reject "podselector" --set 'networkPolicy.metricsFrom[0].podselector.matchLabels.a=b'
reject "anotations" --set serviceAccount.anotations.a=b
reject "enable" --set pdb.enable=false

# Values of the previous chart render. "helm upgrade --reuse-values" renders
# the new chart with the values.yaml of the chart the release was installed
# with (charts/watari/tests/previous/<version>.yaml) in place of its own: the
# values added since are missing, the removed ones are there with their old
# defaults. Such an upgrade must render exactly what the current defaults
# give (only the old placeholder image differs), and fail only where the old
# values ask for something this chart does not do. The same old values given
# with -f (a copy of the old values.yaml kept as the values file) render too.
reuse_chart() {
  local dir="$tmp/reuse-$1"
  if [ ! -d "$dir" ]; then
    mkdir -p "$dir"
    cp -R "$CH" "$dir/watari"
    cp "$CH/tests/previous/$1.yaml" "$dir/watari/values.yaml"
  fi
  printf '%s\n' "$dir/watari"
}
for v in 1.7.0 1.8.0-rc.7; do
  prev="$CH/tests/previous/$v.yaml"
  old=$(reuse_chart "$v")
  repo=$(awk '$1 == "repository:" { print $2; exit }' "$prev")
  accept_chart "$old" --set clusterName=east
  got=$out
  accept_chart "$CH" --set clusterName=east --set image.repository="$repo"
  if ! diff -u <(printf '%s\n' "$out") <(printf '%s\n' "$got") >/dev/null; then
    echo "previous chart $v: --reuse-values renders something else than the defaults"
    diff -u <(printf '%s\n' "$out") <(printf '%s\n' "$got") | head -40 || true
    fail=1
  fi
  accept_chart "$CH" -f "$prev" --set clusterName=east
  # What the old values ask for and this chart does not do.
  reject_chart "$old" "egress.* is no longer supported" --set egress.create=true
  reject_chart "$old" "egress.* is no longer supported" --set egress.spec.copies.count=2
  reject_chart "$CH" "egress.* is no longer supported" -f "$prev" --set egress.create=true
  # The web UI of 1.8.0 names the object (egressName defaulted to egress.name).
  reject_chart "$old" "uiIngress.egressName" --set uiIngress.enabled=true --set 'uiIngress.tls[0].secretName=t'
  reject_chart "$old" "uiHTTPRoute.egressName" --set uiHTTPRoute.enabled=true --set 'uiHTTPRoute.parentRefs[0].name=gateway'
done
# 1.6.0 had clusterWide: false (the operator watched only its own namespace):
# that is watch.mode: own, and the upgrade says so until it is set.
old=$(reuse_chart 1.6.0)
reject_chart "$old" "watch.mode: own"
reject_chart "$CH" "watch.mode: own" -f "$CH/tests/previous/1.6.0.yaml"
accept_chart "$old" --set watch.mode=own
accept_chart "$CH" -f "$CH/tests/previous/1.6.0.yaml" --set watch.mode=own

# As a subchart: the root schema accepts the values a parent shares, and
# global.imageRegistry and global.imagePullSecrets reach the operator pods.
mkdir -p "$tmp/parent/charts"
cp -R "$CH" "$tmp/parent/charts/watari"
printf 'apiVersion: v2\nname: parent\nversion: 0.0.0\n' > "$tmp/parent/Chart.yaml"
if out=$(helm template parent "$tmp/parent" -n watari-system --set global.imageRegistry=mirror.example.com \
  --set 'global.imagePullSecrets[0]=mirror-credentials' --set global.storageClass=fast 2>&1); then
  grep -qF 'image: "mirror.example.com/watari:dev"' <<<"$out" || { echo "subchart: global.imageRegistry is not used"; grep -n 'image:' <<<"$out" | head -3; fail=1; }
  grep -qF -- '- name: mirror-credentials' <<<"$out" || { echo "subchart: global.imagePullSecrets is not used"; fail=1; }
else
  echo "subchart: helm template failed"; printf '%s\n' "$out" | tail -3; fail=1
fi

# NOTES.txt renders in every mode. helm template does not render it, and
# helm 3 needs a cluster for install --dry-run: there the check is skipped.
notes() {
  local want=$1; shift
  if out=$(helm install watari "$CH" -n watari-system --dry-run=client --kubeconfig /dev/null "$@" 2>&1); then
    out=$(sed -n '/^NOTES:/,$p' <<<"$out")
    grep -qF -- "$want" <<<"$out" || { echo "NOTES: no \"$want\" with: $*"; fail=1; }
    if grep -qE '<no value>|%!' <<<"$out"; then echo "NOTES: unrendered value with: $*"; grep -nE '<no value>|%!' <<<"$out"; fail=1; fi
  elif grep -qiE 'unreachable|kubeconfig|cluster' <<<"$out"; then
    echo "NOTES.txt: not rendered (this helm needs a cluster for install --dry-run): skipped"; return 1
  else
    echo "NOTES: rendering failed with: $*"; printf '%s\n' "$out" | tail -3; fail=1
  fi
}
if notes "examples/minimal.yaml"; then
  # The jsonpath command is printed as it is typed: a literal \n inside the
  # quotes, on the same line, not a line break.
  notes "{.status.peers.cluster}{\"\\n\"}'"
  notes "deploy/crd/egresses.yaml" --set crds.enabled=false
  notes "watch.namespaces (team-a) is ignored" --set 'watch.namespaces[0]=team-a'
  notes "namespaces: team-a,team-b" -f "$CH/ci/list-values.yaml"
  notes "https://watari.example.com/" -f "$CH/ci/full-values.yaml"
  notes "cluster-a-<name>" -f "$CH/ci/full-values.yaml"
fi

helm package "$CH" -d "$tmp/dist" >/dev/null
package_contents "$tmp"/dist/watari-*.tgz
exit $fail
