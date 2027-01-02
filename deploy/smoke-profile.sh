#!/usr/bin/env bash
set -euo pipefail
# Status checks need a listener, not a managed Ollama process or model downloads.
"${1:?supply the executable path}" --config "${2:?supply the profile path}" setup --non-interactive \
  --listen 127.0.0.1:18280 --classifier-url http://127.0.0.1:18281/v1 \
  --model '{"name":"local","base_url":"http://127.0.0.1:18281/v1","model":"smoke","capacity":1,"apis":["chat/completions","responses"]}'
