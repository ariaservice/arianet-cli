#!/usr/bin/env bash
# Refresh the OpenAPI descriptions the MCP tools are generated from (specs/)
# and regenerate internal/mcp/catalog/catalog.json.
#
#   scripts/refresh-specs.sh            fetch every product's published spec, regenerate
#   scripts/refresh-specs.sh --check    only report whether the published specs changed
#
# Sources:
#   specs/gateway.json   the gateway's products, scopes and /api/v1 routes, read from an
#                        arianet-api checkout when ARIANET_GATEWAY_REPO is set (origin/main)
#   specs/<key>.json     GET <api>/<key>/v1/openapi.json for every product in gateway.json
#   specs/api.yaml       the /api/v1 description the docs site publishes (openapi.yaml)
#
# Environment: ARIANET_SPECS_API (default https://api.ariaservice.net),
# ARIANET_SPECS_DOCS (default https://docs.ariaservice.net), ARIANET_GATEWAY_REPO.
set -euo pipefail
cd "$(dirname "$0")/.."

api=${ARIANET_SPECS_API:-https://api.ariaservice.net}
docs=${ARIANET_SPECS_DOCS:-https://docs.ariaservice.net}
check=0
[ "${1:-}" = "--check" ] && check=1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

if [ -n "${ARIANET_GATEWAY_REPO:-}" ] && [ "$check" = 0 ]; then
	git -C "$ARIANET_GATEWAY_REPO" fetch -q origin
	go run ./internal/mcp/catalog/specgen -specs specs -scan-gateway "$ARIANET_GATEWAY_REPO"
fi

keys=$(sed -n 's/^  *"key": "\([a-z0-9-]*\)",*$/\1/p' specs/gateway.json)
if [ -z "$keys" ]; then
	echo "refresh-specs: no products in specs/gateway.json" >&2
	exit 1
fi

fetch() { # url dest
	curl -fsS --retry 3 --max-time 60 -A "arianet-cli-specs" -o "$2" "$1" || {
		echo "refresh-specs: cannot fetch $1" >&2
		exit 1
	}
}

for key in $keys; do
	fetch "$api/$key/v1/openapi.json" "$tmp/$key.json"
done
fetch "$docs/openapi.yaml" "$tmp/api.yaml"

changed=""
for f in "$tmp"/*; do
	name=$(basename "$f")
	if ! cmp -s "$f" "specs/$name"; then
		changed="$changed $name"
	fi
done

if [ "$check" = 1 ]; then
	if [ -n "$changed" ]; then
		echo "The published API descriptions changed:$changed"
		echo "Run scripts/refresh-specs.sh and commit specs/ and internal/mcp/catalog/catalog.json."
		exit 1
	fi
	echo "The vendored specs match the published ones."
	exit 0
fi

cp "$tmp"/* specs/
go generate ./internal/mcp/...
go run ./internal/mcp/catalog/specgen -specs specs -out internal/mcp/catalog/catalog.json -check
if [ -n "$changed" ]; then
	echo "Updated:$changed"
else
	echo "No spec changed."
fi
