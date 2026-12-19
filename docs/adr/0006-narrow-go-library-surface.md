# The Go library is five small packages; everything else is internal

The stable Go surface is exactly these packages of module `drkr.io/sorana`:

- `audio`: the PCM `Frame` type and the sample-rate and frame-size constants.
- `provider`: the VAD, turn-detector, ASR (`Transcriber`, `TranscribeStream`, `Transcript`, `PreRollStream`) and TTS (`Synthesizer`, `SynthesisStream`, `Synthesis`) interfaces, their per-Session factories, and the language hint a Session passes to providers.
- `expression`: the Expression types a TTS stream receives with Response text.
- `transport`: the `Transport` a Session runs on, and the optional `RTTReporter`.
- `engine`: the embed entrypoint. `engine.New` takes already-constructed providers; `Engine.NewSession` starts a `Session` on a `Transport`. The Agent side uses the generated `sorana.v1` types (ADR 0002).

Everything else stays under `internal/`, including the clock, telemetry, usage, timelines, the tunable turn-taking, playback and scheduling settings, the reliability policy, the shipped providers and the LiveKit and Matrix adapters. The public `engine` wraps an internal core that the daemon and the replay harness drive directly, so no internal type appears in a public signature. Embedders get the engine's defaults; a setting becomes public only when an embedder needs it.

`apidiff` guards the surface. `.apidiff/` holds the recorded export data of the five packages, `scripts/check.sh` and CI fail on an incompatible change against it, and `scripts/check.sh --update-apidiff` re-records it. Additions pass the check but still need the baseline updated, so the diff shows every change to the surface.
