#!/usr/bin/env bash
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
src="${1:-$root/third_party/Xray-core}"

activity_patch="$root/build/core/client-activity.patch"
limit_patch="$root/build/core/live-client-limits.patch"

# Unlayer the top dispatcher patches first when reusing an already-patched checkout.
if git -C "$src" apply --reverse --check "$activity_patch" 2>/dev/null; then
    git -C "$src" apply --reverse "$activity_patch"
fi
if git -C "$src" apply --reverse --check "$limit_patch" 2>/dev/null; then
    git -C "$src" apply --reverse "$limit_patch"
fi

apply_patch() {
    local name="$1"
    local file="$root/build/core/$name"
    if git -C "$src" apply --check "$file" 2>/dev/null; then
        git -C "$src" apply "$file"
    elif ! git -C "$src" apply --reverse --check "$file" 2>/dev/null; then
        echo "Xray patch $name does not match this checkout; refusing an unpatched build." >&2
        exit 1
    fi
}

# Rebased/clean active patches on XTLS/Xray-core v26.12.22 (cb0b20ee).
# Dropped (merged upstream in v26.12.22):
#   - outbound-interface.patch (transport/internet/sockopt_linux.go: NewBindError)
#   - tls-ca-pin.patch (transport/internet/tls/config.go, transport/internet/grpc/dial.go)
apply_patch "security-dependencies.patch"
apply_patch "tcp-timeout.patch"
apply_patch "hysteria-fixes.patch"
apply_patch "membership-online.patch"
apply_patch "speedlimit-regression.patch"
apply_patch "socket-setup.patch"
apply_patch "membership-traffic.patch"
apply_patch "balancer-failover.patch"
apply_patch "balancer-selection.patch"

if git -C "$src" apply --check "$limit_patch" 2>/dev/null; then
    git -C "$src" apply "$limit_patch"
else
    echo "Xray live-client-limits patch does not match this checkout." >&2
    exit 1
fi
if git -C "$src" apply --check "$activity_patch" 2>/dev/null; then
    git -C "$src" apply "$activity_patch"
else
    echo "Xray client-activity patch does not match this checkout." >&2
    exit 1
fi
