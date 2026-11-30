{{- define "rock-solid.monitoringLabels" -}}
{{- toYaml (.Values.monitoring.labels | default (dict "release" .Release.Name)) }}
{{- end }}
