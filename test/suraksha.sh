#!/usr/bin/env bash
# Checks a running Setu with the real Suraksha. No model runs, so an allowed request ends with 502.
set -euo pipefail
url="http://$(docker compose port setu 8080)"
until curl -sf "$url/readyz" >/dev/null; do sleep 0.5; done
key="$(docker compose exec -T setu /setu keys create -user daksha -budget 5)"

expect() {
  local got
  got="$(curl -s -o /dev/null -w '%{http_code}' "$url/v1/chat/completions" -H "Authorization: Bearer $key" \
    -d '{"model":"local","messages":[{"role":"user","content":"Hi"}]}')"
  [ "$got" = "$1" ] && echo "ok  $2" || { echo "FAIL  $2: want $1, got $got"; exit 1; }
}

expect 502 "allowed by policy, reaches the provider"
original="$(cat policies/models.yaml)"
trap 'echo "$original" > policies/models.yaml' EXIT
sed -i "s/model_pattern: .*/model_pattern: 'local'/" policies/models.yaml
sleep 1
expect 403 "blocked by policy"
docker compose stop suraksha
expect 503 "Suraksha is down: refused"
