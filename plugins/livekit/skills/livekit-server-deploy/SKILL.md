---
name: livekit-server-deploy
description: Deploy LiveKit server with Docker, Kubernetes/Helm, or LiveKit Cloud; open the right ports, wire Redis and TURN, and choose Cloud vs self-host. Use when productionizing a cluster or writing deployment manifests.
---

# Deploy LiveKit server

## Prefer Cloud when you can

[LiveKit Cloud](https://cloud.livekit.io/) runs the SFU in many regions and adds agent hosting, inference, telephony, and observability. Self-host when you need on-prem control or custom networking. Docs: https://docs.livekit.io/transport/self-hosting/

## Official artifacts

- Docker: `livekit/livekit-server` on Docker Hub (`ENTRYPOINT` is `/livekit-server`)
- Helm: https://github.com/livekit/livekit-helm
- Guides: [VM](https://docs.livekit.io/deploy/vm), [Kubernetes](https://docs.livekit.io/deploy/kubernetes)
- Repo notes: [`deploy/README.md`](https://github.com/livekit/livekit/blob/master/deploy/README.md) (Redis ACLs, Grafana under [`deploy/grafana`](https://github.com/livekit/livekit/tree/master/deploy/grafana))

Local Docker smoke test (loopback only). In `--dev`, RTC validation listens for WebRTC media on UDP `7882` (not the production `port_range_*` defaults). **`--dev` and the built-in `devkey`/`secret` credentials are for local development only — never expose them beyond localhost.**

```sh
docker run --rm \
  -p 127.0.0.1:7880:7880 \
  -p 127.0.0.1:7881:7881 \
  -p 127.0.0.1:7882:7882/udp \
  livekit/livekit-server \
  --dev
```

For non-dev runs, generate real keys and pass them via environment (never hardcode secrets in commands or manifests):

```sh
livekit-server generate-keys
# then: -e LIVEKIT_KEYS="<api-key>: <api-secret>"
```

For production, mount a config file or pass `LIVEKIT_CONFIG`, drop `--dev`, open the RTC UDP range from your config (defaults `50000–60000` when not in `--dev`), and terminate TLS at a load balancer in front of port `7880`.

## Checklist before going live

1. **Keys** — `livekit-server generate-keys`; store secrets in a key file with mode that denies “others” (or a secret manager). Never ship `--dev` credentials.
2. **Ports** — `livekit-server ports --config …`. Expose HTTP (behind TLS LB), ICE/TCP (`rtc.tcp_port`), UDP range or `udp_port` mux, and TURN UDP/TLS if enabled. ICE/TCP and media UDP must not be TLS-terminated like HTTPS.
3. **Public IP** — On AWS/GCP-style NATs set `rtc.use_external_ip: true`, or set `rtc.node_ip` and disable STUN discovery when STUN is wrong.
4. **Redis** — Required for multi-node. Apply ACL grants from `deploy/README.md`. Use sentinel or `cluster_addresses` as needed.
5. **TURN** — Enable embedded TURN (or external TURN servers under `rtc.turn_servers`) for restrictive clients; set `domain` to match certs; use `external_tls` / `proxy_protocol` when an L4 proxy sits in front.
6. **Webhooks / metrics** — Configure `webhook.urls` with a signing `api_key`; optional `prometheus.port` and Grafana dashboards in `deploy/grafana`.
7. **Agents / SIP / egress / ingress** — Companion services ([egress](https://github.com/livekit/egress), [ingress](https://github.com/livekit/ingress), [sip](https://github.com/livekit/sip)) talk to this server; keep API keys and Redis consistent across the stack.

## Kubernetes / Helm

Use the official Helm charts and the Kubernetes deploy guide. Typical pattern: Deployment/StatefulSet for `livekit-server`, Redis (or managed Redis), LoadBalancer/NodePort for RTC UDP and TURN, and a TLS Ingress or LB only for the signaling HTTP port. Set `LIVEKIT_CONFIG` or a mounted ConfigMap from a production YAML derived from `config-sample.yaml`.

## Health and ops

- `livekit-server list-nodes` — membership when Redis is on
- Prometheus `/metrics` when `prometheus.port` is set
- Optional `debug_handler_port` for `/debug/pprof` and `/debug/rooms` (do not expose publicly)
- Upgrade by rolling new `livekit/livekit-server` image tags; keep config keys compatible across the fleet

## Coding-agent tip

Point the Docs MCP (`https://docs.livekit.io/mcp/`) at self-hosting, deployment, and Rooms/Participants API pages before inventing flags—YAML field names and defaults track `config-sample.yaml` in this repo.
