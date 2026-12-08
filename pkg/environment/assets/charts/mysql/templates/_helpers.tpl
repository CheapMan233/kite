{{- define "mysql.fullname" -}}
{{- .Values.fullnameOverride | default "mysql-mysql" -}}
{{- end -}}

{{- define "mysql.namespace" -}}
{{- .Values.namespace | default .Release.Namespace -}}
{{- end -}}

{{- define "mysql.labels" -}}
app: {{ include "mysql.fullname" . }}
app.kubernetes.io/name: mysql
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}
