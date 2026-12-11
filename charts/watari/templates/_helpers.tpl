{{- define "egress.name" -}}egress{{- end -}}

{{/* Base of the object names: the release name when it already names the product
     ("watari", or "egress" as older installations do), otherwise "<release>-egress". */}}
{{- define "egress.fullname" -}}
{{- if or (contains "egress" .Release.Name) (contains "watari" .Release.Name) -}}{{ .Release.Name | trunc 50 | trimSuffix "-" }}{{- else -}}{{ printf "%s-egress" .Release.Name | trunc 50 | trimSuffix "-" }}{{- end -}}
{{- end -}}

{{- define "egress.labels" -}}
app.kubernetes.io/name: egress-operator
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: egress
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "egress.selector" -}}
app.kubernetes.io/name: egress-operator
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "egress.image" -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- $ref := printf "%s:%s" .Values.image.repository $tag -}}
{{- if .Values.image.digest -}}{{- $ref = printf "%s@%s" $ref .Values.image.digest -}}{{- end -}}
{{- $ref -}}
{{- end -}}

{{/* Name of the operator objects: "<release>-operator" (without repetition if the release
     is named that way). It does not clash with the names of Egress objects (<egress>,
     <egress>-controller...), so the chart can be installed in the namespace of an existing
     installation. */}}
{{- define "egress.operator" -}}
{{- $f := include "egress.fullname" . -}}
{{- if hasSuffix "operator" $f -}}{{ $f }}{{- else -}}{{ $f }}-operator{{- end -}}
{{- end -}}
{{- define "egress.operatorSA" -}}{{ include "egress.operator" . }}{{- end -}}
{{- define "egress.controllerRole" -}}{{ include "egress.operator" . }}-controller{{- end -}}
{{- define "egress.nodesRole" -}}{{ include "egress.operator" . }}-controller-nodes{{- end -}}

{{/* Watch mode: all | own | list (the former clusterWide is rejected with a message). */}}
{{- define "egress.watchMode" -}}
{{- if hasKey .Values "clusterWide" -}}
{{- fail (printf "clusterWide is no longer supported (1.7.0): use watch.mode instead: %s. See docs/operator.md, \"Layout and watch modes\"" (ternary "watch.mode: all (now the default), so just remove clusterWide" "watch.mode: own" (eq (toString .Values.clusterWide) "true"))) -}}
{{- end -}}
{{- $m := .Values.watch.mode -}}
{{- if and (eq $m "list") (not .Values.watch.namespaces) -}}
{{- fail "watch.mode: list requires watch.namespaces" -}}
{{- end -}}
{{- $m -}}
{{- end -}}

{{/* Watched namespaces, comma-separated (empty: all). */}}
{{- define "egress.watchNamespaces" -}}
{{- $m := include "egress.watchMode" . -}}
{{- if eq $m "own" -}}{{ .Release.Namespace }}{{- else if eq $m "list" -}}{{ join "," (uniq .Values.watch.namespaces) }}{{- end -}}
{{- end -}}

{{- define "egress.egressNamespace" -}}{{ .Values.egress.namespace | default .Release.Namespace }}{{- end -}}

{{/* Prefix of the controller ServiceAccounts (internal/operator.ControllerSAPrefix). */}}
{{- define "egress.controllerSAPrefix" -}}egress-controller-{{- end -}}
