#!/usr/bin/env bash
# Installs the chart in a throwaway kind cluster and runs jobs on it. For CI: it refuses to run
# against any context but kind-tasch.
#   kind-test.sh install [helm args...] | smoke | isolation | logs
set -euo pipefail
cd "$(dirname "$0")/../.."

context=kind-tasch
[[ $(kubectl config current-context) == "$context" ]] || {
	echo "refusing to run: the current context is not $context" >&2
	exit 1
}
k() { kubectl --context "$context" -n tasch "$@"; }

# The admin token is read back from the cluster, so that it is never written to a file or a log.
cli() {
	local token
	token=$(k get secret tasch-principals -o jsonpath='{.data.principals\.yaml}' | base64 -d |
		sed -n 's/.*name: admin, token: "\([0-9a-f]*\)".*/\1/p')
	k exec tasch-master-0 -- env TASCH_AUTH_TOKEN="$token" tasch --config /etc/tasch/client.yaml "$@"
}

submit() { cli jobs submit "$@" | awk '/ID:/{print $2}'; }

# wait_state <job id> <state>
wait_state() {
	local state=
	for _ in $(seq 60); do
		state=$(cli jobs status "$1" 2>/dev/null | awk '/State:/{print $2; exit}') || true
		[[ $state == "$2" ]] && return 0
		sleep 3
	done
	echo "job $1 is ${state:-unknown}, want $2" >&2
	cli jobs status "$1" >&2 || true
	return 1
}

wait_worker() {
	for _ in $(seq 60); do
		cli nodes 2>/dev/null | grep -q 'tasch-control-plane.*READY' && return 0
		sleep 3
	done
	echo "the worker never showed as ready" >&2
	return 1
}

install() {
	curl -sSfL -o "${RUNNER_TEMP:-/tmp}/cert-manager.yaml" \
		"https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml"
	echo "$CERT_MANAGER_SHA256  ${RUNNER_TEMP:-/tmp}/cert-manager.yaml" | sha256sum -c
	kubectl --context "$context" apply -f "${RUNNER_TEMP:-/tmp}/cert-manager.yaml"
	kubectl --context "$context" -n cert-manager rollout status deploy/cert-manager-webhook --timeout=180s

	local admin worker
	admin=$(openssl rand -hex 32)
	worker=$(openssl rand -hex 32)
	echo "::add-mask::$admin"
	echo "::add-mask::$worker"
	kubectl --context "$context" create namespace tasch
	k create secret generic tasch-principals --from-file=principals.yaml=<(printf 'principals:\n  - {name: admin, token: "%s", role: admin}\n  - {name: workers, token: "%s", role: worker}\n' "$admin" "$worker")
	k create secret generic tasch-worker-token --from-file=token=<(printf %s "$worker")
	k create secret generic tasch-gossip --from-file=gossip.key=<(openssl rand -base64 32)

	# The webhook answers a little after its rollout says it is ready.
	local attempt
	for attempt in $(seq 12); do
		helm upgrade --install tasch deploy/helm/tasch --kube-context "$context" -n tasch \
			-f deploy/helm/tasch/ci/base.yaml -f deploy/helm/tasch/ci/cert-manager.yaml \
			--set image.repository=tasch --set image.tag=ci --set image.pullPolicy=Never \
			--set worker.resources.requests.cpu=100m --set worker.resources.requests.memory=128Mi \
			"$@" && break
		[[ $attempt == 12 ]] && return 1
		sleep 10
	done
	k rollout status statefulset/tasch-master --timeout=300s
	# OnDelete has no rollout to follow.
	k wait pod -l app.kubernetes.io/component=worker --for=condition=Ready --timeout=300s
	wait_worker
}

smoke() {
	local quick long
	quick=$(submit 'echo from-the-pod')
	wait_state "$quick" COMPLETED
	long=$(submit 'sleep 60; echo survived')
	wait_state "$long" RUNNING

	k delete pod tasch-master-0
	k rollout status statefulset/tasch-master --timeout=300s
	wait_state "$quick" COMPLETED
	cli jobs status "$quick" | grep -q from-the-pod
	wait_state "$long" COMPLETED
	cli jobs status "$long" | grep -q survived

	k delete pod -l app.kubernetes.io/component=worker
	k wait pod -l app.kubernetes.io/component=worker --for=condition=Ready --timeout=300s
	wait_worker
	wait_state "$(submit 'echo again')" COMPLETED
}

isolation() {
	local job hog
	# A sandboxed job sees its own few processes and none of the worker's secrets.
	# shellcheck disable=SC2016  # the job's shell expands these
	job=$(submit 'test "$(ls -d /proc/[0-9]* | wc -l)" -lt 10 && ! cat /etc/tasch/gossip/gossip.key')
	wait_state "$job" COMPLETED
	# shellcheck disable=SC2016
	hog=$(submit --memory 100 'x=aaaaaaaaaaaaaaaa; while :; do x=$x$x; done')
	for _ in $(seq 40); do
		cli jobs status "$hog" | grep -q 'out of memory' && return 0
		sleep 3
	done
	echo "the job limit did not apply" >&2
	cli jobs status "$hog" >&2
	return 1
}

logs() {
	k get pods -o wide || true
	k describe pods || true
	k logs statefulset/tasch-master --tail=200 || true
	k logs daemonset/tasch-worker --all-containers --tail=200 || true
	k get events --sort-by=.lastTimestamp || true
}

command=$1
shift
"$command" "$@"
