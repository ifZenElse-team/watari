{{- /*
Values of a chart before 1.8.0. "helm upgrade --reuse-values" renders this
chart with the values.yaml of the chart the release was installed with
instead of this one, so the values added since 1.6.0 are missing there (and
the removed ones are present: see "egress.watchMode"). egress.fillValues adds the
missing ones with the defaults of values.yaml; a key the values have is never
changed. It runs only for values without serviceAccount, which every
values.yaml since 1.8.0 has and the templates cannot do without.
hack/chart-test.sh renders the chart with the values of earlier charts
(charts/watari/tests/previous) and compares the result with the defaults:
a value added to values.yaml must be added here too.
*/ -}}
{{- define "egress.addedValues" -}}
global: {imageRegistry: "", imagePullSecrets: []}
nameOverride: ""
fullnameOverride: ""
commonLabels: {}
watch: {mode: all, namespaces: []}
clusterName: ""
admissionPolicy: {deniedNamespaces: [kube-system, kube-public, kube-node-lease], namespaceLabel: ""}
serviceAccount: {create: true, name: "", annotations: {}}
rbac: {aggregate: true}
allowUnsafeSecurityContext: false
extraArgs: []
extraEnv: []
topologySpreadConstraints: []
terminationGracePeriodSeconds: 10
strategy: {}
podSecurityContext: {runAsNonRoot: true, runAsUser: 65534, runAsGroup: 65534, seccompProfile: {type: RuntimeDefault}}
securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, privileged: false, capabilities: {drop: [ALL]}}
pdb: {enabled: true}
service: {annotations: {}}
metrics:
  serviceMonitor: {enabled: false, namespace: "", interval: 30s, scrapeTimeout: "", labels: {}, relabelings: [], metricRelabelings: []}
  podMonitor: {enabled: false, namespace: "", interval: 30s, scrapeTimeout: "", labels: {}, relabelings: [], metricRelabelings: []}
  prometheusRule:
    enabled: false
    namespace: ""
    labels: {}
    for: {verdict: 5m, promotion: 1h, leader: 5m}
    severity: {verdict: critical, promotion: warning, leader: critical}
uiIngress: {egressNamespace: ""}
uiHTTPRoute: {egressNamespace: ""}
{{- end -}}
{{- define "egress.fillMissing" -}}
{{- $dst := .dst -}}
{{- range $k, $v := .src -}}
{{- if not (hasKey $dst $k) -}}
{{- $_ := set $dst $k $v -}}
{{- else if and (kindIs "map" $v) (kindIs "map" (get $dst $k)) -}}
{{- include "egress.fillMissing" (dict "dst" (get $dst $k) "src" $v) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- define "egress.fillValues" -}}
{{- if not (hasKey .Values "serviceAccount") -}}
{{- include "egress.fillMissing" (dict "dst" .Values "src" (fromYaml (include "egress.addedValues" .))) -}}
{{- end -}}
{{- end -}}

{{- define "egress.name" -}}{{ .Values.nameOverride | default "egress" }}{{- end -}}

{{/* Base of the object names: fullnameOverride; otherwise the release name when it
     already names the product (it contains nameOverride, by default "egress" as older
     installations do, or "watari"), otherwise "<release>-<nameOverride or egress>".
     The defaults give the names every existing release already has. */}}
{{- define "egress.fullname" -}}
{{- $name := include "egress.name" . -}}
{{- if .Values.fullnameOverride -}}{{ .Values.fullnameOverride | trunc 50 | trimSuffix "-" }}
{{- else if or (contains $name .Release.Name) (and (not .Values.nameOverride) (contains "watari" .Release.Name)) -}}{{ .Release.Name | trunc 50 | trimSuffix "-" }}
{{- else -}}{{ printf "%s-%s" .Release.Name $name | trunc 50 | trimSuffix "-" }}{{- end -}}
{{- end -}}

{{/* commonLabels cannot replace the labels the chart and the operator rely on. */}}
{{- define "egress.labels" -}}
{{- include "egress.fillValues" . -}}
app.kubernetes.io/name: egress-operator
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: egress
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- with omit .Values.commonLabels "app.kubernetes.io/name" "app.kubernetes.io/instance" "app.kubernetes.io/part-of" "app.kubernetes.io/managed-by" "app.kubernetes.io/version" "helm.sh/chart" }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "egress.selector" -}}
app.kubernetes.io/name: egress-operator
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Image reference. global.imageRegistry replaces the registry host of
     image.repository (its first path component when that looks like a host:
     it has a dot or a port, or is "localhost"); a repository without a host
     is put under the registry as it is. */}}
{{- define "egress.image" -}}
{{- $repo := .Values.image.repository -}}
{{- $registry := (.Values.global).imageRegistry | default "" | trimSuffix "/" -}}
{{- if $registry -}}
{{- $parts := splitList "/" $repo -}}
{{- $host := first $parts -}}
{{- if and (gt (len $parts) 1) (or (contains "." $host) (contains ":" $host) (eq $host "localhost")) -}}
{{- $repo = join "/" (rest $parts) -}}
{{- end -}}
{{- $repo = printf "%s/%s" $registry $repo -}}
{{- end -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- $ref := printf "%s:%s" $repo $tag -}}
{{- if .Values.image.digest -}}{{- $ref = printf "%s@%s" $ref .Values.image.digest -}}{{- end -}}
{{- $ref -}}
{{- end -}}

{{/* Pull secrets of the operator pods: global.imagePullSecrets, then
     imagePullSecrets, without duplicates; an item is {name: ...} or a name. */}}
{{- define "egress.imagePullSecrets" -}}
{{- $names := list -}}
{{- range concat ((.Values.global).imagePullSecrets | default list) (.Values.imagePullSecrets | default list) -}}
{{- if kindIs "map" . -}}{{- $names = append $names .name -}}{{- else -}}{{- $names = append $names . -}}{{- end -}}
{{- end -}}
{{- range uniq $names }}
- name: {{ . }}
{{- end -}}
{{- end -}}

{{/* Name of the operator objects: "<base>-operator" (without repetition if the base
     ends that way). It does not clash with the names of Egress objects (<egress>,
     <egress>-controller...), so the chart can be installed in the namespace of an existing
     installation. */}}
{{- define "egress.operator" -}}
{{- $f := include "egress.fullname" . -}}
{{- if hasSuffix "operator" $f -}}{{ $f }}{{- else -}}{{ $f }}-operator{{- end -}}
{{- end -}}
{{- define "egress.operatorSA" -}}
{{- if .Values.serviceAccount.create -}}{{ .Values.serviceAccount.name | default (include "egress.operator" .) }}
{{- else -}}{{ required "serviceAccount.create: false requires serviceAccount.name (an existing ServiceAccount of the release namespace)" .Values.serviceAccount.name }}{{- end -}}
{{- end -}}
{{- define "egress.controllerRole" -}}{{ include "egress.operator" . }}-controller{{- end -}}
{{- define "egress.nodesRole" -}}{{ include "egress.operator" . }}-controller-nodes{{- end -}}

{{- /*
Watch mode: all | own | list.

Values removed from earlier charts fail with a message only when they ask for
something this chart does not do. "helm upgrade --reuse-values" takes the
values.yaml of the chart the release was installed with, so the defaults of
an earlier chart reach these templates: clusterWide: false (1.6) and the
egress block with create: false and an empty spec (1.7 to 1.8.0-rc.7). Such
leftovers are ignored:
  - clusterWide is ignored when it agrees with watch.mode (true: all,
    false: own);
  - egress.* is ignored unless egress.create is true or egress.spec is not
    empty (the chart no longer creates the object).
*/ -}}
{{- define "egress.watchMode" -}}
{{- $m := (.Values.watch | default dict).mode | default "all" -}}
{{- $cw := .Values.clusterWide -}}
{{- if not (kindIs "invalid" $cw) -}}
{{- $want := ternary "all" "own" (eq (toString $cw) "true") -}}
{{- if ne $m $want -}}
{{- fail (printf "clusterWide is no longer supported (1.7.0): use watch.mode instead: %s. See docs/operator.md, \"Layout and watch modes\"" (ternary "watch.mode: all (now the default), so just remove clusterWide" "watch.mode: own" (eq $want "all"))) -}}
{{- end -}}
{{- end -}}
{{- $legacy := .Values.egress -}}
{{- if not (kindIs "invalid" $legacy) -}}
{{- if or (not (kindIs "map" $legacy)) (dig "create" false $legacy) (dig "spec" dict $legacy) -}}
{{- fail "egress.* is no longer supported (1.8.0): the chart does not create Egress objects. Remove the egress values and apply the object separately (kubectl apply -f egress.yaml, or a GitOps unit that depends on this release); uiIngress and uiHTTPRoute now name the object with egressName and egressNamespace. If this release created the object (egress.create: true), FIRST run: kubectl -n <namespace> annotate egress <name> helm.sh/resource-policy=keep - otherwise the upgrade deletes the object with its instances. See docs/operator.md, \"Helm chart\"" -}}
{{- end -}}
{{- end -}}
{{- if and (eq $m "list") (not (.Values.watch | default dict).namespaces) -}}
{{- fail "watch.mode: list requires watch.namespaces" -}}
{{- end -}}
{{- $m -}}
{{- end -}}

{{/* Watched namespaces, comma-separated (empty: all). */}}
{{- define "egress.watchNamespaces" -}}
{{- $m := include "egress.watchMode" . -}}
{{- if eq $m "own" -}}{{ .Release.Namespace }}{{- else if eq $m "list" -}}{{ join "," (uniq .Values.watch.namespaces) }}{{- end -}}
{{- end -}}

{{/* Prefix of the controller ServiceAccounts (internal/operator.ControllerSAPrefix). */}}
{{- define "egress.controllerSAPrefix" -}}egress-controller-{{- end -}}
