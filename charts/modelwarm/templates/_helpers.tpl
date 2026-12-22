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

{{/* Whether image warming is on, "true" or "false". Image volumes are on by default from Kubernetes 1.35. */}}
{{- define "modelwarm.imageWarm" -}}
{{- if and .Values.imageWarm.enabled (semverCompare "<1.35-0" .Capabilities.KubeVersion.Version) -}}
{{- fail (printf "imageWarm.enabled needs Kubernetes 1.35 or later, where image volumes are on by default; this cluster runs %s. helm template without a cluster assumes its own version: pass --kube-version with the cluster's" .Capabilities.KubeVersion.Version) -}}
{{- end -}}
{{- .Values.imageWarm.enabled -}}
{{- end -}}

{{/* The agent's disk floor, which must be below placement's reserve, or 0. */}}
{{- define "modelwarm.diskFloorPercent" -}}
{{- $floor := int .Values.agent.diskFloorPercent -}}
{{- $reserve := int .Values.placement.diskReservePercent -}}
{{- if and (gt $floor 0) (ge $floor $reserve) -}}
{{- fail (printf "agent.diskFloorPercent is %d, and must be 0 or below placement.diskReservePercent, %d: the agent would refuse revisions that placement adds" $floor $reserve) -}}
{{- end -}}
{{- $floor -}}
{{- end -}}
