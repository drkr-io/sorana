#!/usr/bin/env bash
# Builds the release artefacts into dist/ and the per-target staging
# directories, which the image build reuses, into build/.
#
# Usage: VERSION=v1.2.3 scripts/dist.sh
#
# Per target: a cgo-free sorana binary, built with -trimpath, packed with
# LICENSE, README.md and THIRD_PARTY_LICENSES into a tar.gz, plus a
# CycloneDX SBOM. Finally SHA256SUMS over every artefact.
set -euo pipefail

cd "$(dirname "$0")/.."

: "${VERSION:=dev-$(git rev-parse --short HEAD)}"
: "${TARGETS:=darwin/arm64 linux/amd64 linux/arm64}"
# Archive timestamps follow the commit, so archives are reproducible.
: "${SOURCE_DATE_EPOCH:=$(git log -1 --format=%ct)}"
export CGO_ENABLED=0 SOURCE_DATE_EPOCH

rm -rf dist build
mkdir -p dist build/tools

# The tools read GOOS and GOARCH to pick the target's dependencies, so they
# are built for the host first rather than run with `go run`. go-licenses is
# pinned to the same version as GO_LICENSES in .github/workflows/check.yml.
export GOBIN="$PWD/build/tools"
go install github.com/google/go-licenses/v2@v2.0.1
go install github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0

for target in $TARGETS; do
  os=${target%/*}
  arch=${target#*/}
  name="sorana_${VERSION}_${os}_${arch}"
  stage="build/${os}_${arch}"
  echo "==> $name"
  mkdir -p "$stage"

  GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X main.version=$VERSION" \
    -o "$stage/sorana" ./cmd/sorana

  GOOS=$os GOARCH=$arch build/tools/go-licenses report ./cmd/sorana \
    --ignore drkr.io/sorana \
    --template scripts/third_party_licenses.tmpl \
    >"$stage/THIRD_PARTY_LICENSES"

  GOOS=$os GOARCH=$arch build/tools/cyclonedx-gomod app -json -licenses \
    -main cmd/sorana -output "dist/$name.cdx.json" .

  cp LICENSE README.md "$stage/"
  tar --sort=name --owner=0 --group=0 --numeric-owner \
    --mtime="@$SOURCE_DATE_EPOCH" \
    --transform "s,^,$name/," \
    -C "$stage" -cf - sorana LICENSE README.md THIRD_PARTY_LICENSES |
    gzip -9n >"dist/$name.tar.gz"
done

(cd dist && sha256sum *.tar.gz *.cdx.json >SHA256SUMS)
cat dist/SHA256SUMS
