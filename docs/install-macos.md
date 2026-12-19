# Installing on macOS

For a source checkout, follow the [quickstart](quickstart.md). These instructions apply to Apple silicon (`darwin_arm64`) when a tagged release is available. The archive has a Sigstore signature over its checksums, but the executable is not signed or notarised by Apple.

## 1. Download and verify

From the [release page](https://github.com/drkr-io/sorana/releases), download the Apple silicon archive, `SHA256SUMS` and `SHA256SUMS.sigstore.json` into one directory. In that directory, set `tag` to the exact release tag and verify the checksum list with [cosign](https://docs.sigstore.dev/cosign/system_config/installation/):

```sh
tag=v1.0.0  # example; use the tag you downloaded
archive="sorana_${tag}_darwin_arm64.tar.gz"
cosign verify-blob \
  --bundle SHA256SUMS.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity "https://github.com/drkr-io/sorana/.github/workflows/release.yml@refs/tags/$tag" \
  SHA256SUMS
```

Only after successful signature verification, check the archive itself:

```sh
awk -v file="$archive" '$2 == file' SHA256SUMS | shasum -a 256 -c -
```

Stop unless your archive is listed with `OK`.

## 2. Unpack and remove the quarantine attribute

Browsers mark downloaded files with the `com.apple.quarantine` extended attribute, and Gatekeeper refuses to run an unsigned binary that carries it ("cannot be opened because the developer cannot be verified"). Archives fetched with `curl` are not marked.

```sh
tar -xzf "$archive"
cd "sorana_${tag}_darwin_arm64"
if xattr -p com.apple.quarantine sorana >/dev/null 2>&1; then
  xattr -d com.apple.quarantine sorana
fi
./sorana version
```

`xattr -d` removes the attribute from this one file. Only remove it from a binary whose checksum and signature you verified in step 1. Alternatively, run the binary once, then allow it under System Settings → Privacy & Security → "Open Anyway".

Move `sorana` to a directory on your `PATH`, such as `/usr/local/bin`. If the ONNX Runtime library or models are downloaded later by `sorana models fetch` or at daemon start, they do not need this step: Sorana fetches them itself, not through a browser, and checks each file against the SHA-256 hash embedded in the binary.
