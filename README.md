# Sorana

Sorana is an open-source real-time conversational voice engine written in Go. It gives an external text agent natural, interruptible, full-duplex voice conversations, while the agent keeps its own LLM, memory, tools and personality.

The agent connects over one authenticated bidirectional gRPC stream with a versioned Protobuf contract (`sorana.v1`). It receives Turn and Session events, streams back Response text, and gets a Delivery report saying what the user actually heard. Sorana owns the real-time voice side: media transport, voice activity and turn detection, interruption, playback, ASR and TTS, Session lifecycle and usage accounting. LiveKit is the first transport, and Matrix calls keep their end-to-end media encryption. Sorana ships as a standalone daemon and an embeddable library built on the same engine.

**Status: pre-alpha.** Nothing here is usable yet, and the protocol may change until the first release.

## Layout

- `proto/sorana/v1`: the `sorana.v1` Protobuf contract, the source of truth.
- `api`: the generated Go code, as the separate module `drkr.io/sorana/api`. It depends only on protobuf and gRPC, so agent clients can import it on its own.
- `cmd/sorana`: the daemon.

Terms follow [GLOSSARY.md](GLOSSARY.md); decisions are recorded in [docs/adr](docs/adr).

## Operator documentation

- [Trust boundaries and data flows](docs/trust-boundaries.md)
- [EU AI Act duties for operators](docs/eu-ai-act.md)
- [Installing on macOS](docs/install-macos.md)
- [Provisioning the Matrix device](docs/matrix-login.md)

## Development

Tools run through `go run` at pinned versions, so only Go is needed. The versions are listed in `.github/workflows/check.yml` and `buf.gen.yaml`.

```sh
go build ./... && go test ./...
go run github.com/bufbuild/buf/cmd/buf@v1.76.0 lint
go run github.com/bufbuild/buf/cmd/buf@v1.76.0 generate   # regenerate api/ after editing proto/
```

## License

Apache-2.0; see [LICENSE](LICENSE).
