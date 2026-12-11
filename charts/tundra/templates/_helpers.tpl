{{- define "tundra.selector" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "tundra.labels" -}}
{{ include "tundra.selector" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- end }}

{{- define "tundra.clusterRole" -}}
{{ printf "%s-%s" .Release.Name (.Release.Namespace | sha256sum | trunc 8) }}
{{- end }}
