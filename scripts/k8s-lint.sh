#!/usr/bin/env bash
# Validate the example manifests and each chart variant against the schemas in
# deploy/k8s-schemas. Run by `make k8s-lint` and by CI.
#
# pipefail matters: kubeconform accepts empty input, so a failed `helm template`
# would otherwise report success.
set -euo pipefail
cd "$(dirname "$0")/.."

lint() {
	kubeconform -strict -summary \
		-schema-location 'deploy/k8s-schemas/{{ .ResourceKind }}{{ .KindSuffix }}.json' "$@"
}
chart() { helm template blogflow deploy/helm/blogflow/ "$@" | lint; }

lint -ignore-filename-pattern kustomization.yaml examples/k8s/
chart
chart --set sync.strategy=webhook --set sync.webhook.secret=ci-placeholder
chart --set sync.strategy=sidecar --set sync.sidecar.repo=https://github.com/example/content.git
chart --set service.opsPort=9090
chart --set ingress.enabled=true --set pdb.enabled=true
chart --set persistence.content.enabled=true --set persistence.content.existingClaim=content \
	--set persistence.theme.enabled=true --set persistence.theme.existingClaim=theme
