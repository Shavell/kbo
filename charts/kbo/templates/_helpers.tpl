{{/* Chart name, overridable with nameOverride. */}}
{{- define "kbo.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Fully qualified app name: fullnameOverride, else "<release>-<name>", or the
release name alone when it already contains the chart name.
*/}}
{{- define "kbo.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* The version that is actually deployed (image tag), usable as a label value. */}}
{{- define "kbo.version" -}}
{{- default .Chart.AppVersion .Values.image.tag | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "kbo.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kbo.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "kbo.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "kbo.selectorLabels" . }}
app.kubernetes.io/version: {{ include "kbo.version" . | quote }}
app.kubernetes.io/part-of: kbo
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "kbo.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "kbo.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/* repository@digest when a digest is set, else repository:tag. */}}
{{- define "kbo.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
{{- end -}}

{{/* Names of the ServiceAccounts of the agents that talk to the API server. */}}
{{- define "kbo.manifestsServiceAccountName" -}}
{{- printf "%s-agent-manifests" (include "kbo.fullname" . | trunc 46 | trimSuffix "-") -}}
{{- end -}}
{{- define "kbo.restoreServiceAccountName" -}}
{{- printf "%s-agent-restore" (include "kbo.fullname" . | trunc 48 | trimSuffix "-") -}}
{{- end -}}

{{/* Fails rendering on value combinations the schema cannot express. */}}
{{- define "kbo.validate" -}}
{{- if and .Values.prometheusRule.enabled (not .Values.metrics.enabled) -}}
{{- fail "prometheusRule.enabled needs metrics.enabled=true (the alerts use kbo's metrics)" -}}
{{- end -}}
{{- if and .Values.serviceMonitor.enabled (not .Values.metrics.enabled) -}}
{{- fail "serviceMonitor.enabled needs metrics.enabled=true (the ServiceMonitor scrapes the metrics Service)" -}}
{{- end -}}
{{- end -}}
