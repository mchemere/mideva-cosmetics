#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if ! command -v python3 >/dev/null 2>&1; then
  echo "python3 is required" >&2
  exit 1
fi

printf 'Path to service account JSON key file: '
read -r key_path
key_path="${key_path/#\~/$HOME}"
if [[ ! -f "$key_path" ]]; then
  echo "File not found: $key_path" >&2
  exit 1
fi

client_email=$(python3 - "$key_path" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    data = json.load(f)
for field in ("client_email", "private_key"):
    if not str(data.get(field, "")).strip():
        raise SystemExit(f"missing {field} in service account JSON")
print(data["client_email"])
PY
)

printf 'Google Sheet URL or spreadsheet ID: '
read -r sheet_input
spreadsheet_id=$(printf '%s' "$sheet_input" | grep -oE '/spreadsheets/d/[A-Za-z0-9_-]+' | sed 's#.*/d/##' | head -n1 || true)
if [[ -z "$spreadsheet_id" ]]; then
  if [[ "$sheet_input" =~ ^[A-Za-z0-9_-]{20,}$ ]]; then
    spreadsheet_id="$sheet_input"
  else
    echo "Could not parse a spreadsheet ID from: $sheet_input" >&2
    exit 1
  fi
fi

printf 'Tab name (leave blank to use the first sheet): '
read -r tab_name

if base64 -w0 </dev/null >/dev/null 2>&1; then
  encoded=$(base64 -w0 "$key_path")
else
  encoded=$(base64 "$key_path" | tr -d '\n')
fi

python3 - "$spreadsheet_id" "$tab_name" "$encoded" <<'PY'
import pathlib, sys

spreadsheet_id, tab_name, encoded = sys.argv[1], sys.argv[2], sys.argv[3]
path = pathlib.Path(".env")
lines = path.read_text().splitlines() if path.exists() else []
updates = {
    "GOOGLE_SHEETS_SPREADSHEET_ID": spreadsheet_id,
    "GOOGLE_SHEETS_TAB_NAME": tab_name,
    "GOOGLE_SERVICE_ACCOUNT_JSON": encoded,
}
seen = set()
out = []
for line in lines:
    key = line.split("=", 1)[0].lstrip("export ").strip()
    if key in updates:
        out.append(f"{key}={updates[key]}")
        seen.add(key)
    else:
        out.append(line)
for key, value in updates.items():
    if key not in seen:
        out.append(f"{key}={value}")
path.write_text("\n".join(out) + "\n")
PY

echo
echo "Updated .env with Google Sheets settings."
echo
echo "IMPORTANT: share your Google Sheet with this service account as Editor:"
echo "  $client_email"
echo
echo "Next, push the env vars to Render and redeploy:"
echo "  ./scripts/render-sync-run.sh"
