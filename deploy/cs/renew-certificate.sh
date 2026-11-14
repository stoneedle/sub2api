#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
compose=(docker compose --env-file .env -f compose.yaml)
"${compose[@]}" --profile tls run --rm --no-deps certbot renew --cert-name sm.xltqy.com --quiet
"${compose[@]}" exec -T nginx nginx -t
"${compose[@]}" exec -T nginx nginx -s reload
