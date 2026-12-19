# Contributing to Sorana

Start with the [local call](docs/quickstart.md). For a bug, open an [issue](https://github.com/drkr-io/sorana/issues) with the revision, operating system, expected result and a minimal reproduction. Replace real speech with a short script. Keep credentials, Matrix IDs, recordings and customer transcripts out of issues and fixtures. Follow [SECURITY.md](SECURITY.md) for vulnerabilities.

## Find the right boundary

| Change | Start here |
| --- | --- |
| Turn timing, interruptions or playback | [Session controller](internal/session) and [deterministic replay](internal/testsupport/replay) |
| Speech integration | [Provider contracts](provider) and [adapters](internal/provider) |
| Agent messages | [Protocol source](proto/sorana/v1) and [generated Go module](api) |
| Daemon flags or configuration | [CLI](cmd/sorana), [schema](internal/config) and [operator guide](docs/operators.md) |

Use the [glossary](GLOSSARY.md) for shared terms and check the [architecture decisions](docs/adr) before proposing a new public interface. For a change spanning repositories, link the client and engine pull requests and explain the upgrade order.

## Work locally

Use Go 1.27.4 or newer. The check script needs Bash and a C compiler for the race detector. Run focused tests as you work, then the repository checks from the root:

```sh
go test ./engine
scripts/check.sh --quick
scripts/check.sh
```

The quick path builds, vets, lints and tests. The full path also checks replay determinism, Go API compatibility, dependency licences and generated code. The scripts fetch pinned tools. Keep ordinary tests independent of paid providers, live homeservers and local model files.

For a timing bug, add a replay scenario that shows the event order before and after the fix. For a provider change, exercise the adapter against a local test server. In the pull request, describe the user-visible difference and include the exact checks you ran.

## Changing the protocol

Edit `.proto` files, not generated Go. Prefer additive changes and preserve existing field numbers. From the repository root:

```sh
go run github.com/bufbuild/buf/cmd/buf@v1.76.0 lint
go run github.com/bufbuild/buf/cmd/buf@v1.76.0 generate
(cd api && go test ./...)
```

Include the regenerated files. Coordinate any necessary [Python stub update](https://github.com/drkr-io/sorana-client-python) against an accessible engine commit.

For the [public Go packages](docs/adr/0006-narrow-go-library-surface.md), run `scripts/check.sh --apidiff` from a full clone. If you cloned with `--depth`, run `git fetch --unshallow` first. After an API change lands, advance `API_BASE` in the script to the reviewed commit on `main`. Never commit compiler exports.
