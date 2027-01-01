#!/usr/bin/env bash
# Checks the chart without a cluster: lint, the assertions in test/helm, and the rendered objects
# against the schemas of each Kubernetes release. Needs go, helm and kubeconform on PATH.
set -euo pipefail
cd "$(dirname "$0")/../.."

chart=deploy/helm/tasch
versions="1.35.0 1.36.0 1.37.0 1.38.0"
# The ServiceMonitor and cert-manager schemas, pinned.
crds='https://raw.githubusercontent.com/datreeio/CRDs-catalog/30883252474b5f2f5eba6a187d7bdc40da0678da/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json'

for values in "$chart"/ci/*.yaml; do
	helm lint --strict --quiet "$chart" -f "$chart/ci/base.yaml" -f "$values" --kube-version 1.38.0
done

go test -count=1 -tags helm ./test/helm

for version in $versions; do
	for values in "$chart"/ci/*.yaml; do
		# cgroupOptions is new in 1.38, and the chart refuses it before.
		if [[ $values == */job-limits.yaml && $version != 1.38.* ]]; then
			continue
		fi
		echo "Kubernetes $version, $(basename "$values")"
		helm template rel "$chart" -f "$chart/ci/base.yaml" -f "$values" --kube-version "$version" |
			kubeconform -strict -summary -kubernetes-version "$version" \
				-schema-location default -schema-location "$crds"
	done
done
