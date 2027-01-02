{{- define "rock-solid.monitoringLabels" -}}
{{- toYaml (merge dict .Values.monitoring.labels .Values.labels) }}
{{- end }}
{{- /* moreLabels is .Values.labels behind an object's own labels in its flow map, labels the whole entry of an object with none. */}}
{{- define "rock-solid.moreLabels" -}}
{{- range $k, $v := .Values.labels }}
{{- if or (has $k (list "app.kubernetes.io/name" "app.kubernetes.io/instance")) (hasPrefix "rock-solid.io/" $k) }}{{ fail (printf "labels: the chart sets %s itself" $k) }}{{ end }}
{{- printf ", %s: %s" (quote $k) (quote $v) }}
{{- end }}
{{- end }}
{{- define "rock-solid.labels" -}}
{{- with include "rock-solid.moreLabels" . }}
  labels: {{ printf "{%s}" (trimPrefix ", " .) }}
{{- end }}
{{- end }}
{{- /* annotations, dialer and resources put csi.controller's network and placement on a pod that dials the cluster. */}}
{{- define "rock-solid.annotations" -}}
{{- with .Values.csi.controller.annotations }}
annotations: {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}
{{- define "rock-solid.dialer" -}}
{{- with .Values.csi.controller }}
{{- if .hostNetwork }}
hostNetwork: true
dnsPolicy: ClusterFirstWithHostNet
{{- end }}
{{- with .nodeSelector }}
nodeSelector: {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .tolerations }}
tolerations: {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}
{{- end }}
{{- define "rock-solid.resources" -}}
{{- with .Values.csi.controller.resources }}
resources: {{- toYaml . | nindent 2 }}
{{- end }}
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
{{- /* peers is cluster.peers and each storage node it does not name, which a build that reports no address of its own needs (docs/tech-debts.md). */}}
{{- define "rock-solid.peers" -}}
{{- $own := .Values.cluster.peers }}{{ $a := compact (list $own) }}
{{- range .Values.storage.nodes }}{{ if not (contains (printf ",%v=" .node) (printf ",%s" $own)) }}{{ $a = append $a (printf "%v=%s" .node .listen) }}{{ end }}{{ end }}{{ join "," $a }}
{{- end }}
{{- define "rock-solid.cluster" -}}
- -ctl={{ include "rock-solid.ctl" . }}
{{- with include "rock-solid.peers" . }}
- -peers={{ . }}
{{- end }}
- -group={{ .Values.cluster.group }}
{{- end }}
