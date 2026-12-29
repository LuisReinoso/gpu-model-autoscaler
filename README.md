# GPU Model Autoscaler

[![CI](https://github.com/LuisReinoso/gpu-model-autoscaler/actions/workflows/ci.yml/badge.svg)](https://github.com/LuisReinoso/gpu-model-autoscaler/actions/workflows/ci.yml)

An OpenAI-compatible proxy in Go that balances requests across vLLM workers, and launches or terminates GPU instances as load changes.

```
Client -> Proxy (Go) -> vLLM workers
             |
             +-> control loop -> Runpod / Lambda Cloud API
             +-> /metrics -> Prometheus -> Grafana
```

## Try it without a GPU

```bash
git clone https://github.com/LuisReinoso/gpu-model-autoscaler.git
cd gpu-model-autoscaler
COOLDOWN_SCALE_UP=10s COOLDOWN_SCALE_DOWN=15s docker compose up -d --build

k6 run load-tests/load-test.js
watch curl -s localhost:8080/admin/workers   # in another terminal
```

The stub worker takes 0.3 s per answer and generates random words. Launched stub workers all point at that same container, so this shows the control loop, not extra capacity. Grafana is on http://localhost:3000 (admin/admin) and Prometheus on http://localhost:9090.

For real inference on a local NVIDIA GPU:

```bash
docker compose -f docker-compose.yml -f docker-compose.gpu.yml up -d
```

## How scaling works

Every 5 seconds the control loop checks the health of all workers and computes the requests in flight per worker.

- **Up**: load above `SCALE_UP_THRESHOLD` launches one worker, then waits `COOLDOWN_SCALE_UP`. Workers that are still booting count as capacity, so a slow boot does not cause a burst of launches.
- **Down**: load has to stay below `SCALE_DOWN_THRESHOLD` for all of `COOLDOWN_SCALE_DOWN`. The newest worker stops getting requests, finishes the ones it has, and is terminated.
- **Cost guards**: `MAX_WORKERS` includes draining workers. A worker that does not become healthy within `BOOT_TIMEOUT` is terminated. A failed termination is retried until the provider confirms it.
- Workers listed in `WORKER_URLS` are never terminated, because the proxy did not launch them.

## Cloud providers

Set `CLOUD_PROVIDER` to `runpod` or `lambda` and fill in the keys from [.env.example](.env.example). Both launch the `vllm/vllm-openai` image with `MODEL_NAME`.

The provider code follows the published API schemas and is tested against mock servers. It has not been run against live accounts yet, so start with a low `MAX_WORKERS`.

## Endpoints

| Route | Purpose |
|---|---|
| `/v1/*` | Forwarded to the least loaded worker, streaming included |
| `GET /health`, `GET /metrics` | Proxy health and Prometheus metrics |
| `GET /admin/workers` | Workers, their state and their load |
| `POST /admin/scale/up`, `POST /admin/scale/down` | Manual scaling |

Set `ADMIN_TOKEN` to require `Authorization: Bearer <token>` on `/admin`.

## Known limits

- State is in memory. After a restart the proxy does not recover the workers it had launched; it logs their ids on shutdown.
- With no healthy worker, requests get a 503 instead of waiting in a queue.
- Launched workers have no authentication of their own, and on Lambda the firewall has to allow port 8000.

## Benchmarks

### Stub worker

40 seconds, up to 50 virtual users, with the cooldowns above and `MAX_WORKERS=4`:

```bash
k6 run --stage 5s:30,30s:50,5s:0 load-tests/load-test.js
```

| Metric | Value |
|--------|-------|
| Requests | 2,329 |
| Errors | 0 |
| P50 latency | 301.8 ms (300 ms is the simulated inference) |
| P99 latency | 303.5 ms |
| Workers | 1 to 4 |

### RTX 4080, Qwen 2.5 1.5B

Measured in June 2026, before the control loop was rewritten.

```bash
python3 -m vllm.entrypoints.openai.api_server \
  --model Qwen/Qwen2.5-1.5B-Instruct \
  --port 8001 --max-model-len 2048 --gpu-memory-utilization 0.5 --enforce-eager
# In another terminal:
k6 run load-tests/load-test.js
```

| Metric | Value |
|--------|-------|
| Total Requests | 765 |
| Throughput | 12.7 req/s |
| Error Rate | 0.00% |
| Mean latency | 315ms |
| P95 latency | 324ms |

## Tests

```bash
cd proxy && go test -race ./...
```

## License

[MIT](LICENSE)
