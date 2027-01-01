#!/bin/bash
# Checks that the packaged systemd unit can do what it promises: run a sandboxed job, with resource
# limits enforced. Hardening directives have broken both before, and no other test runs the unit.
#
# Installs Tasch on this machine, so use it only on a throwaway VM or container.
# Usage: sudo packaging/check-unit.sh path/to/tasch
set -euo pipefail
binary=$(realpath "${1:?usage: check-unit.sh path/to/tasch}")
cd "$(dirname "$0")/.."
config=/etc/tasch/config.yaml

if [ -e "$config" ] || [ -e /etc/systemd/system/tasch.service ]; then
    echo "Tasch is already installed here; refusing to overwrite it" >&2
    exit 1
fi
install -m 755 "$binary" /usr/bin/tasch
install -m 644 packaging/tasch.service /etc/systemd/system/tasch.service
bash packaging/scripts/postinstall.sh
printf 'role: both\nnode_name: check\nmaster_addr: 127.0.0.1\nsandbox: {mode: strict}\n' >"$config"
systemctl restart tasch

fail() {
    echo "FAIL: $1" >&2
    tasch jobs status "${id:-none}" --config "$config" >&2 || true
    journalctl -u tasch --no-pager -n 40 >&2
    exit 1
}

id=
for _ in $(seq 30); do
    id=$(tasch jobs submit --memory 64 true 'echo sandboxed-ok; sleep 5' --config "$config" 2>/dev/null |
        awk '/ID:/{print $2}') || true
    [ -n "$id" ] && break
    sleep 1
done
[ -n "$id" ] || fail "the service did not accept a job"

limited=
state=
for _ in $(seq 60); do
    if grep -rqx 67108864 --include=memory.max /sys/fs/cgroup/system.slice/tasch.service 2>/dev/null; then
        limited=yes
    fi
    state=$(tasch jobs status "$id" --config "$config" | awk '/State:/{print $2}') || true
    case "$state" in COMPLETED | FAILED) break ;; esac
    sleep 0.5
done
[ "$state" = COMPLETED ] || fail "the sandboxed job ended as '${state}'"
[ -n "$limited" ] || fail "the job's memory limit was not applied"
echo "ok: the packaged unit runs sandboxed jobs with their limits enforced"
