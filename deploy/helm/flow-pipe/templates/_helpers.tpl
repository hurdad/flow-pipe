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
{{- default (include "flowpipe.namespace" .) (dig "namespace" "" (.Values.runtime | default dict)) -}}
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
{{- $sa := .Values.api.serviceAccount | default dict -}}
{{- if dig "create" true $sa -}}
{{- default "flow-pipe-api" (dig "name" "" $sa) -}}
{{- else -}}
{{- default "default" (dig "name" "" $sa) -}}
{{- end -}}
{{- end }}

{{/*
Name of the Secret holding the API key: an operator-created existingSecret
wins over secretName (which the chart creates when createSecret is true).
*/}}
{{- define "flowpipe.apiAuthSecretName" -}}
{{- default .Values.api.auth.secretName .Values.api.auth.existingSecret -}}
{{- end }}

{{/*
Labels. Pod templates carry the legacy "app" label (the Deployment and
StatefulSet .spec.selector use it and are immutable) plus the
app.kubernetes.io/* selector labels, which Services, NetworkPolicies and
PDBs select on. The controller refuses app.kubernetes.io/* labels from flow
specs, so runtime pods cannot impersonate a control-plane component.
  include "flowpipe.selectorLabels" (dict "root" $ "component" "api")
*/}}
{{- define "flowpipe.selectorLabels" -}}
app.kubernetes.io/name: {{ include "flowpipe.name" .root }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- define "flowpipe.labels" -}}
{{ include "flowpipe.selectorLabels" . }}
app.kubernetes.io/part-of: flow-pipe
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | replace "+" "_" }}
{{- end }}

{{/*
Pod-level and container-level securityContext with the chart's hardened
defaults when the value is missing (helm upgrade --reuse-values from a
release whose stored values predate these keys).
*/}}
{{- define "flowpipe.podSecurityContext" -}}
{{- if . -}}
{{- toYaml . -}}
{{- else -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
fsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end -}}
{{- end }}

{{- define "flowpipe.securityContext" -}}
{{- if . -}}
{{- toYaml . -}}
{{- else -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: ["ALL"]
{{- end -}}
{{- end }}

{{/*
Probe timing fields from a values map (missing map = Kubernetes defaults).
*/}}
{{- define "flowpipe.probeTiming" -}}
{{- $p := . | default dict -}}
{{- $out := dict -}}
{{- range $k := list "initialDelaySeconds" "periodSeconds" "timeoutSeconds" "successThreshold" "failureThreshold" }}
{{- if hasKey $p $k }}
{{- $_ := set $out $k (int (index $p $k)) }}
{{- end }}
{{- end }}
{{- if $out }}
{{- toYaml $out }}
{{- end }}
{{- end }}
