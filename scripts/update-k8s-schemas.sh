#!/usr/bin/env bash
# Refresh deploy/k8s-schemas. To update, change commit or version and run it.
# Without a change here, a run must leave `git diff` empty.
set -euo pipefail
# A branch name would move the schemas without a review, so only a commit id is
# accepted.
commit=d1c4696e4196b30341bd6831f1eaead0585ce936
version=v1.34.12-standalone-strict
[[ "$commit" =~ ^[0-9a-f]{40}$ ]] || { echo "commit is not a 40-character id" >&2; exit 1; }
base="https://raw.githubusercontent.com/yannh/kubernetes-json-schema/$commit/$version"
cd "$(dirname "$0")/../deploy/k8s-schemas"
# One file per kind in examples/k8s and the chart; k8s-lint fails on a missing one.
for kind in configmap-v1 deployment-apps-v1 ingress-networking-v1 namespace-v1 \
	pod-v1 poddisruptionbudget-policy-v1 secret-v1 service-v1; do
	curl -fsSL --retry 3 --retry-all-errors -o "$kind.json" "$base/$kind.json"
done
# The upstream licence notice is at the repository root, not in the version directory.
curl -fsSL --retry 3 --retry-all-errors -o LICENSE \
	"https://raw.githubusercontent.com/yannh/kubernetes-json-schema/$commit/LICENSE"
