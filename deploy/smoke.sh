#!/usr/bin/env bash
# Disposable Linux foreground-supervisor check. No service registration.
set -euo pipefail
binary=${1:?supply the absolute executable path}
root=$(mktemp -d)
profile="$root/config.yaml"
pid=
cleanup() {
  if [[ -n "$pid" ]]; then
    kill -TERM "$pid" || true
    wait "$pid" || true
  fi
  rm -f "$profile"
  rmdir "$root"
}
trap cleanup EXIT
"$binary" --config "$profile" setup --non-interactive --listen 127.0.0.1:18280
"$binary" service check "$profile"
original=$(sha256sum "$profile")
for start in 1 2; do
  "$binary" service run "$profile" &
  pid=$!
  for attempt in {1..30}; do
    kill -0 "$pid"
    if "$binary" --config "$profile" status --json --watch=0 >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done
  "$binary" --config "$profile" status --json --watch=0 >/dev/null
  kill -TERM "$pid"
  wait "$pid"
  pid=
  test "$(sha256sum "$profile")" = "$original"
done
