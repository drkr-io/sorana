# Engine, clients and the Hermes integration live in separate repositories

The `drkr-io` GitHub organization holds four repositories, under `github.com/drkr-io`:

- **`sorana`**: the engine and daemon, module `drkr.io/sorana`. It also holds the source of truth for the `sorana.v1` proto, under `proto/sorana/v1`. The generated Go code is a nested module, `drkr.io/sorana/api`, which depends only on protobuf and gRPC. Agent clients import it without pulling in the engine's media, Matrix and inference dependencies.
- **`sorana-client-go`**: module `drkr.io/sorana-client-go`. It is the reference agent-side client and includes an echo-agent example. It provides:
  - connection setup over the Unix socket or mTLS;
  - feature negotiation in hello;
  - routing incoming messages to the right Session;
  - resume with `last_seq`;
  - a Response writer that tracks code-point offsets;
  - a CallControl client.
- **`sorana-client-python`**: package `sorana-client` (`import sorana_client`). It is an asyncio client with the same behaviour as the Go client. Its stubs are generated with buf from a tagged `sorana` revision, never hand-copied.
- **`sorana-hermes`**: the thin Hermes Agent integration, built on `sorana-client-python`.

The engine's own tests drive it through the generated stubs and a minimal internal test agent. They do not depend on either client repository, so a protocol change never needs a release that spans repositories before the engine's tests can run. Each client and integration repository is versioned on its own with SemVer and declares the `sorana.v1` feature flags it supports.

We chose this over a monorepo because agent authors should depend only on a small client, and because Python packaging and the Hermes plugin have their own release cadence. The cost is that the clients have to keep up with changes to the proto.
