{{/*
Create the container images
*/}}
{{- define "unikorn.defaultTag" -}}
v{{ .Chart.Version }}
{{- end }}

{{- define "unikorn.computeInstanceControllerImage" -}}
{{- .Values.instanceController.image | default (printf "%s/unikorn-compute-instance-controller:%s" (include "unikorn.defaultRepositoryPath" .) (.Values.tag | default (include "unikorn.defaultTag" .))) }}
{{- end }}

{{- define "unikorn.networkConsumerImage" -}}
{{- .Values.networkConsumer.image | default (printf "%s/unikorn-compute-network-consumer:%s" (include "unikorn.defaultRepositoryPath" .) (.Values.tag | default (include "unikorn.defaultTag" .))) }}
{{- end }}

{{- define "unikorn.computeServerImage" -}}
{{- .Values.server.image | default (printf "%s/unikorn-compute-server:%s" (include "unikorn.defaultRepositoryPath" .) (.Values.tag | default (include "unikorn.defaultTag" .))) }}
{{- end }}

{{- define "unikorn.computeMonitorImage" -}}
{{- .Values.monitor.image | default (printf "%s/unikorn-compute-monitor:%s" (include "unikorn.defaultRepositoryPath" .) (.Values.tag | default (include "unikorn.defaultTag" .))) }}
{{- end }}

{{/*
Spread a Deployment's replicas across nodes when capacity permits.
Takes the pod's app label.
*/}}
{{- define "unikorn.topologySpread" -}}
topologySpreadConstraints:
- maxSkew: 1
  topologyKey: kubernetes.io/hostname
  whenUnsatisfiable: ScheduleAnyway
  labelSelector:
    matchLabels:
      app: {{ . }}
{{- end }}

{{/*
Let voluntary disruptions, such as node drains, take one pod at a time.
Takes a list of the root context, the PDB's name and the pod's app label.
*/}}
{{- define "unikorn.podDisruptionBudget" -}}
{{- $root := index . 0 }}
{{- $name := index . 1 }}
{{- $app := index . 2 }}
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: {{ $name }}
  labels:
    {{- include "unikorn.labels" $root | nindent 4 }}
spec:
  maxUnavailable: 1
  selector:
    matchLabels:
      app: {{ $app }}
{{- end }}
