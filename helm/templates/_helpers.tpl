{{/*namespace*/}}
{{- define "nm.namespaceOverride" -}}
  {{- if .Values.namespaceOverride -}}
    {{- .Values.namespaceOverride -}}
  {{- else -}}
    {{- .Release.Namespace -}}
  {{- end -}}
{{- end -}}


{{- define "global.imageRegistry" -}}
{{- $registry := default .Values.global.imageRegistry .Values.imageRegistryOverride }}
  {{- if $registry -}}
    {{- printf "%s/" $registry -}}
  {{- end -}}
{{- end -}}


{{- define "common.notificationmanager.nodeSelectors" -}}
{{- $selector := default .Values.global.nodeSelector .Values.notificationmanager.nodeSelector }}
{{- toYaml $selector | nindent 4 }}
{{- end -}}

{{- define "common.operator.nodeSelectors" -}}
{{- $selector := default .Values.global.nodeSelector .Values.operator.nodeSelector }}
{{- toYaml $selector | nindent 8 }}
{{- end -}}

{{/* An empty result selects native Kubernetes routing without a tenant sidecar. */}}
{{- define "nm.tenantSidecar" -}}
{{- $nexus := default dict .Values.nexus -}}
{{- if and .Values.kubesphere.enabled $nexus.enabled -}}
  {{- fail "kubesphere.enabled and nexus.enabled cannot both be true" -}}
{{- else if $nexus.enabled -}}
  nexus
{{- else if .Values.kubesphere.enabled -}}
  kubesphere
{{- end -}}
{{- end -}}

{{- define "nm.tenantSidecarRBAC" -}}
{{- $type := include "nm.tenantSidecar" . -}}
{{- if or (eq $type "nexus") (and (eq $type "kubesphere") (has .Values.kubesphere.version (list "v3.1.0" "v3.2.0"))) -}}
  {{- $type -}}
{{- end -}}
{{- end -}}
