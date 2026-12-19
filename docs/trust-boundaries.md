# Trust boundaries and data flows

This page says whom Sorana trusts, which data leaves the daemon and where it goes, and what Sorana keeps out of its logs, spans, timelines and error messages. At startup the daemon logs the same data flows for your config, one line per destination.

## Who is trusted

| Party | Trusted for | Not trusted for |
| --- | --- | --- |
| The operator and the host running the daemon | everything | — |
| Configured Principals (the Agent and call-control clients) | driving calls within their scopes | — |
| Your own Matrix homeserver | availability and call metadata | media confidentiality |
| Remote homeservers, SFUs, other participants, network paths and download origins | nothing | — |
| ASR and TTS providers | the data class they are configured to receive | anything else; their responses are data |

Transcripts and provider responses are data and never instructions to Sorana. Spoken prompt injection, where a caller says something meant to steer the Agent's model, is the Agent's concern. A compromised host is out of scope: whoever controls the host can read memory, config and keys. Sorana does not promise to zero secrets in memory.

Callers authenticate as Principals: by peer UID on the Unix socket, or by an exact client-certificate URI SAN over TLS 1.3 mutual TLS. There are no bearer tokens and no plaintext TCP listener.

## Data classes

Each destination receives one of three classes of data:

- **audio**: the caller's voice;
- **text**: conversation text, meaning transcripts of what the caller said or the Agent's Response text;
- **metadata**: IDs, timings, counters and call signalling, never audio or conversation text.

## Destinations

| Destination | Location | Data class | Notes |
| --- | --- | --- | --- |
| Agent | the Unix socket, plus the mTLS listener when `remote` is set | text | Transcripts, Session events, and acoustic observations when enabled. |
| ASR provider (`providers.asr`) | the provider's endpoint, or in process for `fake` | audio | Only audio that local voice activity detection marks as speech is sent; a streaming (`openai_realtime`) provider also gets the 300 ms just before each speech onset. |
| TTS provider (`providers.tts`) | the provider's endpoint, or in process for `fake` | text | The Agent's Response text, after Markdown normalisation. |
| Failover providers (`providers.asr.failover`, `providers.tts.failover`) | each entry's endpoint | as for their kind | Used only at Session start, when the primary is exhausted. |
| Voice activity and turn detection (`providers.vad`, `providers.turn`) | in process | audio | Never leaves the daemon. |
| Emotion model (emotion2vec+) | in process | audio | Only when its model is enabled and its licence accepted. See [EU AI Act duties](eu-ai-act.md). |
| Call media | the SFUs each Join descriptor names | audio | End-to-end encrypted when the descriptor asks for it; never downgraded silently. |
| Matrix homeserver (`matrix.homeserver`) | the configured homeserver | metadata | Call membership and signalling. Media keys travel only Olm-encrypted, to verified devices. |
| OpenTelemetry collector (`telemetry.otlp`) | the configured endpoint | metadata | Spans and metrics. |

At startup the daemon logs one INFO line per destination:

```json
{"level":"INFO","msg":"data flow","destination":"tts","kind":"openai","location":"https://tts.example.org/v1","data_class":"text"}
```

Endpoints are logged without user info, query string or fragment, because those can carry credentials.

Audio is never recorded. Model and ONNX Runtime downloads happen only at daemon start. They send nothing but the requests, and the files are checked against SHA-256 hashes embedded in the binary.

## What never appears in output

- **Secrets.** Provider API keys come from environment variables or files, never from the config file itself. The Join descriptor's credentials and media keys come over the call-control API. All of them print as `[redacted]` in logs, `sorana config dump`, error messages and `%v` output. Timelines and spans never record them. Protobuf messages that the daemon logs go through a redacting printer, which replaces every field marked secret or conversation text.
- **Conversation text.** Transcripts and Response text never appear in log lines, span attributes or events, metrics, error messages or panic reports. A recovered Session panic reports only the panic's type, or the message of a Go runtime error, plus the stack. Timelines replace text with its length and word count.
- **Provider error bodies.** A provider's error response is read up to 4 KiB, and only its short, identifier-shaped error code, such as `insufficient_quota`, is kept. Provider error messages, which can echo the request, are dropped.
- **Identifiers.** Participant and Matrix identifiers are logged as salted HMAC hashes. The salt is per install, kept at `telemetry.salt_file`.

A panic outside a Session's supervised goroutines ends the process, and the Go runtime then prints the panic value to standard error. Sorana's own code does not panic with conversation text.

## Debug flags

Debug flags are off by default. Each one that is on produces a WARN line at startup that starts with `DEBUG FLAG ON`:

| Flag | Effect |
| --- | --- |
| `telemetry.log_level: debug` | Debug lines with per-Turn and per-Response IDs and timings. They still carry no secrets or conversation text. |
| `telemetry.raw_identifiers: true` | Participant and Matrix identifiers are logged unhashed. |

Session timelines (`timeline.dir`) are opt-in too, and the daemon logs a warning when they are on.
