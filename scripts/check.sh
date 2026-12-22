#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

MODE="${1:---all}"

run_guardrails() {
  echo "==> [1/4] Architecture, zero-WebView, security & hygiene guardrails"

  unformatted="$(gofmt -l . || true)"
  if [ -n "$unformatted" ]; then
    echo "ERROR: unformatted Go files detected (run gofmt -w .):" >&2
    echo "$unformatted" >&2
    exit 1
  fi

  if [ -d "internal/nativeui" ] || [ -d "builtin-plugins" ]; then
    if grep -rnE "Phase [0-9]|ADR-|Milestone|milestone|Pop to Root|AI-Slop|Keel" internal/nativeui/ builtin-plugins/ --exclude="*_test.go" >/dev/null 2>&1; then
      echo "ERROR: internal development jargon found in user-facing UI/plugin files:" >&2
      grep -rnE "Phase [0-9]|ADR-|Milestone|milestone|Pop to Root|AI-Slop|Keel" internal/nativeui/ builtin-plugins/ --exclude="*_test.go" >&2
      exit 1
    fi
  fi

  if grep -rnE "mygo\.SetFrontend|ui\.WebView|PageOptions|Untrusted:\s*true|ui/video" internal/ main.go --exclude="*_test.go" >/dev/null 2>&1; then
    echo "ERROR: WebView or legacy video-for-audio usage detected; Latch must remain 100% pure MyGo Native UI + pure-Go mygo/audio:" >&2
    grep -rnE "mygo\.SetFrontend|ui\.WebView|PageOptions|Untrusted:\s*true|ui/video" internal/ main.go --exclude="*_test.go" >&2
    exit 1
  fi

  if [ -d "frontend" ] || [ -d ".artideck" ]; then
    echo "ERROR: obsolete frontend/ or .artideck/ directory exists in zero-WebView repository" >&2
    exit 1
  fi

  if ! grep -q '"webview":[[:space:]]*false' mygo.json; then
    echo "ERROR: mygo.json must explicitly set linux.webview = false" >&2
    exit 1
  fi

  if grep -rn 'import "C"' internal/ main.go >/dev/null 2>&1; then
    echo "ERROR: CGO import detected; Latch must remain pure Go (CGO_ENABLED=0)" >&2
    exit 1
  fi

  if grep -rnE "http\.DefaultClient|http\.DefaultTransport|http\.(Get|Post|Head)\(|&http\.Client|&http\.Transport" internal/ main.go --exclude="*_test.go" | grep -v "^internal/netutil/" >/dev/null 2>&1; then
    echo "ERROR: raw HTTP client/transport used outside internal/netutil:" >&2
    grep -rnE "http\.DefaultClient|http\.DefaultTransport|http\.(Get|Post|Head)\(|&http\.Client|&http\.Transport" internal/ main.go --exclude="*_test.go" | grep -v "^internal/netutil/" >&2
    exit 1
  fi

  if grep -rnE "exec\.Command" internal/ main.go --exclude="*_test.go" | grep -v "^internal/osopen/" >/dev/null 2>&1; then
    echo "ERROR: raw exec.Command used outside internal/osopen:" >&2
    grep -rnE "exec\.Command" internal/ main.go --exclude="*_test.go" | grep -v "^internal/osopen/" >&2
    exit 1
  fi

  if grep -rniE 'cmd(\.exe)?",[[:space:]]*"/c"' internal/ main.go --exclude="*_test.go" >/dev/null 2>&1; then
    echo "ERROR: unsafe Windows cmd /c invocation detected:" >&2
    grep -rniE 'cmd(\.exe)?",[[:space:]]*"/c"' internal/ main.go --exclude="*_test.go" >&2
    exit 1
  fi

  if grep -rnE 'Access-Control-Allow-Origin.*\*' internal/ main.go --exclude="*_test.go" >/dev/null 2>&1; then
    echo "ERROR: wildcard CORS header detected:" >&2
    grep -rnE 'Access-Control-Allow-Origin.*\*' internal/ main.go --exclude="*_test.go" >&2
    exit 1
  fi

  if grep -rniE "(INSERT|UPDATE|REPLACE)[[:space:]].*settings" internal/ main.go --exclude="*_test.go" | grep -v "^internal/store/" >/dev/null 2>&1; then
    echo "ERROR: direct SQL mutation of settings table outside internal/store:" >&2
    grep -rniE "(INSERT|UPDATE|REPLACE)[[:space:]].*settings" internal/ main.go --exclude="*_test.go" | grep -v "^internal/store/" >&2
    exit 1
  fi
}

run_vet() {
  echo "==> [2/4] Cross-platform Go vet & MyGo UI reactive vet (darwin/arm64 + windows/amd64 + linux/amd64)"
  GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go vet ./...
  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go vet ./...
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go vet ./...
  go tool mygo vet
}

run_tests() {
  echo "==> [3/4] Go unit, fuzz-corpus & Native UI headless E2E simulation tests (with race detector)"
  go test -race -count=1 ./...
}

run_builds() {
  echo "==> [4/4] Cross-platform pure-Go builds (darwin/arm64 + darwin/amd64 + windows/amd64 + linux/amd64)"
  mkdir -p build
  CGO_ENABLED=0 go build -trimpath -o build/latch .
  GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o build/latch-darwin-arm64 .
  GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o build/latch-darwin-amd64 .
  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -H=windowsgui" -o build/latch-windows-amd64.exe .
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o build/latch-linux-amd64 .
}

case "$MODE" in
  --guardrails) run_guardrails ;;
  --vet)        run_vet ;;
  --test)       run_tests ;;
  --build)      run_builds ;;
  --all)
    run_guardrails
    run_vet
    run_tests
    run_builds
    echo "ALL CHECKS PASSED"
    ;;
  *)
    echo "Usage: $0 [--all|--guardrails|--vet|--test|--build]" >&2
    exit 2
    ;;
esac
