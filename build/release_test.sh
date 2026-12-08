#!/bin/sh
set -eu

VERSION="${VERSION:-0.1.0-test}"
ARCH="${ARCH:-$(uname -m)}"
OUT_DIR="$(mktemp -d)"
HOST_ROOT="/tmp/flows-release-host-$$"
HOST_PID=""
cleanup() {
  if [ -n "${HOST_PID}" ]; then
    kill "${HOST_PID}" >/dev/null 2>&1 || true
    wait "${HOST_PID}" >/dev/null 2>&1 || true
  fi
  rm -rf "${HOST_ROOT}" "${OUT_DIR}"
}
trap cleanup EXIT

VERSION="${VERSION}" ARCH="${ARCH}" OUT_DIR="${OUT_DIR}" sh build/package-macos.sh

APP="${OUT_DIR}/Flows.app/Contents"
for bin in Flows flowsd flows-host; do
  test -x "${APP}/MacOS/${bin}"
done
test -x "${APP}/Resources/bin/flows"
for plugin in git github gitlab jira youtrack zulip; do
  test -f "${APP}/Resources/plugins/${plugin}/tool.yaml"
  test -f "${APP}/Resources/plugins/${plugin}/go.mod"
  test -f "${APP}/Resources/plugins/${plugin}/cmd/plugin/main.go"
done
test -f "${APP}/Info.plist"
test -f "${APP}/Resources/spec/v1/authoring.md"
test -f "${APP}/Resources/spec/v2/workflow.schema.json"
test -f "${APP}/Resources/spec/v2/examples/workflow-actions/actions/actions.json"
test -f "${APP}/Resources/spec/v1/sdk/go/actions.go"
test -f "${APP}/Resources/workflows/review-open-prs/workflow.yaml"
test -f "${APP}/Resources/workflows/deliver-change/workflow.yaml"

ARCHIVE="${OUT_DIR}/Flows-${VERSION}-darwin-${ARCH}.tar.gz"
test -f "${ARCHIVE}"
test -f "${ARCHIVE}.sha256"
(cd "${OUT_DIR}" && shasum -a 256 -c "$(basename "${ARCHIVE}.sha256")")

# Execute packaged CLI binary and lint Info.plist.
"${APP}/Resources/bin/flows" version | grep -q "${VERSION}"
if command -v plutil >/dev/null 2>&1; then
  plutil -lint "${APP}/Info.plist" >/dev/null
fi

# Exercise detached host launch, readiness, explicit stop and exit receipt.
mkdir -m 700 -p "${HOST_ROOT}/state"
cat > "${HOST_ROOT}/spec.json" <<EOF
{"protocol":1,"session_id":"release-check","attempt_id":"release-check-attempt","state_dir":"${HOST_ROOT}/state","socket_path":"${HOST_ROOT}/host.sock","command":"/bin/sh","args":["-c","printf 'RELEASE_SCREEN_MARKER\\n'; sleep 30"]}
EOF
"${APP}/MacOS/flows-host" serve --spec-stdin < "${HOST_ROOT}/spec.json" >/dev/null 2>&1 &
HOST_PID=$!
attempt=0
while [ ! -S "${HOST_ROOT}/host.sock" ]; do
  attempt=$((attempt + 1))
  if [ "${attempt}" -ge 100 ] || ! kill -0 "${HOST_PID}" >/dev/null 2>&1; then
    echo "flows-host did not create its control socket" >&2
    exit 1
  fi
  sleep 0.05
done
nonce="$(sed -n 's/.*"start_nonce":[[:space:]]*"\([^"]*\)".*/\1/p' "${HOST_ROOT}/state/host.json")"
test -n "${nonce}"
curl --fail --silent --show-error --unix-socket "${HOST_ROOT}/host.sock" \
  -H "X-Flows-Host-Nonce: ${nonce}" \
  "http://localhost/v1/sessions/release-check/control/state" | grep -q '"checkout_ready":true'
attempt=0
while [ ! -s "${HOST_ROOT}/state/screen.json" ]; do
  attempt=$((attempt + 1))
  if [ "${attempt}" -ge 100 ]; then
    echo "flows-host did not persist a Ghostty screen frame" >&2
    exit 1
  fi
  sleep 0.05
done
curl --fail --silent --show-error --unix-socket "${HOST_ROOT}/host.sock" \
  -H "X-Flows-Host-Nonce: ${nonce}" -H 'Content-Type: application/json' \
  --data '{"protocol":1,"action":"stop","grace_ms":100}' \
  "http://localhost/v1/sessions/release-check/control/command" >/dev/null
wait "${HOST_PID}" || true
HOST_PID=""
grep -q '"status"[[:space:]]*:[[:space:]]*"exited"' "${HOST_ROOT}/state/host.json"
test -s "${HOST_ROOT}/state/screen.json"
grep -q '"cols":80' "${HOST_ROOT}/state/screen.json"

# Exercise the same library initialization as both installers in an isolated home.
export FLOWS_HOME="${OUT_DIR}/test-home"
cli="${APP}/Resources/bin/flows"
"$cli" install-bundled
for plugin in git github gitlab jira youtrack zulip; do
  active="${FLOWS_HOME}/state/installed/${plugin}/active.json"
  test -f "$active"
  binary=$(sed -n 's/.*"binary_path":[[:space:]]*"\([^"]*\)".*/\1/p' "$active")
  test -x "$binary"
done
git_plugin=$(sed -n 's/.*"binary_path":[[:space:]]*"\([^"]*\)".*/\1/p' "${FLOWS_HOME}/state/installed/git/active.json")
printf '{"protocol":1,"kind":"describe","request_id":"d1"}\n' | "$git_plugin" | grep -q '"git.checkout"'
for wf in review-open-prs deliver-change; do
  "$cli" validate "${FLOWS_HOME}/config/workflows/${wf}"
done
"$cli" catalog describe git.checkout --json | grep -q '"enabled":true'

mv "${FLOWS_HOME}/config/workflows/review-open-prs" "${OUT_DIR}/removed-workflow"
mv "${FLOWS_HOME}/config/tools/git" "${OUT_DIR}/removed-tool"
prompt="${FLOWS_HOME}/config/workflows/deliver-change/prompts/group.md"
echo 'User edit' >> "$prompt"
"$cli" install-bundled
test ! -e "${FLOWS_HOME}/config/workflows/review-open-prs"
test ! -e "${FLOWS_HOME}/config/tools/git"
grep -q 'User edit' "$prompt"
if "$cli" catalog describe git.checkout --json >/dev/null 2>&1; then
  echo 'Removed starter tool still in catalog' >&2
  exit 1
fi

echo "release_test passed"
