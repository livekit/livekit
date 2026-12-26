---
name: livekit-server-config
description: Configure LiveKit server via config-sample.yaml and CLI/env flags (keys, Redis, RTC ports, TURN, webhooks, room defaults, Prometheus). Use when hardening a self-hosted deployment, enabling multi-node Redis, or diagnosing connectivity and auth.
---

# LiveKit server configuration

Canonical reference: [`config-sample.yaml`](https://github.com/livekit/livekit/blob/master/config-sample.yaml) at the repo root. Pass config with `--config`, `--config-body`, or `LIVEKIT_CONFIG`. Generated flags mirror YAML fields (`livekit-server help-verbose`).

## Keys (required for production)

```yaml
keys:
  key1: secret1
```

Or `--keys` / `LIVEKIT_KEYS`, or `key_file` / `--key-file`. Key files must not be world-readable (`others` permissions 0). Generate a pair:

```sh
livekit-server generate-keys
```

JWTs for clients and Twirp APIs (RoomService, etc.) are signed with these pairs. Dev mode uses `devkey` / `secret` only.

## Single node vs Redis (multi-node)

Without Redis the process is standalone. With `redis.address` (or sentinel / `cluster_addresses`), LiveKit runs distributed: any node can accept clients and route to the same room.

```yaml
port: 7880
redis:
  address: redis.host:6379
  # password / tls / sentinel_* / cluster_addresses — see config-sample.yaml
```

Managed Redis ACLs: see [`deploy/README.md`](https://github.com/livekit/livekit/blob/master/deploy/README.md). Single-node needs `+@read +@write +@pubsub +@transaction +@scripting +@connection`; cluster also needs `+cluster`. Missing `PING` permission fails startup with `NOPERM`.

`livekit-server list-nodes` lists the cluster when Redis is configured.

## WebRTC / RTC

```yaml
rtc:
  port_range_start: 50000
  port_range_end: 60000
  tcp_port: 7881          # ICE/TCP; must not sit behind TLS LB
  use_external_ip: true   # STUN discovery on cloud VMs
  # udp_port: 7882-7892   # mux; do not combine with port_range_*
  # node_ip: <public-ip>  # when STUN is wrong; disable use_external_ip
```

Print configured ports: `livekit-server ports --config your.yaml`.

Open firewall paths for the HTTP `port`, ICE/TCP, UDP range (or mux), and TURN if enabled. Production `port` usually sits behind a TLS load balancer; ICE/TCP and UDP must reach the node.

## TURN

Embedded TURN helps clients behind strict NATs:

```yaml
turn:
  enabled: true
  udp_port: 3478
  tls_port: 5349
  domain: turn.myhost.com
  # cert_file / key_file, or LIVEKIT_TURN_CERT / LIVEKIT_TURN_KEY
  # external_tls: true   # L4 LB terminates TLS
  # proxy_protocol: true # when the proxy hides the client IP
```

Prefer a shared TURN secret (or `secret_file`) over static username/credential. Credential files must not be world-readable. Relay quotas (`per_user_relay_allocation_limit`, etc.) are documented in the sample.

## Webhooks and observability

```yaml
webhook:
  api_key: <api_key>   # must exist under keys:
  urls:
    - https://your-host.com/handler

# prometheus:
#   port: 6789
# debug_handler_port:
#   port: 7070   # /debug/pprof, /debug/rooms — keep off the public port
```

Grafana dashboards for Prometheus metrics live under [`deploy/grafana`](https://github.com/livekit/livekit/tree/master/deploy/grafana).

## Room defaults

Under `room:`: `empty_timeout`, `departure_timeout`, `max_participants`, `enabled_codecs`, `auto_create`, playout delay / `sync_streams`. Explicit `CreateRoom` API values override these defaults.

## Common env overrides

| Env | Purpose |
| --- | --- |
| `LIVEKIT_CONFIG` | Full YAML body |
| `LIVEKIT_KEYS` | `key: secret` pairs |
| `LIVEKIT_REGION` | Region-aware node selector |
| `NODE_IP` / `UDP_PORT` | Advertise address / UDP mux or range |
| `REDIS_HOST` / `REDIS_PASSWORD` | Redis without a file |
| `LIVEKIT_TURN_CERT` / `LIVEKIT_TURN_KEY` | TURN TLS material |
