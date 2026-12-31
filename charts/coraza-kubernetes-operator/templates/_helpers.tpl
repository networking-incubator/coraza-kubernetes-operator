{{/*
Chart name, truncated to 63 chars.
*/}}
{{- define "coraza-operator.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Fully qualified app name, truncated to 63 chars.
*/}}
{{- define "coraza-operator.fullname" -}}
{{- if eq .Release.Name .Chart.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" }}
{{- end -}}
{{- end }}

{{/*
Common labels.
*/}}
{{- define "coraza-operator.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "coraza-operator.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels.
*/}}
{{- define "coraza-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "coraza-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
control-plane: coraza-controller-manager
{{- end }}

{{/*
Service account name.
*/}}
{{- define "coraza-operator.serviceAccountName" -}}
{{- include "coraza-operator.fullname" . }}
{{- end }}

{{/*
Renders "true" when a boolean value is true, and fails the render for anything
that is not a boolean. Go templates treat every non-empty string as true, so a
quoted "false" (--set-string, or a string in a values file) would otherwise
switch the feature on. Call with (list "<value name>" <value>).
*/}}
{{- define "coraza-operator.bool" -}}
{{- $name := index . 0 -}}
{{- $value := index . 1 -}}
{{- if not (kindIs "bool" $value) -}}
{{- fail (printf "%s must be true or false, got %q" $name (toString $value)) -}}
{{- end -}}
{{- if $value }}true{{ end -}}
{{- end }}

{{/*
Renders "true" when the operator mints its own xDS serving certificate in
memory at startup. This is the only mode that needs nothing from the cluster
and nothing from Helm, so it is what an OLM bundle uses. It wins over
serviceCA and generate, and is incompatible with existingSecret: a Secret
supplied on purpose would then simply be ignored.
*/}}
{{- define "coraza-operator.tlsSelfSigned" -}}
{{- $enabled := (.Values.tls.selfSigned | default dict).enabled -}}
{{- if kindIs "invalid" $enabled -}}
{{- else if include "coraza-operator.bool" (list "tls.selfSigned.enabled" $enabled) -}}
{{- if .Values.tls.existingSecret -}}
{{- fail "tls.selfSigned.enabled and tls.existingSecret are mutually exclusive: the operator would ignore the Secret you supplied" -}}
{{- end -}}
true
{{- end -}}
{{- end }}

{{/*
Replica count for the operator Deployment.

Self-signed mode pins it to 1 whatever `replicas` says. Each replica mints its
own CA, but only one bundle reaches the EnvoyFilters and Gateways are load
balanced across the pods through the operator Service, so a second replica
serves a chain the published CA cannot verify and ECDS TLS fails for whichever
share of the traffic lands on it.
*/}}
{{- define "coraza-operator.replicas" -}}
{{- if include "coraza-operator.tlsSelfSigned" . -}}1{{- else -}}{{ .Values.replicas }}{{- end -}}
{{- end }}

{{/*
Renders "true" when the OpenShift service CA issues the xDS serving
certificate. tls.serviceCA.enabled left null follows openshift.enabled, unless
tls.existingSecret names a Secret supplied some other way; an explicit true or
false always wins. Self-signed mode takes precedence over all of it.
*/}}
{{- define "coraza-operator.serviceCA" -}}
{{- if include "coraza-operator.tlsSelfSigned" . -}}
{{- else -}}
{{- $enabled := (.Values.tls.serviceCA | default dict).enabled -}}
{{- if kindIs "invalid" $enabled -}}
{{- if and (include "coraza-operator.openshift" .) (not .Values.tls.existingSecret) }}true{{ end -}}
{{- else -}}
{{- include "coraza-operator.bool" (list "tls.serviceCA.enabled" $enabled) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Renders "true" when openshift.enabled is true.
*/}}
{{- define "coraza-operator.openshift" -}}
{{- include "coraza-operator.bool" (list "openshift.enabled" .Values.openshift.enabled) -}}
{{- end }}

{{/*
Renders "true" when the chart generates a self-signed serving certificate.
*/}}
{{- define "coraza-operator.tlsGenerate" -}}
{{- if and (include "coraza-operator.bool" (list "tls.generate" .Values.tls.generate)) (not .Values.tls.existingSecret) (not (include "coraza-operator.serviceCA" .)) (not (include "coraza-operator.tlsSelfSigned" .)) }}true{{ end -}}
{{- end }}

{{/*
Name of the Secret holding the xDS serving certificate. The service CA gets a
name of its own: its signer refuses to take over a Secret it did not create,
so reusing the name of one minted by tls.generate would leave it stuck.
*/}}
{{- define "coraza-operator.servingCertSecretName" -}}
{{- if include "coraza-operator.serviceCA" . -}}
{{- printf "%s-service-ca-cert" (include "coraza-operator.fullname" .) }}
{{- else -}}
{{- .Values.tls.existingSecret | default (printf "%s-serving-cert" (include "coraza-operator.fullname" .)) }}
{{- end -}}
{{- end }}

{{/*
Name of the ConfigMap the OpenShift service CA injects its bundle into.
*/}}
{{- define "coraza-operator.serviceCABundleName" -}}
{{- printf "%s-service-ca" (include "coraza-operator.fullname" .) }}
{{- end }}

{{/*
Manager service FQDN (used in Istio resources and envoy cluster name).
*/}}
{{- define "coraza-operator.serviceFQDN" -}}
{{- printf "%s.%s.svc.cluster.local" (include "coraza-operator.fullname" .) .Release.Namespace }}
{{- end }}

{{/*
Renders "true" when the value is an integer: an int from --set, or a whole
number from a values file.
*/}}
{{- define "coraza-operator.isInt" -}}
{{- if or (kindIs "int64" .) (kindIs "int" .) (and (kindIs "float64" .) (eq . (float64 (int64 .)))) }}true{{ end }}
{{- end }}

{{/*
Name of the ServiceAccount used to scrape the metrics endpoint. Created when
the ServiceMonitor is enabled; its token (from a Secret) is presented by
Prometheus via spec.endpoints[].authorization.credentials.
*/}}
{{- define "coraza-operator.metricsScrapeSAName" -}}
{{- printf "%s-metrics-reader" (include "coraza-operator.fullname" .) }}
{{- end }}

{{/*
Name of the Secret holding the bearer token for metrics scraping. When
metrics.serviceMonitor.tokenSecretName is set, that Secret is used as-is
(externally managed); otherwise the chart creates an empty one that the
cluster's token controller populates.
*/}}
{{- define "coraza-operator.metricsTokenSecretName" -}}
{{- .Values.metrics.serviceMonitor.tokenSecretName | default (printf "%s-metrics-reader-token" (include "coraza-operator.fullname" .)) }}
{{- end }}
