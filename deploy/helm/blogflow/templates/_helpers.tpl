{{/*
Expand the name of the chart.
*/}}
{{- define "blogflow.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "blogflow.fullname" -}}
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
{{- define "blogflow.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "blogflow.labels" -}}
helm.sh/chart: {{ include "blogflow.chart" . }}
{{ include "blogflow.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "blogflow.selectorLabels" -}}
app.kubernetes.io/name: {{ include "blogflow.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Container image reference.
*/}}
{{- define "blogflow.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- printf "%s:%s" .Values.image.repository $tag }}
{{- end }}

{{/*
Webhook secret name — use existing or generated.
*/}}
{{- define "blogflow.webhookSecretName" -}}
{{- if .Values.sync.webhook.existingSecret }}
{{- .Values.sync.webhook.existingSecret }}
{{- else }}
{{- include "blogflow.fullname" . }}-webhook
{{- end }}
{{- end }}

{{/*
Validate sync configuration at render time.
*/}}
{{- define "blogflow.validateSync" -}}
{{- if and (eq .Values.sync.strategy "webhook") (not .Values.sync.webhook.existingSecret) (not .Values.sync.webhook.secret) }}
  {{- fail "sync.strategy is 'webhook' but neither sync.webhook.secret nor sync.webhook.existingSecret is set" }}
{{- end }}
{{- if and (eq .Values.sync.strategy "sidecar") (not .Values.sync.sidecar.repo) }}
  {{- fail "sync.strategy is 'sidecar' but sync.sidecar.repo is not set" }}
{{- end }}
{{- end }}

{{/*
Effective ops/observability port: prefer service.opsPort, fall back to the
deprecated service.metricsPort alias. Returns 0 when neither is set.
*/}}
{{- define "blogflow.opsPort" -}}
{{- if and .Values.service.opsPort (gt (int .Values.service.opsPort) 0) -}}
{{- int .Values.service.opsPort -}}
{{- else if and .Values.service.metricsPort (gt (int .Values.service.metricsPort) 0) -}}
{{- int .Values.service.metricsPort -}}
{{- else -}}
0
{{- end -}}
{{- end -}}

{{/*
Non-empty when `env` already sets the ops port, under either name. A valueFrom
entry counts: the chart cannot read the value, so it trusts it.
*/}}
{{- define "blogflow.opsPortInEnv" -}}
{{- range .Values.env }}{{- if has .name (list "BLOGFLOW_SERVER_OPS_PORT" "BLOGFLOW_SERVER_METRICS_PORT") }}true{{- end }}{{- end }}
{{- end -}}

{{/*
GOMEMLIMIT for BlogFlow: 90 % of resources.limits.memory in whole bytes, because Go
cannot read Kubernetes quantities. Empty if there is no memory limit, if it is 0, or if
env already sets GOMEMLIMIT. Reads the forms that Kubernetes accepts, and refuses a
limit whose 90 % is below 1 byte or does not fit in Go's int64.
*/}}
{{- define "blogflow.goMemLimit" -}}
{{- $inEnv := false -}}
{{- range .Values.env -}}
{{- if eq (toString .name) "GOMEMLIMIT" -}}{{- $inEnv = true -}}{{- end -}}
{{- end -}}
{{- $limit := ((.Values.resources).limits).memory | default "" | toString | trim -}}
{{- if and $limit (not $inEnv) -}}
{{- $message := printf "resources.limits.memory is %q, which the chart cannot use. Write a number with Mi or Gi, for example 512Mi. MB is not a Kubernetes unit, and m means thousandths of a byte." $limit -}}
{{- if not (regexMatch `^\+?([0-9]+\.?[0-9]*|\.[0-9]+)([KMGTPE]i|[numkMGTPE]|[eE][+-]?[0-9]+)?$` $limit) -}}
{{- fail $message -}}
{{- end -}}
{{- if not (regexMatch `^\+?[0.]+([^0-9.].*)?$` $limit) -}}
{{- $units := dict "" 1 "n" 1e-9 "u" 1e-6 "m" 1e-3 "k" 1e3 "M" 1e6 "G" 1e9 "T" 1e12 "P" 1e15 "E" 1e18 "Ki" 1024 "Mi" 1048576 "Gi" 1073741824 "Ti" 1099511627776 "Pi" 1125899906842624 "Ei" 1152921504606846976 -}}
{{- $suffix := regexFind "[A-Za-z]+$" $limit -}}
{{- $bytes := mulf (trimSuffix $suffix $limit) (index $units $suffix) 0.9 -}}
{{- if or (lt $bytes 1.0) (ge $bytes 9223372036854775807.0) -}}
{{- fail $message -}}
{{- end -}}
{{- int64 $bytes -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Refuse ops port values that would stop BlogFlow, publish a dead port, or publish
an unauthenticated port to the internet.
*/}}
{{- define "blogflow.validateOpsPort" -}}
{{- $port := int (include "blogflow.opsPort" .) -}}
{{- if gt $port 0 -}}
{{- $key := ternary "service.opsPort" "service.metricsPort" (gt (int .Values.service.opsPort) 0) -}}
{{- if gt $port 65535 -}}
{{- fail (printf "%s is %d. It must be between 1 and 65535." $key $port) -}}
{{- end -}}
{{- if eq $port 8080 -}}
{{- fail (printf "%s must not be 8080, because BlogFlow serves the site on that port. Use another port, for example 9090." $key) -}}
{{- end -}}
{{- if eq $port (int .Values.service.port) -}}
{{- fail (printf "%s and service.port are both %d. They must differ." $key $port) -}}
{{- end -}}
{{- $type := .Values.service.type | default "ClusterIP" -}}
{{- if ne $type "ClusterIP" -}}
{{- fail (printf "%s cannot be used with service.type %s, because it would publish /metrics without authentication. Use service.type ClusterIP with an ingress for the site, or set service.opsPort and service.metricsPort to 0, set BLOGFLOW_SERVER_OPS_PORT in env, and scrape the pod directly or through your own ClusterIP Service." $key $type) -}}
{{- end -}}
{{- range .Values.env -}}
{{- if and (has .name (list "BLOGFLOW_SERVER_OPS_PORT" "BLOGFLOW_SERVER_METRICS_PORT")) (not .valueFrom) -}}
{{- $value := .value | default "" | toString -}}
{{- if ne $value (toString $port) -}}
{{- fail (printf "%s is %d, but env sets %s to %q. Use the same port in both, or remove the env entry." $key $port .name $value) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Refuse a persistent volume without a claim: the chart creates none. With the
sidecar strategy the content volume is always an emptyDir, so it is not checked.
*/}}
{{- define "blogflow.validatePersistence" -}}
{{- range $name := list "content" "theme" -}}
{{- if not (and (eq $name "content") (eq $.Values.sync.strategy "sidecar")) -}}
{{- $volume := index $.Values.persistence $name -}}
{{- if and $volume.enabled (not ($volume.existingClaim | default "" | toString | trim)) -}}
{{- fail (printf "persistence.%[1]s.enabled is true, but persistence.%[1]s.existingClaim is empty. The chart does not create a claim. Create a PersistentVolumeClaim in the namespace of this release and set persistence.%[1]s.existingClaim to its name, or set persistence.%[1]s.enabled to false. If you already created the claim %[2]s-%[1]s for this chart, set existingClaim to that name." $name (include "blogflow.fullname" $)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
