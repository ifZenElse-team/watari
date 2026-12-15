{{- define "watari.name" -}}{{ .Values.nameOverride | default "watari" }}{{- end -}}

{{/* Base of the object names: fullnameOverride; otherwise the release name when it
     already names the product (it contains nameOverride, by default "watari"),
     otherwise "<release>-<nameOverride or watari>". */}}
{{- define "watari.fullname" -}}
{{- $name := include "watari.name" . -}}
{{- if .Values.fullnameOverride -}}{{ .Values.fullnameOverride | trunc 50 | trimSuffix "-" }}
{{- else if contains $name .Release.Name -}}{{ .Release.Name | trunc 50 | trimSuffix "-" }}
{{- else -}}{{ printf "%s-%s" .Release.Name $name | trunc 50 | trimSuffix "-" }}{{- end -}}
{{- end -}}

{{/* commonLabels cannot replace the labels the chart and the operator rely on. */}}
{{- define "watari.labels" -}}
app.kubernetes.io/name: watari-operator
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: watari
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- with omit .Values.commonLabels "app.kubernetes.io/name" "app.kubernetes.io/instance" "app.kubernetes.io/part-of" "app.kubernetes.io/managed-by" "app.kubernetes.io/version" "helm.sh/chart" }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "watari.selector" -}}
app.kubernetes.io/name: watari-operator
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Image reference. global.imageRegistry replaces the registry host of
     image.repository (its first path component when that looks like a host:
     it has a dot or a port, or is "localhost"); a repository without a host
     is put under the registry as it is. */}}
{{- define "watari.image" -}}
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
{{- define "watari.imagePullSecrets" -}}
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
{{- define "watari.operator" -}}
{{- $f := include "watari.fullname" . -}}
{{- if hasSuffix "operator" $f -}}{{ $f }}{{- else -}}{{ $f }}-operator{{- end -}}
{{- end -}}
{{- define "watari.operatorSA" -}}
{{- if .Values.serviceAccount.create -}}{{ .Values.serviceAccount.name | default (include "watari.operator" .) }}
{{- else -}}{{ required "serviceAccount.create: false requires serviceAccount.name (an existing ServiceAccount of the release namespace)" .Values.serviceAccount.name }}{{- end -}}
{{- end -}}
{{- define "watari.controllerRole" -}}{{ include "watari.operator" . }}-controller{{- end -}}
{{- define "watari.nodesRole" -}}{{ include "watari.operator" . }}-controller-nodes{{- end -}}

{{/* Watch mode: all | own | list. */}}
{{- define "watari.watchMode" -}}
{{- $m := (.Values.watch | default dict).mode | default "all" -}}
{{- if and (eq $m "list") (not (.Values.watch | default dict).namespaces) -}}
{{- fail "watch.mode: list requires watch.namespaces" -}}
{{- end -}}
{{- $m -}}
{{- end -}}

{{/* Watched namespaces, comma-separated (empty: all). */}}
{{- define "watari.watchNamespaces" -}}
{{- $m := include "watari.watchMode" . -}}
{{- if eq $m "own" -}}{{ .Release.Namespace }}{{- else if eq $m "list" -}}{{ join "," (uniq .Values.watch.namespaces) }}{{- end -}}
{{- end -}}

{{/* Suffix of the controller ServiceAccounts, "<Egress>-controller" (internal/operator.ControllerSASuffix). */}}
{{- define "watari.controllerSASuffix" -}}-controller{{- end -}}

{{/* The marker verb of the controller role on egresses: a permission no API
server acts on, held only by the controllers (and by subjects with every
verb). The admission policies recognize a controller by it. */}}
{{- define "watari.controllerMarkerVerb" -}}watari-controller{{- end -}}

{{/* The runbook address of the alerts: metrics.prometheusRule.runbookURL when
     set (empty: none; null: as not set), otherwise docs/operator.md of the chart's own release
     (appVersion is the tag), main for a chart from the source tree. */}}
{{- define "watari.runbookURL" -}}
{{- $p := .Values.metrics.prometheusRule -}}
{{- if and (hasKey $p "runbookURL") (not (kindIs "invalid" $p.runbookURL)) -}}
{{- $p.runbookURL -}}
{{- else -}}
{{- $ref := .Chart.AppVersion -}}
{{- if not (regexMatch "^v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?$" $ref) }}{{ $ref = "main" }}{{ end -}}
https://github.com/ifZenElse-team/watari/blob/{{ $ref }}/docs/operator.md
{{- end -}}
{{- end -}}
