#!/bin/bash
# Sign the app immediately before creating the Homebrew installer.
set -euo pipefail
umask 077
app=${1:?expected a Flows.app path}
: "${FLOWS_SIGNING_P12_BASE64:?missing release signing identity}"
: "${FLOWS_SIGNING_P12_PASSWORD:?missing release signing password}"

stage=$(mktemp -d)
keychain="$stage/release.keychain-db"
original_keychains=()
while IFS= read -r entry; do
  entry=${entry#*\"}
  original_keychains+=("${entry%\"*}")
done < <(security list-keychains -d user)
cleanup() {
  security list-keychains -d user -s "${original_keychains[@]}"
  security delete-keychain "$keychain" >/dev/null 2>&1 || true
  rm -f "$stage/identity.p12"
  rmdir "$stage"
}
trap cleanup EXIT

printf '%s' "$FLOWS_SIGNING_P12_BASE64" | /usr/bin/base64 -D > "$stage/identity.p12"
unset FLOWS_SIGNING_P12_BASE64
password=$(openssl rand -hex 32)
security create-keychain -p "$password" "$keychain"
security list-keychains -d user -s "$keychain" "${original_keychains[@]}"
security unlock-keychain -p "$password" "$keychain"
security import "$stage/identity.p12" -k "$keychain" -P "$FLOWS_SIGNING_P12_PASSWORD" -T /usr/bin/codesign >/dev/null
unset FLOWS_SIGNING_P12_PASSWORD
rm "$stage/identity.p12"
security set-key-partition-list -S apple-tool:,apple: -s -k "$password" "$keychain" >/dev/null
unset password

# Include self-signed identities, even when Gatekeeper doesn't trust the issuer.
identity=$(security find-identity -p codesigning "$keychain" |
  awk '/Matching identities/ {matching=1; next} /Valid identities/ {matching=0} matching && length($2)==40 {print $2}')
if ! [[ "$identity" =~ ^[[:xdigit:]]{40}$ ]]; then
  echo "Expected exactly one code-signing identity in the release PKCS#12." >&2
  exit 1
fi

sign=(/usr/bin/codesign --force --keychain "$keychain" --sign "$identity" --timestamp=none)
daemon="$app/Contents/MacOS/flowsd"
requirement="identifier \"dev.flows.daemon\" and certificate leaf = H\"$identity\""
"${sign[@]}" --identifier dev.flows.daemon --requirements "=designated => $requirement" "$daemon"
"${sign[@]}" --identifier dev.flows.host "$app/Contents/MacOS/flows-host"
"${sign[@]}" --identifier dev.flows.cli "$app/Contents/Resources/bin/flows"
for plugin in "$app"/Contents/Resources/plugins/*/*-plugin; do
  if [[ -f "$plugin" ]]; then "${sign[@]}" "$plugin"; fi
done
"${sign[@]}" "$app"
codesign --verify --deep --strict "$app"
codesign --verify --strict -R="$requirement" "$daemon"
