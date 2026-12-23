#!/bin/sh
set -eu

VERSION="${VERSION:-dev}"
export VERSION
ARCH="${ARCH:-$(uname -m)}"
OUT_DIR="${OUT_DIR:-build/dist}"
APP_DIR="${OUT_DIR}/Flows.app"
CONTENTS="${APP_DIR}/Contents"

rm -rf "${APP_DIR}"
mkdir -p "${CONTENTS}/MacOS" \
  "${CONTENTS}/Resources/bin" \
  "${CONTENTS}/Resources/fonts" \
  "${CONTENTS}/Resources/plugins" \
  "${CONTENTS}/Resources/workflows" \
  "${CONTENTS}/Resources/spec/v1" \
  "${CONTENTS}/Resources/licenses"

cp build/macos/Info.plist "${CONTENTS}/Info.plist"
if [ -f build/macos/AppIcon.png ] && xcrun --find actool >/dev/null 2>&1 && command -v sips >/dev/null 2>&1; then
  ICON_WORK="$(mktemp -d "${TMPDIR:-/tmp}/flows-icon.XXXXXX")"
  APPICONSET="${ICON_WORK}/Assets.xcassets/AppIcon.appiconset"
  mkdir -p "${APPICONSET}"
  for spec in \
    "16:icon_16x16.png" \
    "32:icon_16x16@2x.png" \
    "32:icon_32x32.png" \
    "64:icon_32x32@2x.png" \
    "128:icon_128x128.png" \
    "256:icon_128x128@2x.png" \
    "256:icon_256x256.png" \
    "512:icon_256x256@2x.png" \
    "512:icon_512x512.png" \
    "1024:icon_512x512@2x.png"; do
    px="${spec%%:*}"
    name="${spec#*:}"
    sips -z "${px}" "${px}" build/macos/AppIcon.png --out "${APPICONSET}/${name}" >/dev/null
  done
  cat > "${ICON_WORK}/Assets.xcassets/Contents.json" <<'EOF'
{"info":{"author":"xcode","version":1}}
EOF
  cat > "${APPICONSET}/Contents.json" <<'EOF'
{
  "images": [
    {"filename":"icon_16x16.png","idiom":"mac","scale":"1x","size":"16x16"},
    {"filename":"icon_16x16@2x.png","idiom":"mac","scale":"2x","size":"16x16"},
    {"filename":"icon_32x32.png","idiom":"mac","scale":"1x","size":"32x32"},
    {"filename":"icon_32x32@2x.png","idiom":"mac","scale":"2x","size":"32x32"},
    {"filename":"icon_128x128.png","idiom":"mac","scale":"1x","size":"128x128"},
    {"filename":"icon_128x128@2x.png","idiom":"mac","scale":"2x","size":"128x128"},
    {"filename":"icon_256x256.png","idiom":"mac","scale":"1x","size":"256x256"},
    {"filename":"icon_256x256@2x.png","idiom":"mac","scale":"2x","size":"256x256"},
    {"filename":"icon_512x512.png","idiom":"mac","scale":"1x","size":"512x512"},
    {"filename":"icon_512x512@2x.png","idiom":"mac","scale":"2x","size":"512x512"}
  ],
  "info": {"author":"xcode","version":1}
}
EOF
  xcrun actool \
    --compile "${CONTENTS}/Resources" \
    --platform macosx \
    --minimum-deployment-target "${MACOS_DEPLOYMENT_TARGET:-14.0}" \
    --app-icon AppIcon \
    --output-partial-info-plist "${ICON_WORK}/partial.plist" \
    "${ICON_WORK}/Assets.xcassets" >/dev/null
  rm -rf "${ICON_WORK}"
fi
if [ ! -f "${CONTENTS}/Resources/AppIcon.icns" ] && [ -f build/macos/AppIcon.icns ]; then
  cp build/macos/AppIcon.icns "${CONTENTS}/Resources/AppIcon.icns"
fi
if command -v plutil >/dev/null 2>&1; then
  plutil -replace CFBundleShortVersionString -string "${VERSION}" "${CONTENTS}/Info.plist"
  plutil -replace CFBundleVersion -string "${VERSION}" "${CONTENTS}/Info.plist"
fi

GO="${GO:-go}"
# Build core binaries (CLI in Resources/bin/flows so it never collides with MacOS/Flows on case-insensitive APFS).
"${GO}" build -trimpath -ldflags "-X github.com/romanvolkov/flows/internal/command.Version=${VERSION}" \
  -o "${CONTENTS}/Resources/bin/flows" "./cmd/flows"
make package-daemon
cp build/bin/flowsd-release "${CONTENTS}/MacOS/flowsd"
make package-host
cp build/bin/flows-host-release "${CONTENTS}/MacOS/flows-host"
make desktop
cp desktop/app/frontend/src/assets/fonts/iosevka-term/LICENSE.md "${CONTENTS}/Resources/licenses/IosevkaTermNerdFontMono.md"
cp desktop/app/frontend/src/assets/fonts/iosevka-term/*.ttf "${CONTENTS}/Resources/fonts/"
cp build/bin/Flows-desktop "${CONTENTS}/MacOS/Flows"

# Bundle built-in workflows, spec/v1, and Go SDK for offline tool compilation.
cp -R workflows/* "${CONTENTS}/Resources/workflows/"
cp -R spec/v1/* "${CONTENTS}/Resources/spec/v1/"
cp schema/workflow-v1.json "${CONTENTS}/Resources/spec/v1/workflow.schema.json"
cp schema/tool-v1.json "${CONTENTS}/Resources/spec/v1/tool.schema.json"
mkdir -p "${CONTENTS}/Resources/spec/v1/sdk/go"
cp -R sdk/go/* "${CONTENTS}/Resources/spec/v1/sdk/go/"
mkdir -p "${CONTENTS}/Resources/spec/v2"
cp -R spec/v2/* "${CONTENTS}/Resources/spec/v2/"
cp schema/workflow-v2.json "${CONTENTS}/Resources/spec/v2/workflow.schema.json"

# Distribute shipped plugins as Go source code by default so Flow compiles them using the host Go compiler.
# Set FLOWS_PREBUILD_PLUGINS=1 to also include prebuilt plugin binaries alongside sources.
for plugin in git github gitlab jira youtrack zulip; do
  mkdir -p "${CONTENTS}/Resources/plugins/${plugin}/cmd/plugin"
  cp "plugins/${plugin}/tool.yaml" "${CONTENTS}/Resources/plugins/${plugin}/tool.yaml"
  cp plugins/${plugin}/cmd/plugin/*.go "${CONTENTS}/Resources/plugins/${plugin}/cmd/plugin/"
  cat > "${CONTENTS}/Resources/plugins/${plugin}/go.mod" <<EOF
module flows-plugin-${plugin}

go 1.26.10

require github.com/romanvolkov/flows/sdk/go v0.0.0

replace github.com/romanvolkov/flows/sdk/go => ../../spec/v1/sdk/go
EOF
  if [ "${FLOWS_PREBUILD_PLUGINS:-0}" = "1" ]; then
    "${GO}" build -trimpath -o "${CONTENTS}/Resources/plugins/${plugin}/${plugin}-plugin" "./plugins/${plugin}/cmd/plugin"
  fi
done

# Sign with configured Developer ID or ad-hoc for local development.
if command -v codesign >/dev/null 2>&1; then
  if [ -n "${FLOWS_CODESIGN_IDENTITY:-}" ]; then
    codesign --force --deep --sign "${FLOWS_CODESIGN_IDENTITY}" "${APP_DIR}"
  else
    codesign --force --deep --sign - "${APP_DIR}" >/dev/null 2>&1 || true
  fi
fi

ARCHIVE="${OUT_DIR}/Flows-${VERSION}-darwin-${ARCH}.tar.gz"
tar -C "${OUT_DIR}" -czf "${ARCHIVE}" "Flows.app"
shasum -a 256 "${ARCHIVE}" > "${ARCHIVE}.sha256"
echo "packaged ${ARCHIVE}"
