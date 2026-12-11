---
name: livekit-server-build
description: Build, lint, and test the LiveKit server from source with bootstrap.sh, mage (Build, Test, TestAll, Lint), and the Dockerfile Go toolchain. Use when contributing to livekit/livekit, regenerating wire, or matching CI.
---

# Build and test LiveKit server

## Prerequisites

- Go **1.26+** locally; CI and the published image use the version pinned in the root [`Dockerfile`](https://github.com/livekit/livekit/blob/master/Dockerfile) (`golang:…` line). [`.github/scripts/go-version.sh`](https://github.com/livekit/livekit/blob/master/.github/scripts/go-version.sh) extracts that version for workflows.
- `GOPATH/bin` on `PATH`
- Mage via the version in `go.mod` (CI runs `go run github.com/magefile/mage …`)

```sh
git clone https://github.com/livekit/livekit
cd livekit
./bootstrap.sh
```

## Mage targets

| Target | What it does |
| --- | --- |
| `mage` / `mage Build` | Wire-generate if needed, build `bin/livekit-server` from `cmd/server` |
| `mage BuildLinux` | Cross-compile Linux binary (`GOARCH`, default `amd64`) |
| `mage Test` | `go test -short ./...` (skips integration) |
| `mage TestAll` | Full suite, 4m timeout |
| `mage Lint` | `golangci-lint run ./...` (install from https://golangci-lint.run) |
| `mage Generate` | `go generate ./...` after wire |
| `mage TestServer` | Run `cmd/test-server` (SDK test helper) in the foreground |
| `mage Clean` | Remove `bin/` and `.checksumgo` |

Wire DI for `pkg/service` is generated with `go run github.com/google/wire/cmd/wire` (also `//go:generate` in that package). Do not hand-edit `wire_gen.go`.

## Match CI

[`.github/workflows/buildtest.yaml`](https://github.com/livekit/livekit/blob/master/.github/workflows/buildtest.yaml):

1. Start Redis 6.x (`redis-cli ping`)
2. Resolve Go version from the Dockerfile
3. Optionally replace `sync.Mutex` with `go-deadlock` (as CI does) before the race suite
4. `go run github.com/magefile/mage build`
5. `golangci-lint` (version pinned in the workflow)
6. `go test -race ./...` (piped through `tparse` in CI)

For a quick local check after doc/plugin-only changes, JSON validation is enough. For Go edits:

```sh
mage Lint
mage Test
```

## Docker image

```dockerfile
# ENTRYPOINT ["/livekit-server"]
```

Image name used by mage publish helpers: `livekit/livekit-server`. Multi-arch release builds use GoReleaser / GitHub Actions (`docker.yaml`, `release.yaml`). Snapshot publish: `mage PublishDocker` (snapshot versions only).

## Layout agents should respect

- Binary entry: `cmd/server` (`livekit-server` CLI)
- Config types: `pkg/config`
- RTC / SFU: `pkg/rtc`, `pkg/sfu`
- APIs / auth / agents / egress / ingress / SIP IO: `pkg/service`
- Version constant: `version/version.go`

Keep copyright headers and Apache-2.0 license notices when adding Go files. Commit style in this repo is short imperative subjects, often with an area prefix (`rtc:`, `sfu:`, `routing:`) and a PR number when merging upstream.
