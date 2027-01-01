{{- define "tasch.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 40 | trimSuffix "-" -}}
{{- end -}}

{{/* Cut to 40 so that the longest suffix, and a StatefulSet's revision label, still fit in 63. */}}
{{- define "tasch.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 40 | trimSuffix "-" -}}
{{- else if contains (include "tasch.name" .) .Release.Name -}}
{{- .Release.Name | trunc 40 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "tasch.name" .) | trunc 40 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "tasch.selector" -}}
app.kubernetes.io/name: {{ include "tasch.name" .root }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "tasch.labels" -}}
{{ include "tasch.selector" . }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | replace "+" "_" }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
{{- end -}}

{{/* image takes (dict "root" $ "override" .Values.worker.image). */}}
{{- define "tasch.image" -}}
{{- $base := .root.Values.image -}}
{{- if and .override .override.repository -}}{{- $base = .override -}}{{- end -}}
{{- if $base.digest -}}
{{- printf "%s@%s" $base.repository $base.digest -}}
{{- else -}}
{{- printf "%s:%s" $base.repository (default .root.Chart.AppVersion $base.tag) -}}
{{- end -}}
{{- end -}}

{{- define "tasch.serverTLSSecret" -}}
{{- default (printf "%s-server-tls" (include "tasch.fullname" .)) .Values.tls.server.secretName -}}
{{- end -}}

{{- define "tasch.workerTLSSecret" -}}
{{- default (printf "%s-worker-tls" (include "tasch.fullname" .)) .Values.tls.worker.secretName -}}
{{- end -}}

{{/* The part of the security context that no setting changes. */}}
{{- define "tasch.lockedDown" -}}
privileged: false
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
{{- end -}}

{{- define "tasch.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 10001
runAsGroup: 10001
fsGroup: 10001
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/* "true" when the worker needs more than the default pod allows. */}}
{{- define "tasch.relaxed" -}}
{{- if or (ne .Values.worker.sandbox.mode "none") .Values.worker.jobLimits -}}true{{- end -}}
{{- end -}}
