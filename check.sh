#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")" && pwd)"
cd "$ROOT"

fix="${1:-}"

echo "==> build static binary"
CGO_ENABLED=0 go build ./...

echo "==> vet"
go vet ./...

echo "==> imports and formatting"
if [[ "$fix" == "--fix" ]]; then
  goimports -w cmd design internal
else
  unformatted="$(goimports -l cmd design internal)"
  if [[ -n "$unformatted" ]]; then
    printf '%s\n' "$unformatted"
    exit 1
  fi
fi

echo "==> module tidy drift"
go mod tidy -diff

echo "==> golangci-lint"
if [[ "$fix" == "--fix" ]]; then
  golangci-lint run --fix
else
  golangci-lint run
fi

echo "==> dead code"
dead_output="$(deadcode -test ./...)"
if [[ -n "$dead_output" ]]; then
  printf '%s\n' "$dead_output"
  exit 1
fi

echo "==> duplication"
dupl_output="$(find ./cmd ./design ./internal -name '*.go' ! -name '*_test.go' -print | dupl -plumbing -threshold 75 -files)"
if [[ -n "$dupl_output" ]]; then
  printf '%s\n' "$dupl_output"
  exit 1
fi

echo "==> race tests"
go test -race -count=1 -timeout=120s ./...

echo "All quality gates passed."
