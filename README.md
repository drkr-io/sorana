# Sorana

**Give your text agent a voice.** Sorana is a self-hosted Go engine for real-time, interruptible conversations. Your agent keeps its model, tools, memory and personality.

[Quickstart](docs/quickstart.md) · [Go client](https://github.com/drkr-io/sorana-client-go) · [Python client](https://github.com/drkr-io/sorana-client-python) · [Hermes plugin](https://github.com/drkr-io/sorana-hermes)

> **Pre-alpha** · Build from source. The protocol and configuration may change before the first release.

## When someone interrupts

Imagine your agent says “The train leaves at nine from platform four.” The caller cuts in after “nine”. If the agent stores its entire answer as spoken, it may assume the caller knows the platform.

Sorana listens during playback, handles the interruption and sends a **Delivery** report. The agent gets the estimated heard prefix, the remaining text and a confidence level. It can use that distinction when choosing what to say next. This is a playback estimate, not proof of what reached the listener.

```mermaid
sequenceDiagram
    participant C as Caller
    participant S as Sorana
    participant A as Your agent
    C->>S: Speech
    S->>A: Committed transcript
    A-->>S: Stream response text
    S-->>C: Play speech
    C->>S: Interrupt
    S->>A: Interruption and delivery estimate
```

## Try it locally

With Git and Go 1.27.4 or newer, run the [embedded example](engine/example_test.go). It simulates a caller, delivers a transcript and checks that the engine publishes reply audio. No microphone, provider account or model download is needed.

```sh
git clone https://github.com/drkr-io/sorana.git
cd sorana
go test -count=1 -v -run '^Example$' ./engine
```

Look for `PASS`. To see a separate agent talk to the daemon over gRPC, follow the **[local echo call](docs/quickstart.md)**.

## Choose an integration

| If you want to… | Start here |
| --- | --- |
| Connect an existing agent | [Go](https://github.com/drkr-io/sorana-client-go) or [Python asyncio](https://github.com/drkr-io/sorana-client-python) |
| Take Matrix calls with Hermes | [Hermes plugin](https://github.com/drkr-io/sorana-hermes) and [Matrix device setup](docs/matrix-login.md) |
| Use another language | Generate a gRPC client from [sorana.v1](proto/sorana/v1) |
| Run everything in one Go process | [Embed the engine](engine/example_test.go) with your own [providers](provider) and [transport](transport) |

The daemon serves one authenticated, bidirectional `Agent.Connect` stream for multiple sessions. A separate `CallControl` service attaches and detaches calls. Use a Unix socket locally or mutual TLS for a remote agent.

## Run real calls

- **Speech:** choose OpenAI-compatible transcription and synthesis, Realtime transcription or Cartesia synthesis. [Configure providers](docs/operators.md#speech-providers) and check where audio and text go before connecting callers.
- **Media:** LiveKit carries audio. The optional [Matrix adapter](docs/matrix-login.md) uses its own device and keeps Matrix call media end-to-end encrypted. Sorana is an endpoint: external speech providers still receive the data they process.
- **Operations:** [Validate the configuration](docs/operators.md), review [trust boundaries](docs/trust-boundaries.md) and check the [EU AI Act operator guide](docs/eu-ai-act.md). See [macOS installation](docs/install-macos.md) for Apple silicon release archives.

## Explore the engine

Run `go run ./cmd/sorana bench -duration 0` to replay the scripted scenarios without contacting providers. The report separates engine time from simulated speech and agent delays. It does **not** predict your network or provider latency.

[Glossary](GLOSSARY.md) · [Architecture decisions](docs/adr) · [Contributing](CONTRIBUTING.md) · [Report a vulnerability](SECURITY.md)

Sorana is licensed under [Apache-2.0](LICENSE). Downloadable models have [separate licences](internal/models/manifest.json).
