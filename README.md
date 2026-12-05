# duckapi

<p align="center">
  <b>An OpenAI-compatible API for Duck.ai — one Go binary. No Node, no Python, no browser.</b>
</p>

<p align="center">
  <img src="docs/dashboard.png" alt="duckapi terminal dashboard" width="860">
</p>

Point any OpenAI client at duckapi and chat with the models Duck.ai offers — GPT, Claude, Mistral and more — through one local gateway with a live terminal dashboard.

## Features

- **OpenAI-compatible API** — `POST /v1/chat/completions` and `GET /v1/models`, shaped after the OpenAI API reference, so existing OpenAI code and tools work unchanged
- **Streaming** — live token streaming, including usage chunks with `stream_options.include_usage`
- **Tool calling** — `tools` and `tool_choice` (auto, none, required, forced), with full tool-result round trips
- **Live model list** — models are read from Duck.ai at runtime, never hardcoded
- **Terminal dashboard** — live request log, success / failure / tool-call counters and average latency; plain log output when not in a terminal
- **Runs anywhere** — a single static binary for Linux, Windows and macOS, amd64 and arm64 (Termux included); the anti-bot challenge is solved by an embedded JavaScript engine, the transport uses a Chrome TLS fingerprint
- **Resilient** — automatic retry with a fresh challenge on transient upstream failures, OpenAI-shaped errors, optional Bearer API-key auth

## How to use

Download the binary for your device from [Releases](https://github.com/Vauth/duckapi/releases), then run it:

```bash
./duckapi-linux-amd64
```

Chat with it using any OpenAI client:

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="anything")

reply = client.chat.completions.create(
    model="gpt-6-luna",
    messages=[{"role": "user", "content": "Hello!"}],
)
print(reply.choices[0].message.content)
```

### Options

```
duckapi [--host 127.0.0.1] [--port 8080] [--model gpt-6-luna]
        [--proxy URL] [--api-key KEY] [--no-tui]
```

| Flag | What it does |
|---|---|
| `--host` | Listen host (default `127.0.0.1`) |
| `--port` | Listen port (default `8080`) |
| `--model` | Default model when a request doesn't name one |
| `--proxy` | Proxy for all upstream requests (`http`, `https`, `socks5`); `HTTPS_PROXY` / `HTTP_PROXY` are honoured when unset |
| `--api-key` | Require `Authorization: Bearer <key>` from clients |
| `--no-tui` | Disable the dashboard and log to stdout |

In the dashboard: `q` quits, `c` clears the log.

## Notes

- **Tool calling is emulated at the gateway.** The upstream endpoint doesn't accept tool definitions, so duckapi describes the tools to the model with an exact JSON reply contract and converts a conforming reply into OpenAI `tool_calls`, with one corrective retry if the model first declines. Strong instruction-following models work best.
- **Token usage is estimated** from the text — the upstream service doesn't report token counts.
- Sampling parameters (`temperature`, `top_p`, …) are accepted per the OpenAI schema; the upstream service doesn't expose them, so they don't change generation.
- Image and file content parts are rejected with a clear `400` — upstream is text-only through this protocol.

## Build from source

```bash
make build   # host binary into dist/
make cross   # all platforms into dist/
make test    # unit tests, including challenge-solver verification
```

Releases are built by GitHub Actions: pushing a tag like `v1.0.0` builds every platform, stamps the version into the binaries, and publishes them to a GitHub Release with checksums.

## Tech stack

- **Go** — single static binary, CGO disabled
- **goja** — embedded JavaScript engine for the challenge solver
- **tls-client (uTLS)** — Chrome TLS fingerprint transport
- **Bubble Tea + Lip Gloss** — terminal dashboard

## License

MIT — see [LICENSE](LICENSE).

<p align="center">Made by <a href="https://github.com/Vauth">Vauth</a></p>
