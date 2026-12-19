#!/usr/bin/env bash
# Local equivalent of the CI check stage. Run before every push:
#   scripts/check.sh          full checks (200 replays per scenario under -race)
#   scripts/check.sh --quick  build, vet, tests and lint only
#   scripts/check.sh --apidiff
#                             only the public Go API compatibility check (CI)
set -euo pipefail
cd "$(dirname "$0")/.."

# Keep these pins in step with .github/workflows/check.yml.
BUF="go run github.com/bufbuild/buf/cmd/buf@v1.76.0"
GOLANGCI_LINT="go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0"
GO_LICENSES="go run github.com/google/go-licenses/v2@v2.0.1"
APIDIFF="go run golang.org/x/exp/cmd/apidiff@v0.0.0-20261218190411-d2ce13eaf1d9"

# Compare against reviewed source, not machine-specific compiler exports (ADR 0006).
API_BASE=4b730e54431b766c04db7cabe075d71eb00cdeac
API_PKGS="audio engine expression provider transport"

quick=false
[[ "${1:-}" == "--quick" ]] && quick=true

step() { printf '\n== %s\n' "$*"; }

apidiff_check() (
  step "public API compatibility against $API_BASE"
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  git archive "$API_BASE" | tar -x -C "$tmp"
  for p in $API_PKGS; do
    (cd "$tmp" && GOFLAGS="${GOFLAGS:+$GOFLAGS }-trimpath" $APIDIFF -w "$tmp/$p.export" "drkr.io/sorana/$p")
    out=$($APIDIFF -incompatible "$tmp/$p.export" "drkr.io/sorana/$p")
    if [[ -n "$out" ]]; then
      printf 'incompatible API change in drkr.io/sorana/%s:\n%s\n' "$p" "$out" >&2
      exit 1
    fi
  done
)

if [[ "${1:-}" == "--apidiff" ]]; then
  apidiff_check
  exit 0
fi

for mod in . api; do
  step "build and vet ($mod)"
  (cd "$mod" && CGO_ENABLED=0 go build ./... && go vet ./... && CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go vet ./...)
  step "lint ($mod)"
  (cd "$mod" && $GOLANGCI_LINT run ./...)
done

step "tests under -race"
CGO_ENABLED=1 go test -race -count=1 ./...
(cd api && go test -count=1 ./...)

# The race run links the cgo SQLite through mautrix's cryptohelper; prove the
# release build's pure-Go crypto store (modernc, goolm) on its own.
step "Matrix crypto store without cgo"
CGO_ENABLED=0 go test -count=1 ./internal/matrix/...

$quick && { step "quick checks passed"; exit 0; }

# 200 runs per scenario locally keeps this step to about a minute and a half;
# release pipelines run the full 1,000 (SORANA_REPLAY_RUNS=1000 to match).
step "replay determinism (${SORANA_REPLAY_RUNS:=200} runs under -race)"
CGO_ENABLED=1 SORANA_REPLAY_RUNS=$SORANA_REPLAY_RUNS \
  go test -race -count=1 -run 'TestDeterminism' ./internal/testsupport/replay/

apidiff_check

step "licences"
for mod in . api; do
  (cd "$mod" && $GO_LICENSES check ./... --disallowed_types=forbidden,restricted,unknown)
done

step "buf lint and generated-code drift"
$BUF lint
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
$BUF generate --output "$tmp"
diff -r "$tmp/api/sorana" api/sorana

if tag=$(git describe --tags --abbrev=0 2>/dev/null); then
  step "buf breaking against $tag"
  $BUF breaking --against ".git#tag=$tag"
fi

step "all checks passed"
