{{- define "rock-solid.monitoringLabels" -}}
{{- toYaml .Values.monitoring.labels }}
{{- end }}
{{- define "rock-solid.image" -}}
"{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}"
{{- end }}
{{- define "rock-solid.cluster" -}}
- -ctl={{ required "cluster.ctl names the control-plane voters" .Values.cluster.ctl }}
- -peers={{ required "cluster.peers names the storage nodes" .Values.cluster.peers }}
- -group={{ .Values.cluster.group }}
{{- end }}
