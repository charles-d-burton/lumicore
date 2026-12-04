#!/usr/bin/env bash
set -euo pipefail

APP_CONFIG="lumicore/config.yaml"
MANIFEST="custom_components/lumicore/manifest.json"
APP_CHANGELOG="lumicore/CHANGELOG.md"
ROOT_CHANGELOG="CHANGELOG.md"

app_ver=$(sed -nE 's/^version:[[:space:]]*"?([^"#[:space:]]+)"?.*/\1/p' "$APP_CONFIG" | head -n1)
manifest_ver=$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1])).get("version", ""))' "$MANIFEST")

semver_re='^[0-9]+\.[0-9]+\.[0-9]+$'
if [[ ! "$app_ver" =~ $semver_re ]]; then
  echo "ERROR: Invalid or missing version '$app_ver' in $APP_CONFIG" >&2
  exit 1
fi

if [[ ! "$manifest_ver" =~ $semver_re ]]; then
  echo "ERROR: Invalid or missing version '$manifest_ver' in $MANIFEST" >&2
  exit 1
fi

if [[ "$app_ver" != "$manifest_ver" ]]; then
  echo "ERROR: Version mismatch between $APP_CONFIG ($app_ver) and $MANIFEST ($manifest_ver)" >&2
  echo "Fix with: make bump VERSION=<X.Y.Z>" >&2
  exit 1
fi

if [[ $# -ge 1 && -n "$1" ]]; then
  tag_ver="${1#v}"
  if [[ "$tag_ver" != "$app_ver" ]]; then
    echo "ERROR: Git tag '$1' ($tag_ver) does not match $APP_CONFIG / $MANIFEST ($app_ver)" >&2
    echo "Bump the version files before tagging (e.g. make release VERSION=$tag_ver)." >&2
    exit 1
  fi
  if [[ -f "$APP_CHANGELOG" ]] && ! grep -qE "^##[[:space:]]+${tag_ver}([[:space:]]|$)" "$APP_CHANGELOG"; then
    echo "::warning file=$APP_CHANGELOG::No '## $tag_ver' section found in $APP_CHANGELOG" >&2
  fi
  if [[ -f "$ROOT_CHANGELOG" ]] && ! grep -qE "^##[[:space:]]+\[?${tag_ver}\]?([[:space:]]|$)" "$ROOT_CHANGELOG"; then
    echo "::warning file=$ROOT_CHANGELOG::No '## [$tag_ver]' section found in $ROOT_CHANGELOG" >&2
  fi
fi

echo "$app_ver"
