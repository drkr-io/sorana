# Your first local call

Run the real Sorana daemon and an echo agent with simulated audio. No API keys, microphone, Matrix account or LiveKit server. The first build needs internet access for dependencies. The call itself stays on your machine.

Use Linux or macOS with Git and Go 1.27.4 or newer. Start in the directory **containing** your `sorana` checkout. If you just ran the [README example](../README.md#try-it-locally), run `cd ..` first. Choose one path.

## Go · run a complete call

```sh
git clone https://github.com/drkr-io/sorana-client-go.git
cd sorana-client-go
go test -v -count=1 -run '^TestEchoConverses$' ./examples/echo
```

The test builds both programs, starts the daemon, attaches a synthetic caller and waits for two completed replies. `PASS` means the agent answered both “hi” and “yes” and the test detached the call. It shuts down both processes for you.

[Read the echo agent](https://github.com/drkr-io/sorana-client-go/blob/main/examples/echo/main.go) or continue with the [Go client](https://github.com/drkr-io/sorana-client-go).

## Python · watch the events

This path uses [uv](https://docs.astral.sh/uv/) and Python 3.11 or newer. Use two terminals on the same machine, signed in as the same Unix user.

### 1. Start the daemon

In terminal A, build the binary and create a private temporary directory. The shell fills in your numeric user ID and the directory paths.

```sh
cd sorana
demo=$(mktemp -d /tmp/sorana.XXXXXXXX)
CGO_ENABLED=0 go build -o "$demo/sorana" ./cmd/sorana
cat > "$demo/config.yaml" <<EOF
socket: {path: "$demo/run/agent.sock"}
agent: echo
principals:
  - {name: echo, unix_uid: $(id -u), scopes: [agent, call-control]}
providers:
  asr: {kind: fake, script: ["hello Sorana"]}
  tts: {kind: fake, sample_rate: 48000}
models: {cache_dir: "$demo/models", offline: true}
telemetry: {salt_file: "$demo/log-salt"}
EOF
"$demo/sorana" config check -config "$demo/config.yaml"
printf 'Copy into terminal B: demo=%s\n' "$demo"
"$demo/sorana" serve -config "$demo/config.yaml"
```

Leave the daemon running. The `agent` scope lets the example answer; `call-control` lets it start its own call. A deployed agent does not need both if a separate controller starts calls.

### 2. Attach the caller

In terminal B, **paste the `demo=…` assignment printed by terminal A**. From the directory containing `sorana`, run:

```sh
git clone https://github.com/drkr-io/sorana-client-python.git
cd sorana-client-python
uv run --locked python examples/echo.py --socket "$demo/run/agent.sock" --attach-fake
```

Look for `connected` and `attached`, then a committed `turn_transcript` containing `hello Sorana`. The agent streams those words back. Watch the response state reach `RESPONSE_STATE_KIND_COMPLETED`. You won't hear sound: the fake transport consumes the audio frames.

> The Python example prints message payloads, including conversation text. Use synthetic input here. Do not send its output to production logs.

### 3. Change the conversation

Stop the agent with Ctrl-C, then stop the daemon. In terminal A, edit `"$demo/config.yaml"` and replace `script: ["hello Sorana"]` with `script: ["hi", "yes"]`. Restart `serve` with the same config and rerun the `uv run` command in terminal B. Each entry supplies one utterance.

When finished, stop both processes. The binary, config and telemetry salt are in the temporary directory printed by terminal A. Remove that directory when you no longer need it.

## If the call stalls

| Symptom | Check |
| --- | --- |
| Go cannot find `../sorana/api` | Keep `sorana` and `sorana-client-go` side by side, with those exact names. |
| No `connected` event | Check terminal A for startup errors. In B, `test -S "$demo/run/agent.sock"` should succeed. |
| Permission denied | Run both terminals as the UID in `principals`. Do not loosen socket permissions. |
| Connected but no transcript | Include `--attach-fake` and a nonempty `providers.asr.script`. Connecting an agent alone does not start a call. |

Next: [configure real speech and media](operators.md) · [build a Python agent](https://github.com/drkr-io/sorana-client-python) · [back to Sorana](../README.md)
