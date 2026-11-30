{{/*
Expand the name of the chart.
*/}}
{{- define "faber.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "faber.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "faber.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "faber.labels" -}}
helm.sh/chart: {{ include "faber.chart" . }}
{{ include "faber.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/part-of: faber
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "faber.selectorLabels" -}}
app.kubernetes.io/name: {{ include "faber.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
ServiceAccount name.
*/}}
{{- define "faber.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "faber.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
PVC claim name when store.driver is sqlite.
*/}}
{{- define "faber.pvcName" -}}
{{- if .Values.persistence.existingClaim }}
{{- .Values.persistence.existingClaim }}
{{- else }}
{{- printf "%s-data" (include "faber.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Effective leader election boolean: defaults to true for postgres, false for sqlite.
*/}}
{{- define "faber.leaderElectionEnabled" -}}
{{- if kindIs "bool" .Values.leaderElection.enabled }}
{{- .Values.leaderElection.enabled }}
{{- else if eq .Values.store.driver "postgres" }}
{{- true }}
{{- else }}
{{- false }}
{{- end }}
{{- end }}

{{/*
SQLite data directory derived from store.sqlite.path.
*/}}
{{- define "faber.sqliteDir" -}}
{{- dir .Values.store.sqlite.path }}
{{- end }}

{{/*
Grafana dashboard ConfigMap name.
*/}}
{{- define "faber.dashboardConfigMapName" -}}
{{- if .Values.grafanaDashboard.configMapName }}
{{- .Values.grafanaDashboard.configMapName }}
{{- else }}
{{- printf "%s-dashboard" (include "faber.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/*
Dedicated ingest-only webhook Service name (used when webhook.separatePort is true).
*/}}
{{- define "faber.webhookServiceName" -}}
{{- printf "%s-webhooks" (include "faber.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Shared RBAC rules for Faber CRDs and narrow read-only workload inspection.
Rendered in ClusterRole by default, or folded into the namespace-scoped Role when rbac.namespaced is true.
*/}}
{{- define "faber.rbacWorkloadRules" -}}
- apiGroups:
    - faberops.dev
  resources:
    - gitopsrepositories
    - maintenancepolicies
    - remediationruns
  verbs:
    - get
    - list
    - watch
    - create
    - update
    - patch
    - delete
- apiGroups:
    - faberops.dev
  resources:
    - actionprofiles
    - modelprofiles
    - notificationprofiles
    - policytemplates
    - targetclusters
    - toolprofiles
  verbs:
    - get
    - list
    - watch
- apiGroups:
    - faberops.dev
  resources:
    - actionprofiles/status
    - gitopsrepositories/status
    - maintenancepolicies/status
    - modelprofiles/status
    - notificationprofiles/status
    - policytemplates/status
    - remediationruns/status
    - targetclusters/status
    - toolprofiles/status
  verbs:
    - get
    - update
    - patch
- apiGroups:
    - faberops.dev
  resources:
    - gitopsrepositories/finalizers
    - maintenancepolicies/finalizers
    - remediationruns/finalizers
  verbs:
    - update
# Narrow read-only inspection and K8s watch triggers (never secrets or configmaps)
- apiGroups:
    - ""
  resources:
    - pods
    - pods/log
    - events
  verbs:
    - get
    - list
    - watch
- apiGroups:
    - helm.toolkit.fluxcd.io
  resources:
    - helmreleases
  verbs:
    - get
    - list
    - watch
- apiGroups:
    - kustomize.toolkit.fluxcd.io
  resources:
    - kustomizations
  verbs:
    - get
    - list
    - watch
{{- if .Values.rbac.argocdReadOnly }}
- apiGroups:
    - argoproj.io
  resources:
    - applications
    - applicationsets
  verbs:
    - get
    - list
    - watch
{{- end }}
{{- end }}
