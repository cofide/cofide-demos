# ping-pong-pqc

A post-quantum variant of [`ping-pong`](../ping-pong/README.md) built with Go 1.27 and `go-spiffe v2.10.0`. It demonstrates workload-to-workload SPIFFE mTLS with hybrid post-quantum key exchange (`X25519MLKEM768`) and ML-DSA identity signatures (`ml-dsa-44`, `ml-dsa-65`, `ml-dsa-87`), while exposing TLS curve, SVID key/signature algorithm, certificate chain byte size, and optional JWT-SVID header size telemetry in structured logs and Prometheus metrics.

## What it demonstrates

- **Hybrid PQ key exchange vs. identity authentication**: With Go 1.27+, mTLS connections negotiate `X25519MLKEM768` by default even when workloads hold classical ECDSA P-256 X.509-SVIDs. Setting `REQUIRE_PQ_KEM=true` enforces TLS 1.3 hybrid PQ curves (`X25519MLKEM768`, `SecP256r1MLKEM768`, `SecP384r1MLKEM1024`), rejecting classical-only peers (`FORCE_CLASSICAL_KEM=true`).
- **Live algorithm rotation visibility**: With `DISABLE_KEEP_ALIVES=true` (default), every ping performs a fresh mTLS handshake. Switching a SPIRE `v1.16.1+` deployment from `ec-p256` to `ml-dsa-65` shows the SVID key type, signature algorithm, and chain byte size update in real time in logs and `/metrics`.
- **Optional ML-DSA JWT-SVID & 4 KiB header cliff**: Setting `SEND_JWT_SVID=true` and `REQUIRE_JWT_SVID=true` attaches and validates a JWT-SVID over mTLS; setting `MAX_HEADER_BYTES=4096` demonstrates how an ECDSA P-256 JWT-SVID (~0.5 KB) passes while an ML-DSA-65 JWT-SVID (~4.8 KB) hits HTTP `431 Request Header Fields Too Large`.

```mermaid
sequenceDiagram
    participant WA as SPIFFE Workload API
    participant C as Client
    participant S as Server

    C->>WA: Fetch X.509-SVID (+ optional JWT-SVID)
    WA-->>C: ECDSA or ML-DSA X.509-SVID + bundle
    S->>WA: Fetch X.509-SVID (+ optional JWT bundle)
    WA-->>S: ECDSA or ML-DSA X.509-SVID + bundle
    C->>S: TLS 1.3 mTLS handshake (X25519MLKEM768)
    S->>S: Verify peer SVID + optional MAX_HEADER_BYTES / JWT-SVID
    loop every PING_INTERVAL
        C->>S: GET / (inspect curve, leaf_key_type, chain_bytes)
        S-->>C: ...pong (tls=... kem=... peer_key=... chain=...B)
    end
```

## Configuration

### Server

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `CLIENT_SPIFFE_IDS` | Yes | — | Comma-separated list of SPIFFE IDs authorised to connect |
| `PORT` | No | `:8443` | mTLS listen address |
| `METRICS_PORT` | No | `:8080` | Prometheus metrics listen address |
| `METRICS_ENABLED` | No | `true` | Enable Prometheus metrics |
| `SPIFFE_ENDPOINT_SOCKET` | No | `unix:///spiffe-workload-api/spire-agent.sock` | SPIFFE Workload API socket path |
| `REQUIRE_PQ_KEM` | No | `false` | Require TLS 1.3 with hybrid PQ KEM curves |
| `REQUIRE_JWT_SVID` | No | `false` | Require and validate `Authorization: Bearer <jwt-svid>` |
| `JWT_AUDIENCE` | No | `ping-pong-pqc-server` | Expected JWT-SVID audience when `REQUIRE_JWT_SVID=true` |
| `MAX_HEADER_BYTES` | No | `0` | Reject requests whose headers exceed this byte limit with HTTP `431` (`0` disables) |

### Client

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `PING_PONG_SERVICE_HOST` | No | `ping-pong-pqc-server.demo` | Server hostname |
| `PING_PONG_SERVICE_PORT` | No | `8443` | Server port |
| `METRICS_PORT` | No | `:8080` | Prometheus metrics listen address |
| `METRICS_ENABLED` | No | `true` | Enable Prometheus metrics |
| `SPIFFE_ENDPOINT_SOCKET` | No | `unix:///spiffe-workload-api/spire-agent.sock` | SPIFFE Workload API socket path |
| `PING_INTERVAL` | No | `5s` | Interval between pings |
| `DISABLE_KEEP_ALIVES` | No | `true` | Perform a fresh TLS handshake per ping so rotations appear immediately |
| `REQUIRE_PQ_KEM` | No | `false` | Require TLS 1.3 with hybrid PQ KEM curves |
| `FORCE_CLASSICAL_KEM` | No | `false` | Restrict client `CurvePreferences` to `X25519` to test server PQ enforcement |
| `SEND_JWT_SVID` | No | `false` | Fetch and send `Authorization: Bearer <jwt-svid>` on each ping |
| `JWT_AUDIENCE` | No | `ping-pong-pqc-server` | Target JWT-SVID audience when `SEND_JWT_SVID=true` |

## Deployment

Deploy using `envsubst` to substitute variables into the manifests:

```bash
export COFIDE_DEMOS_IMAGE_TAG=latest
export COFIDE_DEMOS_IMAGE_PREFIX=ghcr.io/cofide/cofide-demos/
export COFIDE_DEMOS_IMAGE_PULL_POLICY=Always
export CLIENT_SPIFFE_IDS=spiffe://example.org/ns/demo/sa/ping-pong-pqc-client
export PING_PONG_SERVER_SERVICE_HOST=ping-pong-pqc-server.demo
export PING_PONG_SERVER_SERVICE_PORT=8443
export REQUIRE_PQ_KEM=true

envsubst < ping-pong-pqc-server/deploy.yaml | kubectl apply -f -
envsubst < ping-pong-pqc-client/deploy.yaml | kubectl apply -f -
```

## Running locally against a SPIRE Agent socket

```bash
# Terminal 1: server
SPIFFE_ENDPOINT_SOCKET=unix:///tmp/spire-agent/public/api.sock \
CLIENT_SPIFFE_IDS=spiffe://example.org/demo-client \
REQUIRE_PQ_KEM=true \
go run ./workloads/ping-pong-pqc/ping-pong-pqc-server

# Terminal 2: client
SPIFFE_ENDPOINT_SOCKET=unix:///tmp/spire-agent/public/api.sock \
PING_PONG_SERVICE_HOST=127.0.0.1 \
PING_PONG_SERVICE_PORT=8443 \
REQUIRE_PQ_KEM=true \
go run ./workloads/ping-pong-pqc/ping-pong-pqc-client
```
