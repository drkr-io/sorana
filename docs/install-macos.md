# Installing on macOS

Sorana ships one macOS build, for Apple silicon (`darwin_arm64`). In v1 the binary is not signed or notarised by Apple, so Gatekeeper blocks it when it was downloaded with a browser. Verify the download, then remove the quarantine attribute.

## 1. Download and verify

From the [release page](https://github.com/drkr-io/sorana/releases), download the archive, `SHA256SUMS` and `SHA256SUMS.sigstore.json` into one directory:

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing
```

The line for `sorana_<version>_darwin_arm64.tar.gz` must say `OK`. Then check that the checksums were signed by the release workflow for that tag, using [cosign](https://docs.sigstore.dev/cosign/system_config/installation/), with `<version>` being the release tag such as `v1.0.0`:

```sh
cosign verify-blob \
  --bundle SHA256SUMS.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity https://github.com/drkr-io/sorana/.github/workflows/release.yml@refs/tags/<version> \
  SHA256SUMS
```

The release notes repeat this command with the tag filled in.

## 2. Unpack and remove the quarantine attribute

Browsers mark downloaded files with the `com.apple.quarantine` extended attribute, and Gatekeeper refuses to run an unsigned binary that carries it ("cannot be opened because the developer cannot be verified"). Archives fetched with `curl` are not marked.

```sh
tar -xzf sorana_<version>_darwin_arm64.tar.gz
cd sorana_<version>_darwin_arm64
xattr -d com.apple.quarantine sorana 2>/dev/null || true
./sorana version
```

`xattr -d` removes the attribute from this one file. Only remove it from a binary whose checksum and signature you verified in step 1. Alternatively, run the binary once, then allow it under System Settings → Privacy & Security → "Open Anyway".

Move `sorana` to a directory on your `PATH`, such as `/usr/local/bin`. If the ONNX Runtime library or models are downloaded later by `sorana models fetch` or at daemon start, they do not need this step: Sorana fetches them itself, not through a browser, and checks each file against the SHA-256 hash embedded in the binary.
