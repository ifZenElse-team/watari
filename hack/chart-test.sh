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
#   - the Grafana dashboard ConfigMap (its data is the generated file) and
#     the alerts of the PrometheusRule;
#   - values that must be rejected (messages of the templates and the schema);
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
  for want in watari/Chart.yaml watari/values.yaml watari/values.schema.json watari/README.md watari/templates/crd.yaml watari/dashboards/watari.json; do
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
  rules=$(helm template watari "$PACKAGE" -n watari-system --set metrics.prometheusRule.enabled=true --show-only templates/prometheusrule.yaml)
  n=$(grep -cF "runbook_url: \"https://github.com/ifZenElse-team/watari/blob/${APP_VERSION}/docs/operator.md#" <<<"$rules" || true)
  [ "$n" = 9 ] || { echo "package: $n of 9 runbooks point at the docs of ${APP_VERSION}"; fail=1; }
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
  got=$(helm template "${pair%%:*}" "$CH" -n watari-system --show-only templates/deployment.yaml | awk '$1 == "name:" && !n++ { print $2 }')
  [ "$got" = "${pair##*:}" ] || { echo "release ${pair%%:*}: the operator is named $got, not ${pair##*:}"; fail=1; }
done
got=$(helm template prod "$CH" -n watari-system --set nameOverride=proxy --show-only templates/deployment.yaml | awk '$1 == "name:" && !n++ { print $2 }')
[ "$got" = prod-proxy-operator ] || { echo "nameOverride=proxy: the operator is named $got, not prod-proxy-operator"; fail=1; }

# The operator's object policy checks the object before a change as well
# (#112): an UPDATE must find the controlling Egress owner on oldObject, so
# that one patch cannot take over a foreign object by adding the label and
# the owner; the label is not required of the old object.
group=$(awk -F'"' '/^const Group/{print $2}' internal/apigroup/apigroup.go)
vap=$(helm template watari "$CH" -n watari-system --set 'admissionPolicy.validationActions={Deny}' --show-only templates/extras.yaml |
  awk '/^kind: /{k = $2} /^  name: /{n = $2} k == "ValidatingAdmissionPolicy" && n == "watari-operator-operator-objects"')
for want in "request.operation != 'UPDATE' ||" \
  "has(oldObject.metadata.ownerReferences) &&" \
  "oldObject.metadata.ownerReferences.exists(r, r.kind == 'Egress' && r.apiVersion == '$group/v1alpha1' && has(r.controller) && r.controller)"; do
  grep -qF -- "$want" <<<"$vap" || { echo "operator-objects policy: no \"$want\""; fail=1; }
done
if grep -qF "oldObject.metadata.labels" <<<"$vap"; then
  echo "operator-objects policy: the label is required of the old object (objects of 1.8.0 must stay manageable)"; fail=1
fi

# The Grafana dashboard ConfigMap: the sidecar label (configurable), and the
# data is exactly the generated file (internal/dashboard).
dash=$(helm template watari "$CH" -n watari-system --set metrics.grafanaDashboard.enabled=true \
  --set metrics.grafanaDashboard.annotations.grafana_folder=watari --show-only templates/dashboard.yaml)
grep -qxF '    grafana_dashboard: "1"' <<<"$dash" || { echo "dashboard: no sidecar label grafana_dashboard: \"1\""; fail=1; }
grep -qxF '    grafana_folder: watari' <<<"$dash" || { echo "dashboard: no annotation"; fail=1; }
if ! diff -u "$CH/dashboards/watari.json" <(awk 'f { sub(/^    /, ""); print } /^  watari\.json: \|-$/ { f = 1 }' <<<"$dash") >/dev/null; then
  echo "dashboard: the ConfigMap data differs from $CH/dashboards/watari.json"; fail=1
fi
got=$(helm template watari "$CH" -n watari-system --set metrics.grafanaDashboard.enabled=true --set metrics.grafanaDashboard.label=dashboards \
  --set metrics.grafanaDashboard.labelValue=watari --show-only templates/dashboard.yaml)
grep -qxF '    dashboards: "watari"' <<<"$got" || { echo "dashboard: metrics.grafanaDashboard.label is not used"; fail=1; }
if [ -n "$kc" ]; then conform "$dash" || { echo "kubeconform dashboard: failed"; fail=1; }; fi
# The alerts: every one by default, minus metrics.prometheusRule.disabled.
rules=$(helm template watari "$CH" -n watari-system --set metrics.prometheusRule.enabled=true --show-only templates/prometheusrule.yaml)
for a in WatariEgressVerdict WatariEgressDegraded WatariRolloutWaitingPromotion WatariServerStandsOut WatariAgentSlotsNearLimit \
  WatariAgentRefusesCluster WatariAgentUnreachable WatariClientCertificateExpiry WatariOperatorNoLeader; do
  grep -qxF "        - alert: $a" <<<"$rules" || { echo "prometheusRule: no alert $a"; fail=1; }
done
got=$(helm template watari "$CH" -n watari-system --set metrics.prometheusRule.enabled=true \
  --set 'metrics.prometheusRule.disabled={WatariEgressDegraded}' --set metrics.prometheusRule.runbookURL= --show-only templates/prometheusrule.yaml)
if grep -qF WatariEgressDegraded <<<"$got" || grep -qF runbook_url <<<"$got"; then
  echo "prometheusRule: disabled or runbookURL is not used"; fail=1
fi
# runbookURL not set: the docs of the chart's own release (appVersion, the
# tag), main from the source tree; set: as given.
want='runbook_url: "https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md#watariegressverdict"'
grep -qF -- "$want" <<<"$rules" || { echo "prometheusRule: the runbook of a source-tree chart is not on main"; fail=1; }
got=$(helm template watari "$CH" -n watari-system --set metrics.prometheusRule.enabled=true \
  --set metrics.prometheusRule.runbookURL=https://docs.example.com/watari/ops.md --show-only templates/prometheusrule.yaml)
grep -qF -- 'runbook_url: "https://docs.example.com/watari/ops.md#watarioperatornoleader"' <<<"$got" ||
  { echo "prometheusRule: runbookURL is not used"; fail=1; }
helm package "$CH" --version 9.8.7-rc.6 --app-version v9.8.7-rc.6 -d "$tmp/tagged" >/dev/null
got=$(helm template watari "$tmp/tagged/watari-9.8.7-rc.6.tgz" -n watari-system --set metrics.prometheusRule.enabled=true \
  --show-only templates/prometheusrule.yaml)
n=$(grep -cF 'runbook_url: "https://github.com/ifZenElse-team/watari/blob/v9.8.7-rc.6/docs/operator.md#' <<<"$got" || true)
[ "$n" = 9 ] || { echo "prometheusRule: $n of 9 runbooks point at the docs of the chart's tag v9.8.7-rc.6"; fail=1; }

# Values that must be rejected with a message (not rendered).
reject() {
  local want=$1; shift
  if out=$(helm template watari "$CH" -n watari-system "$@" 2>&1); then
    echo "accepted although it must fail: $*"; fail=1
  elif ! grep -qF -- "$want" <<<"$out"; then
    echo "rejected without the expected message ($want): $*"; printf '%s\n' "$out" | tail -3; fail=1
  fi
}
reject "watch.mode: list requires watch.namespaces" --set watch.mode=list
reject "serviceAccount.create: false requires serviceAccount.name" --set serviceAccount.create=false
reject "Deny and Warn exclude each other" --set 'admissionPolicy.validationActions={Deny,Warn}'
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
reject "validationActions" --set 'admissionPolicy.validationActions={Block}'
reject "disabled" --set 'metrics.prometheusRule.disabled={WatariNoSuchAlert}'
reject "slotsRatio" --set metrics.prometheusRule.thresholds.slotsRatio=2
reject "lable" --set metrics.grafanaDashboard.lable=x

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
  notes "cluster-a-<ns>-<name>" -f "$CH/ci/full-values.yaml"
  # Hardening: a line when the policies only report, or either part is off.
  notes "the admission policies report violations (Warn, Audit)"
  notes "the admission policies are off" --set admissionPolicy.enabled=false
  notes "the operator NetworkPolicy is off" --set networkPolicy.enabled=false
  if out=$(helm install watari "$CH" -n watari-system --dry-run=client --kubeconfig /dev/null -f "$CH/ci/no-nodes-values.yaml" 2>&1) &&
    grep -q "admission policies" <<<"$(sed -n '/^NOTES:/,$p' <<<"$out")"; then
    echo "NOTES: a hardening line about the admission policies although they deny"; fail=1
  fi
fi

helm package "$CH" -d "$tmp/dist" >/dev/null
package_contents "$tmp"/dist/watari-*.tgz
exit $fail
