{{- define "modelwarm.image" -}}
{{ .root.Values.image.registry }}/{{ .name }}:{{ .root.Values.image.tag | default .root.Chart.AppVersion }}
{{- end -}}

{{- define "modelwarm.labels" -}}
app.kubernetes.io/part-of: modelwarm
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end -}}

{{- define "modelwarm.probes" -}}
livenessProbe:
  httpGet: {path: /healthz, port: health}
readinessProbe:
  httpGet: {path: /readyz, port: health}
{{- end -}}

{{- define "modelwarm.csiDriver" -}}
modelwarm.io
{{- end -}}

{{/* The namespace of the agent's reader pods and of the token copies nodes read. */}}
{{- define "modelwarm.nodeNamespace" -}}
{{- $ns := .Values.nodeNamespace | default (printf "%s-node" .Release.Namespace) -}}
{{- if eq $ns .Release.Namespace -}}
{{- fail "nodeNamespace must differ from the release namespace: the agent may create pods there, and a pod may run as any service account of its namespace" -}}
{{- end -}}
{{- $ns -}}
{{- end -}}
