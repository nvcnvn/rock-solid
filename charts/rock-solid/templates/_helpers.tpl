{{- define "rock-solid.monitoringLabels" -}}
{{- toYaml .Values.monitoring.labels }}
{{- end }}
