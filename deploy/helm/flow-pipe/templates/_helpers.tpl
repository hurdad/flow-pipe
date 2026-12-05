{{- define "flowpipe.name" -}}flow-pipe{{- end }}

{{- define "flowpipe.namespace" -}}
{{- if .Values.namespace.create -}}
{{ .Values.namespace.name }}
{{- else -}}
{{ .Release.Namespace }}
{{- end }}
{{- end }}

{{/*
Namespace the controller creates flow workloads in. Defaults to the
control-plane namespace (the pre-runtime.namespace behaviour).
*/}}
{{- define "flowpipe.runtimeNamespace" -}}
{{- default (include "flowpipe.namespace" .) .Values.runtime.namespace -}}
{{- end }}

{{- define "flowpipe.runtimeNamespaceSeparate" -}}
{{- if ne (include "flowpipe.runtimeNamespace" .) (include "flowpipe.namespace" .) -}}true{{- end -}}
{{- end }}

{{- define "flowpipe.etcdHeadlessName" -}}flow-pipe-etcd-headless{{- end }}

{{- define "flowpipe.etcdInitialCluster" -}}
{{- $replicas := int .Values.etcd.replicas -}}
{{- $headless := include "flowpipe.etcdHeadlessName" . -}}
{{- $items := list -}}
{{- range $i, $_ := until $replicas -}}
{{- $items = append $items (printf "flow-pipe-etcd-%d=http://flow-pipe-etcd-%d.%s:2380" $i $i $headless) -}}
{{- end -}}
{{- join "," $items -}}
{{- end }}

{{/*
Image reference for a component.
  include "flowpipe.image" (dict "image" .Values.controller.image "root" $)
image is either a map {repository, tag, digest} (tag defaults to
.Chart.AppVersion) or, for backward compatibility, a full "repo:tag" string.
*/}}
{{- define "flowpipe.image" -}}
{{- $img := .image -}}
{{- if kindIs "string" $img -}}
{{- $img -}}
{{- else -}}
{{- $ref := printf "%s:%s" $img.repository (toString (default .root.Chart.AppVersion $img.tag)) -}}
{{- if $img.digest -}}
{{- $ref = printf "%s@%s" $ref $img.digest -}}
{{- end -}}
{{- $ref -}}
{{- end -}}
{{- end }}

{{/*
Pull policy for a component image. An explicit pullPolicy (or the legacy
imagePullPolicy key) wins; otherwise mutable branch tags (main, master,
develop, latest) get Always so a restart picks up the new build, and
everything else (release tags, digests, e2e tags) gets IfNotPresent.
  include "flowpipe.imagePullPolicy" (dict "image" .Values.controller.image "legacy" .Values.controller.imagePullPolicy "root" $)
*/}}
{{- define "flowpipe.imagePullPolicy" -}}
{{- $img := .image -}}
{{- $explicit := .legacy -}}
{{- $tag := "" -}}
{{- $digest := "" -}}
{{- if kindIs "string" $img -}}
{{- if contains "@" $img -}}
{{- $digest = "set" -}}
{{- else if regexMatch ":[^/:]+$" $img -}}
{{- $tag = regexFind "[^:]+$" $img -}}
{{- else -}}
{{- $tag = "latest" -}}
{{- end -}}
{{- else -}}
{{- if $img.pullPolicy -}}
{{- $explicit = $img.pullPolicy -}}
{{- end -}}
{{- $tag = toString (default .root.Chart.AppVersion $img.tag) -}}
{{- $digest = $img.digest | default "" -}}
{{- end -}}
{{- if $explicit -}}
{{- $explicit -}}
{{- else if and (not $digest) (has $tag (list "main" "master" "develop" "latest")) -}}
Always
{{- else -}}
IfNotPresent
{{- end -}}
{{- end }}

{{- define "flowpipe.apiServiceAccountName" -}}
{{- if .Values.api.serviceAccount.create -}}
{{- default "flow-pipe-api" .Values.api.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.api.serviceAccount.name -}}
{{- end -}}
{{- end }}

{{/*
Name of the Secret holding the API key: an operator-created existingSecret
wins over secretName (which the chart creates when createSecret is true).
*/}}
{{- define "flowpipe.apiAuthSecretName" -}}
{{- default .Values.api.auth.secretName .Values.api.auth.existingSecret -}}
{{- end }}
