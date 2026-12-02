{{- define "rock-solid.monitoringLabels" -}}
{{- toYaml .Values.monitoring.labels }}
{{- end }}
{{- define "rock-solid.image" -}}
"{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}"
{{- end }}
{{- define "rock-solid.incluster" -}}
{{- if not (has .Values.mode (list "external" "incluster")) }}{{ fail "mode is external or incluster" }}{{ end }}
{{- if eq .Values.mode "incluster" }}
{{- if not (has (len .Values.voters) (list 1 3)) }}{{ fail "incluster runs 1 or 3 voters" }}{{ end }}
{{- if not .Values.storage.nodes }}{{ fail "incluster needs storage.nodes" }}{{ end }}
{{- $names := list }}
{{- range .Values.voters }}
{{- $names = append $names (required "each voter needs name, its Kubernetes node" .name) }}
{{- $_ := required "each voter needs node, its node ID" .node }}
{{- $_ = required "each voter needs address, host:port" .address }}
{{- end }}
{{- if ne (len $names) (len (uniq $names)) }}{{ fail "two voters name one Kubernetes node" }}{{ end }}
{{- true }}
{{- end }}
{{- end }}
{{- define "rock-solid.host" -}}
{{- regexReplaceAll ":[0-9]+$" . "" }}
{{- end }}
{{- define "rock-solid.ctl" -}}
{{- if include "rock-solid.incluster" . }}
{{- $a := list }}{{ range .Values.voters }}{{ $a = append $a (printf "%v=%s" .node .address) }}{{ end }}{{ join "," $a }}
{{- else }}{{ required "cluster.ctl names the control-plane voters" .Values.cluster.ctl }}{{ end }}
{{- end }}
{{- define "rock-solid.peers" -}}
{{- if include "rock-solid.incluster" . }}
{{- $a := list }}{{ range .Values.storage.nodes }}{{ $a = append $a (printf "%v=%s" .node .listen) }}{{ end }}{{ join "," $a }}
{{- else }}{{ required "cluster.peers names the storage nodes" .Values.cluster.peers }}{{ end }}
{{- end }}
{{- define "rock-solid.admin" -}}
{{- if include "rock-solid.incluster" . }}
{{- $a := list }}{{ range .Values.voters }}{{ $a = append $a (printf "%s:%v" (include "rock-solid.host" .address) $.Values.voterAdminPort) }}{{ end }}{{ join "," $a }}
{{- else }}{{ required "cluster.admin names the control-plane voters' admin ports" .Values.cluster.admin }}{{ end }}
{{- end }}
{{- define "rock-solid.exporterNodes" -}}
{{- if include "rock-solid.incluster" . }}
{{- $a := list (include "rock-solid.admin" .) }}{{ range .Values.storage.nodes }}{{ $a = append $a (printf "%s:%v" (include "rock-solid.host" .listen) $.Values.exporter.adminPort) }}{{ end }}{{ join "," $a }}
{{- else }}{{ .Values.exporter.nodes }}{{ end }}
{{- end }}
{{- define "rock-solid.cluster" -}}
- -ctl={{ include "rock-solid.ctl" . }}
- -peers={{ include "rock-solid.peers" . }}
- -group={{ .Values.cluster.group }}
{{- end }}
