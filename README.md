<h1 align="center">duckapi</h1>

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
- **Images and files in chat** — `image_url` content parts (http(s) URL or data URI; PNG, JPEG, WebP, GIF — JPEG and GIF are converted to PNG by the gateway, mirroring the Duck.ai web client, since the upstream accepts only PNG/WebP) and `file` parts (PDF only), forwarded to the model as attachments
- **Built-in tools** — Duck.ai's own web search and image generation, declared with the OpenAI built-in tool types (`{"type": "web_search"}`, `{"type": "image_generation"}`) and forced with `tool_choice`; search results come back as `url_citation` annotations, generated images as inline markdown images in the reply
- **Reasoning effort** — the standard `reasoning_effort` field switches between the service's Fast and Reasoning modes
- **Tool calling** — function `tools` and `tool_choice` (auto, none, required, forced), `parallel_tool_calls`, legacy `functions`/`function_call`, with full tool-result round trips
- **JSON mode** — `response_format` with `json_object` or `json_schema`, validated before it reaches the client
- **Shaped replies** — `stop` sequences, `max_tokens` / `max_completion_tokens` and `n` (up to 5) are honoured with the matching finish reasons, in streaming and plain replies alike
- **Live model list** — models are read from Duck.ai at runtime, never hardcoded
- **Terminal dashboard** — live request log, success / failure / tool-call counters and average latency, sized to the terminal: full stat boxes on a desktop, a compact layout on a phone (Termux); plain log output when not in a terminal
- **Runs anywhere** — a single static binary for Linux, Windows and macOS, amd64 and arm64 (Termux included); the anti-bot challenge is solved by an embedded JavaScript engine, the transport uses a Chrome TLS fingerprint
- **Resilient** — automatic retry with a fresh challenge on transient upstream failures, OpenAI-shaped errors, optional Bearer API-key auth
- **Manual session reset** — press `r` in the dashboard or `POST /admin/reset-session` to fully rebuild the session in place (fresh transport and cookie jar, fresh keypair, all session state cleared); it only ever happens when the operator asks for it, never automatically

## How to use

Download the binary for your device from [Releases](https://github.com/Vauth/duckapi/releases), then run it:

```bash
chmod +x duckapi-linux-amd64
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
        [--proxy URL] [--api-key KEY] [--no-tui] [--version]
```

| Flag | What it does |
|---|---|
| `--host` | Listen host (default `127.0.0.1`) |
| `--port` | Listen port (default `8080`) |
| `--model` | Default model when a request doesn't name one |
| `--proxy` | Proxy for all upstream requests (`http`, `https`, `socks5`); `HTTPS_PROXY` / `HTTP_PROXY` / `ALL_PROXY` are honoured when unset, and `NO_PROXY` naming `duck.ai` disables the proxy |
| `--api-key` | Require `Authorization: Bearer <key>` from clients (or set `DUCKAPI_API_KEY`) |
| `--no-tui` | Disable the dashboard and log to stdout |
| `--version` | Print the version and exit |

In the dashboard: `q` quits, `c` clears the log, `r` resets the session.

## Notes

- **Function tool calling is emulated at the gateway.** The upstream endpoint doesn't accept tool definitions, so duckapi describes the tools to the model with an exact JSON reply contract and converts a conforming reply into OpenAI `tool_calls`, with up to three corrective retries if the model first declines or an undeclared built-in hijacks the reply. While function tools are active, upstream built-in tools are disabled for the call so they cannot hijack the reply; they still work when declared or forced. Strong instruction-following models work best. The built-in tools above are the service's own and are not emulated.
- **Reasoning effort has two gears upstream** — Fast and Reasoning. `reasoning_effort` maps `none` to Fast and `minimal` / `low` / `medium` / `high` / `xhigh` to Reasoning.
- **Token usage is estimated** from the text with a heuristic estimator (words, punctuation, CJK and emoji) — the upstream service doesn't report token counts.
- **JSON mode is emulated the same way** — an instruction asks for a bare JSON reply and the gateway validates it, with one corrective retry; if the model still doesn't produce valid JSON the request fails with an error rather than returning invalid JSON. With `json_schema` the schema is passed to the model; validation guarantees valid JSON, not schema conformance. Function tools take precedence when both are requested. Stop sequences and the token cap are not applied to JSON replies, since cutting one would break the JSON.
- **Upstream refusals are named plainly** — a rate-limit hit returns a 429 whose message gives the daily-limit reset (midnight UTC) with a matching `Retry-After` header, and a 451 is returned as-is with a message explaining that Duck.ai does not serve the current network.
- Sampling parameters (`temperature`, `top_p`, …) are accepted and range-checked per the OpenAI schema; the upstream service doesn't expose them, so they don't change generation. The same applies to `seed`, `metadata`, `store`, `service_tier` and `prediction`: accepted and validated, with no upstream effect.
- **Audio and logprobs are shape-only** — `modalities` and `audio` parameters are accepted and validated, and every reply carries the standard `audio: null` message field and `logprobs: null` choice field, because the upstream produces text only and reports no token probabilities. No audio or probability data is fabricated.
- Attachments are inlined into the request (the service takes them embedded, never linked), so an `image_url` pointing to a remote file is downloaded by the gateway first. See Limits for the size and count caps.

## Limits

- **Daily budget** — Duck.ai's free anonymous usage carries a daily budget that resets at midnight UTC. duckapi is anonymous usage and spends from the same budget; when it is spent, requests return a 429 until the reset.
- **Images** — at most 3 per message and 5 across a conversation (upstream limits, enforced by the gateway with a clear error), each capped at 10 MB. PNG and WebP are sent as-is; JPEG and GIF are converted to PNG first, as the Duck.ai web client does — the upstream accepts only PNG/WebP images.
- **Files** — PDF only, at most 5 MB per file (enforced by the gateway); the upstream also allows at most 3 files and 15 pages per file on the free tier.
- **One session** — the gateway holds a single upstream session, so chats are answered one at a time; a concurrent chat waits for the one before it, and a client that disconnects while queued leaves the queue without spending budget.
- **Model timestamps** — the upstream model list reports no creation dates, so the `created` field of model objects is a fixed placeholder.
- **Exposure** — the gateway binds `127.0.0.1` by default. If you bind a wider host, set `--api-key` (or `DUCKAPI_API_KEY`); without a key anyone who can reach the port can chat and reset the session.
- **Restricted model** — `claude-sonnet-5-5` appears in the live model list but is restricted by the upstream itself and returns its 404.

## Build from source

```bash
make build   # host binary into dist/
make cross   # all platforms into dist/
make vet     # go vet plus a format check
```

Releases are built by GitHub Actions: pushing a tag like `v1.0.0` builds every platform, stamps the version into the binaries, and publishes them to a GitHub Release with checksums.

## Tech stack

- **Go** — single static binary, CGO disabled
- **goja** — embedded JavaScript engine for the challenge solver
- **tls-client (uTLS)** — Chrome TLS fingerprint transport
- **Bubble Tea + Lip Gloss** — terminal dashboard

## License

MIT — see [LICENSE](LICENSE).
