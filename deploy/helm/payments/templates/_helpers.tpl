{{/* Common labels for every object in the chart. */}}
{{- define "payments.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/* Image reference for a service. Context: dict "root" "name" */}}
{{- define "payments.image" -}}
{{- printf "%s/%s:%s" .root.Values.image.prefix .name .root.Values.image.tag -}}
{{- end -}}

{{/* A deployment for one service. Context: dict "root" "name" "port"
     "metricsPort" "env", and optionally "internalPort" (a second API listener),
     "signingKey" (the one file of payments-signing this service may read),
     "envFromSecrets", "volumes" and "volumeMounts". */}}
{{- define "payments.deployment" -}}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .name }}
  labels:
    app.kubernetes.io/component: {{ .name }}
    {{- include "payments.labels" .root | nindent 4 }}
spec:
  replicas: {{ .root.Values.replicas }}
  selector:
    matchLabels:
      app.kubernetes.io/name: {{ .root.Chart.Name }}
      app.kubernetes.io/instance: {{ .root.Release.Name }}
      app.kubernetes.io/component: {{ .name }}
  template:
    metadata:
      labels:
        app.kubernetes.io/name: {{ .root.Chart.Name }}
        app.kubernetes.io/instance: {{ .root.Release.Name }}
        app.kubernetes.io/component: {{ .name }}
      annotations:
        {{- if .root.Values.metrics.enabled }}
        prometheus.io/scrape: "true"
        prometheus.io/port: {{ .metricsPort | quote }}
        {{- end }}
    spec:
      {{- with .root.Values.nodeSelector }}
      nodeSelector: {{ toYaml . | nindent 8 }}
      {{- end }}
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        fsGroup: 65532
      # Longer than the 30 seconds a transfer may take to hear from the switch.
      terminationGracePeriodSeconds: 45
      containers:
        - name: {{ .name }}
          image: {{ include "payments.image" (dict "root" .root "name" .name) }}
          imagePullPolicy: {{ .root.Values.image.pullPolicy }}
          ports:
            - { name: http, containerPort: {{ .port }} }
            {{- with .internalPort }}
            - { name: internal, containerPort: {{ . }} }
            {{- end }}
            - { name: metrics, containerPort: {{ .metricsPort }} }
          env:
            {{- range $k, $v := .env }}
            - name: {{ $k }}
              value: {{ $v | quote }}
            {{- end }}
          {{- with .envFromSecrets }}
          envFrom:
            {{- range . }}
            - secretRef:
                name: {{ . }}
            {{- end }}
          {{- end }}
          readinessProbe:
            httpGet: { path: /readyz, port: http }
            initialDelaySeconds: {{ .root.Values.probe.initialDelaySeconds }}
            periodSeconds: {{ .root.Values.probe.periodSeconds }}
          livenessProbe:
            httpGet: { path: /healthz, port: http }
            initialDelaySeconds: {{ .root.Values.probe.initialDelaySeconds }}
            periodSeconds: {{ .root.Values.probe.periodSeconds }}
          resources: {{- toYaml .root.Values.resources | nindent 12 }}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: { drop: ["ALL"] }
          volumeMounts:
            {{- if .signingKey }}
            - { name: signing, mountPath: /etc/echo/signing, readOnly: true }
            {{- end }}
            {{- with .volumeMounts }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
      volumes:
        {{- with .signingKey }}
        - name: signing
          secret:
            secretName: payments-signing
            items: [{ key: {{ . }}, path: {{ . }} }]
        {{- end }}
        {{- with .volumes }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
---
apiVersion: v1
kind: Service
metadata:
  name: {{ .name }}
  labels:
    app.kubernetes.io/component: {{ .name }}
    {{- include "payments.labels" .root | nindent 4 }}
spec:
  selector:
    app.kubernetes.io/name: {{ .root.Chart.Name }}
    app.kubernetes.io/instance: {{ .root.Release.Name }}
    app.kubernetes.io/component: {{ .name }}
  ports:
    - { name: http, port: {{ .port }}, targetPort: http }
    {{- with .internalPort }}
    - { name: internal, port: {{ . }}, targetPort: internal }
    {{- end }}
    - { name: metrics, port: {{ .metricsPort }}, targetPort: metrics }
{{- end -}}
