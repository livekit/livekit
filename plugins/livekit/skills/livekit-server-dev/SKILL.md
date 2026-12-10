---
name: livekit-server-dev
description: Start LiveKit server locally (livekit-server --dev), mint access tokens with the LiveKit CLI (lk), and smoke-test a room with the example app or lk room join --publish-demo. Use for local development, first-run setup, or verifying a self-hosted instance.
---

# LiveKit server local development

This repository is the **LiveKit media server** binary (`livekit-server`): a WebRTC SFU. Voice-agent application code lives in [livekit/agents](https://github.com/livekit/agents); use this skill when working on or against the server itself.

## Install the server

**macOS:** `brew install livekit`

**Linux:** `curl -sSL https://get.livekit.io | bash`

**Windows:** download a release from https://github.com/livekit/livekit/releases/latest

From source (Go 1.26+; the Dockerfile pins the exact toolchain CI uses):

```sh
git clone https://github.com/livekit/livekit
cd livekit
./bootstrap.sh
mage          # builds bin/livekit-server
```

Install the [LiveKit CLI](https://github.com/livekit/livekit-cli) (`lk`) as well. It creates tokens, joins rooms, and hits server APIs.

## Start in development mode

```sh
livekit-server --dev
# or from a source build:
# bin/livekit-server --dev
```

`--dev` sets debug logging, console formatting, and `/debug/pprof`. It is **insecure for production**. Dev credentials:

| | |
| --- | --- |
| API Key | `devkey` |
| API Secret | `secret` |
| Default HTTP/RTC port | `7880` |

Useful flags (see `livekit-server help-verbose` for generated config flags):

- `--config` / `--config-body` / `LIVEKIT_CONFIG`
- `--keys` / `LIVEKIT_KEYS`, `--key-file`
- `--redis-host` / `REDIS_HOST`, `--bind`, `--node-ip` / `NODE_IP`, `--udp-port` / `UDP_PORT`
- Subcommands: `generate-keys`, `ports`, `list-nodes` (needs Redis)

## Create an access token

Clients join with a JWT. Prefer the CLI:

```sh
lk token create \
  --api-key devkey --api-secret secret \
  --join --room my-first-room --identity user1 \
  --valid-for 24h
```

Open https://example.livekit.io, paste the token, and connect to `ws://localhost:7880`.

## Simulate a publisher

```sh
lk room join \
  --url ws://localhost:7880 \
  --api-key devkey --api-secret secret \
  --identity bot-user1 \
  --publish-demo \
  my-first-room
```

`--publish-demo` loops a demo video. Keyframes are every ~3s, so the browser may wait briefly before the first frame.

## Agents against a local server

Agents join as participants. Follow the [Voice AI quickstart](https://docs.livekit.io/agents/start/voice-ai/). Point the agent at your self-hosted URL and keys; without LiveKit Cloud, use [model plugins](https://docs.livekit.io/agents/models/#plugins) instead of LiveKit Inference.

## Docs MCP

For current guides, use the LiveKit Docs MCP at `https://docs.livekit.io/mcp/` (bundled with this plugin as `livekit-docs`).
