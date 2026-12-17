{{/*
Webhook server enablement resolver.

Single source of truth for whether the admission webhook server (née Insights
Controller) and its supporting resources should be rendered.

Precedence:
  1. Legacy insightsController.enabled, when explicitly set (a bool), wins.
     (Its default is null, so an explicit true/false is distinguishable.)
  2. Otherwise components.webhookServer.enabled (true | false | "auto").
     "auto" and unset enable the webhook only when KubeState is disabled.

Returns "true" (truthy) when enabled, or "" (empty/falsy) when disabled —
the standard truthy-string / empty-string idiom used by the chart's other
boolean-resolving helpers.

Usage: {{ if eq (include "cloudzero-agent.webhookServer.enabled" .) "true" }}...{{ end }}
*/}}
{{- define "cloudzero-agent.webhookServer.enabled" -}}
{{- $ic := .Values.insightsController.enabled -}}
{{- if not (kindIs "invalid" $ic) -}}
  {{- /* Legacy precedence: explicitly set insightsController.enabled wins. */ -}}
  {{- if $ic -}}{{- true -}}{{- end -}}
{{- else -}}
  {{- $w := .Values.components.webhookServer.enabled -}}
  {{- if or (kindIs "invalid" $w) (eq (toString $w) "auto") -}}
    {{- if not .Values.components.agent.kubeState.enabled -}}{{- true -}}{{- end -}}
  {{- else if eq (toString $w) "true" -}}
    {{- true -}}
  {{- end -}}
{{- end -}}
{{- end -}}
