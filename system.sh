#!/usr/bin/env bash
# Starts the whole system on one computer: Daksha -> Setu -> Suraksha, with the local model.
# Needs Daksha next to this folder, set up as its README says. Each project also runs without the others.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
DAKSHA_DIR="${DAKSHA_DIR:-../Daksha-dev}"
[ -x "$DAKSHA_DIR/run-all.sh" ] || { echo "Daksha not found in $DAKSHA_DIR (set DAKSHA_DIR)"; exit 1; }
[ -n "${SURAKSHA_SOURCE:-}" ] || [ ! -d ../Suraksha ] || export SURAKSHA_SOURCE=../Suraksha

# Fills in secrets that are missing in .env. Values that are there stay.
touch .env && chmod 600 .env
for name in POSTGRES_PASSWORD SURAKSHA_API_KEY SURAKSHA_APPROVER_KEY; do
  grep -q "^$name=." .env && continue
  sed -i "/^$name=/d" .env
  echo "$name=$(openssl rand -hex 24)" >> .env
done

compose() { docker compose -f docker-compose.yml -f docker-compose.suraksha.yml "$@"; }
compose up -d --build --wait
url="http://$(compose port setu 8080)"
until curl -sf "$url/readyz" >/dev/null; do sleep 0.5; done

# The key works until the database is deleted, so a key that is refused is replaced.
key="$(sed -n 's/^DAKSHA_KEY=//p' .env)"
if [ -z "$key" ] || ! curl -sf -H "Authorization: Bearer $key" "$url/v1/models" >/dev/null; then
  key="$(compose exec -T setu /setu keys create -user daksha -budget 5)"
  sed -i '/^DAKSHA_KEY=/d' .env
  echo "DAKSHA_KEY=$key" >> .env
fi

echo "Setu and Suraksha keep running after Ctrl+C. Stop them with:"
echo "  docker compose -f docker-compose.yml -f docker-compose.suraksha.yml stop"
# The model listens where Docker can reach it, but not on your network.
export CHAT_HOST="${CHAT_HOST:-$(docker network inspect bridge -f '{{(index .IPAM.Config 0).Gateway}}')}"
export GATEWAY_URL="$url/v1" GATEWAY_API_KEY="$key" GATEWAY_MODEL="${GATEWAY_MODEL:-local}"
exec "$DAKSHA_DIR/run-all.sh"
