#!/usr/bin/env bash
set -euo pipefail

service_id="${RENDER_SERVICE_ID:-srv-dbul1gmk1f9s73ajp5q0}"
api_key="${RENDER_API_KEY:?set RENDER_API_KEY and rerun}"
deploy_mode="${DEPLOY_MODE:-deploy_only}"
health_url="${HEALTH_URL:-https://gifted-hands-api.onrender.com/api/health}"

if [[ -f .env ]]; then
  while IFS= read -r line || [[ -n "$line" ]]; do
    [[ -z "$line" || "$line" == \#* ]] && continue
    key="${line%%=*}"
    key="${key#export }"
    key="${key//[[:space:]]/}"
    [[ -z "$key" || "$key" != [A-Za-z_]* ]] && continue
    [[ -v "$key" ]] && continue
    value="${line#*=}"
    if [[ "$value" == \"*\" || "$value" == \'*\' ]]; then
      value="${value:1:-1}"
    fi
    export "$key=$value"
  done < .env
fi

keys=(GMAIL_CLIENT_ID GMAIL_CLIENT_SECRET GMAIL_REFRESH_TOKEN GMAIL_REDIRECT_URI NOTIFY_EMAIL NOTIFY_PHONE SMTP_HOST SMTP_PORT SMTP_USER SMTP_PASS SMTP_FROM SMS_PROVIDER AT_USERNAME AT_API_KEY AT_SENDER TWILIO_ACCOUNT_SID TWILIO_AUTH_TOKEN TWILIO_FROM TEXTBEE_API_KEY TEXTBEE_DEVICE_ID TEXTBEE_BASE_URL GOOGLE_SHEETS_SPREADSHEET_ID GOOGLE_SHEETS_TAB_NAME GOOGLE_SERVICE_ACCOUNT_JSON)
if [[ -n "${EXTRA_KEYS:-}" ]]; then
  read -r -a extra <<< "$EXTRA_KEYS"
  keys+=("${extra[@]}")
fi

for key in "${keys[@]}"; do
  value="${!key-}"
  if [[ -z "$value" ]]; then
    echo "skip $key (empty)" >&2
    continue
  fi
  payload=$(python3 -c 'import json,sys; print(json.dumps({"value": sys.argv[1]}))' "$value")
  curl -fsS -o /dev/null -X PUT \
    "https://api.render.com/v1/services/$service_id/env-vars/$key" \
    -H "Authorization: Bearer $api_key" \
    -H "Accept: application/json" \
    -H "Content-Type: application/json" \
    --data "$payload"
  echo "set $key"
done

deploy_payload=$(python3 -c 'import json,sys; print(json.dumps({"deployMode": sys.argv[1]}))' "$deploy_mode")
curl -fsS -o /dev/null -X POST \
  "https://api.render.com/v1/services/$service_id/deploys" \
  -H "Authorization: Bearer $api_key" \
  -H "Accept: application/json" \
  -H "Content-Type: application/json" \
  --data "$deploy_payload"
echo "deploy triggered"

for _ in $(seq 1 60); do
  health=$(curl -s --max-time 60 "$health_url" || true)
  if python3 -c 'import json,sys; d=json.loads(sys.stdin.read()); sys.exit(0 if d.get("status") == "ok" and "google_sheets_enabled" in d else 1)' <<< "$health"; then
    echo "health: ok (new build live)"
    echo "$health"
    exit 0
  fi
  sleep 5
done

echo "health not ok; check Render logs" >&2
exit 1
