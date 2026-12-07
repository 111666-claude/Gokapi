#!/usr/bin/env bash
# Builds the current Gokapi tree and runs the two-user / old-link / concurrent
# handover end-to-end verification (verify/handover_e2e.py, stdlib-only).
#
# Usage: verify/run_handover_check.sh [extra args passed to handover_e2e.py]
set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
ARTIFACTS_DIR="${REPO_ROOT}/artifacts"
mkdir -p "${ARTIFACTS_DIR}"

WORK_BUILD="$(mktemp -d "${TMPDIR:-/tmp}/gokapi-handover-build.XXXXXX")"
cleanup() { rm -rf "${WORK_BUILD}"; }
trap cleanup EXIT

# The webserver package embeds web/main.wasm and web/e2e.wasm; these are build
# artifacts (gitignored). Build them from the committed wasm modules if absent.
if [[ ! -s "${REPO_ROOT}/internal/webserver/web/main.wasm" || ! -s "${REPO_ROOT}/internal/webserver/web/e2e.wasm" ]]; then
  echo "==> Building embedded WASM modules"
  (cd "${REPO_ROOT}" && \
    GOOS=js GOARCH=wasm go build -o internal/webserver/web/main.wasm ./cmd/wasmdownloader && \
    GOOS=js GOARCH=wasm go build -o internal/webserver/web/e2e.wasm ./cmd/wasme2e) || {
      echo "WASM build failed" >&2; exit 2; }
fi

BIN="${WORK_BUILD}/gokapi"
echo "==> Building Gokapi binary from ${REPO_ROOT}"
(cd "${REPO_ROOT}" && go build -o "${BIN}" ./cmd/gokapi) || { echo "go build failed" >&2; exit 2; }

LOG="${ARTIFACTS_DIR}/handover-verification.log"
SUMMARY="${ARTIFACTS_DIR}/handover-e2e-summary.json"
echo "==> Running E2E verification (log: ${LOG})"
set +e
python3 -I "${SCRIPT_DIR}/handover_e2e.py" --binary "${BIN}" --summary-out "${SUMMARY}" "$@" 2>&1 | tee "${LOG}"
RC=${PIPESTATUS[0]}
set -e

echo
if [[ ${RC} -eq 0 ]]; then
  echo "Handover E2E verification: PASS (summary: ${SUMMARY})"
else
  echo "Handover E2E verification: FAIL (see ${LOG})" >&2
fi
exit "${RC}"
