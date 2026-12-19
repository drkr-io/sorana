# From a local demo to a call

The [quickstart](quickstart.md) puts three roles on one machine: the daemon, the agent that writes replies and the controller that starts calls. In a deployment, decide who can do each job before connecting real audio.

## Identity and storage

Start with the quickstart YAML, not its temporary directory. Give the daemon a private runtime directory for the socket and persistent storage for its telemetry salt, model cache and any Matrix device. Use absolute paths. Run the daemon as an unprivileged user.

| Setting | What to choose |
| --- | --- |
| `agent` | The name of the principal that receives conversations. |
| `principals[].scopes` | `agent` to converse; `call-control` to attach, detach and update media keys. Only grant both if the same client does both jobs. |
| `socket.path` | A short path accessible to the daemon and local client. Unix identities use a numeric `unix_uid`. For a shared socket, `socket.group` controls filesystem access; it does not replace authentication. |
| `telemetry.salt_file` | A persistent file private to the daemon. Replacing it changes the pseudonyms used in logs. |
| `models.cache_dir` | A directory for verified inference files. With `models.offline: true`, prepopulate the cache before enabling a model. |

For remote agents, use the `remote` listener with mutual TLS 1.3 and an exact client certificate URI SAN. Do not expose a Unix socket through a plaintext TCP proxy. See [trust boundaries](trust-boundaries.md) for what each principal can see.

## Speech providers

Replace the **entire** `providers` section of the demo. This example sends speech and reply text to paid OpenAI endpoints. Set `OPENAI_API_KEY` in the daemon's environment, not in the YAML. Confirm that your account supports the selected models and voice before placing a call.

```yaml
providers:
  asr:
    kind: openai
    base_url: https://api.openai.com/v1
    model: whisper-1
    api_key: {env: OPENAI_API_KEY}
    paid: true
  tts:
    kind: openai
    base_url: https://api.openai.com/v1
    model: tts-1
    voice: alloy
    sample_rate: 24000
    api_key: {env: OPENAI_API_KEY}
    paid: true
```

For self-hosted compatible providers, set each API root, model and voice to match the server. Remove `api_key` only for endpoints that don't require it. Set `paid` according to actual billing. `models.offline` controls model downloads, **not** provider network access.

| Provider | Endpoint and options |
| --- | --- |
| `asr.kind: openai` | HTTP API root for batch transcription. The adapter calls `/audio/transcriptions`. |
| `asr.kind: openai_realtime` | Full WebSocket URL. Set `partials: false` for a server that returns only final transcripts. |
| `tts.kind: openai` | HTTP API root for `/audio/speech`. Select `model` and `voice`. |
| `tts.kind: cartesia` | Full WebSocket URL and `voice`. |

Match `tts.sample_rate` to the provider's PCM output: 16000, 24000 or 48000 Hz. Use HTTPS or WSS for remote providers. List alternatives under the corresponding `failover` key only after reviewing their data handling. Alternatives must be unpaid and have unique provider names. Selection happens at session start, not mid-sentence.

## Connect the media

Changing providers alone does not connect a microphone. Choose a call path:

- **Matrix:** [provision a device](matrix-login.md), allow the intended callers and run an agent that handles incoming rings, such as the [Hermes plugin](https://github.com/drkr-io/sorana-hermes). The adapter handles call membership and media keys.
- **External call controller:** connect the agent, then have an authorised client call `CallControl.Attach` with a LiveKit join descriptor. Keep credentials and key updates on the [call-control service](../proto/sorana/v1), separate from the conversation stream. Detach when the call ends.

## Validate and start

With `sorana` on your `PATH`, run these as the daemon user with the same environment the service will receive:

```sh
sorana config check -config /etc/sorana/config.yaml
sorana config dump -config /etc/sorana/config.yaml
sorana serve -config /etc/sorana/config.yaml
```

`check` validates the configuration and resolves secret references. It does not place a call or verify a provider account. `dump` shows effective defaults with secrets redacted; review paths and identifiers before sharing it. At startup, check the logged data destinations against your expectations.

## First-call checklist

1. Confirm the agent connects before placing a call. A connected agent with no session is idle, not necessarily broken.
2. Speak a short sentence. Check for a committed transcript, then a completed response. A text stream ending does not mean playback has finished.
3. Interrupt a longer reply. Inspect the Delivery estimate before deciding what goes into conversation history.
4. End the call and confirm the session closes. Review usage and health events without recording conversation content.

For the configuration fields, see the [Go schema](../internal/config). For privacy and deployment decisions, read [data flows](trust-boundaries.md) and [operator obligations](eu-ai-act.md).
