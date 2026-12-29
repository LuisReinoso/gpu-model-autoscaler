"""Stub worker: answers like an OpenAI-compatible server without loading a model."""
import asyncio
import os
import random
import time

import uvicorn
from fastapi import FastAPI, Request, Response
from prometheus_client import CONTENT_TYPE_LATEST, Counter, Gauge, generate_latest

LATENCY = float(os.environ.get("STUB_LATENCY", "0.3"))
SLOTS = 8  # requests at which the stub reports 100% utilization
WORDS = "the model inference scalable autoscaling GPU tokens pipeline latency serving".split()

REQUESTS = Counter("stub_requests_total", "Total inference requests")
INFLIGHT = Gauge("stub_inflight_requests", "Requests being served")

app = FastAPI()
inflight = 0


async def generate(body: dict) -> tuple[str, dict]:
    global inflight
    inflight += 1
    INFLIGHT.set(inflight)
    try:
        await asyncio.sleep(LATENCY)
    finally:
        inflight -= 1
        INFLIGHT.set(inflight)
    REQUESTS.inc()
    count = min(int(body.get("max_tokens") or 100), 200)
    usage = {"prompt_tokens": 0, "completion_tokens": count, "total_tokens": count}
    return " ".join(random.choice(WORDS) for _ in range(count)), usage


def envelope(kind: str, body: dict, choice: dict, usage: dict) -> dict:
    return {
        "id": f"stub-{random.randrange(10**9)}",
        "object": kind,
        "created": int(time.time()),
        "model": body.get("model", "stub"),
        "choices": [{"index": 0, "finish_reason": "stop", **choice}],
        "usage": usage,
    }


@app.post("/v1/completions")
async def completions(request: Request):
    body = await request.json()
    text, usage = await generate(body)
    return envelope("text_completion", body, {"text": text}, usage)


@app.post("/v1/chat/completions")
async def chat(request: Request):
    body = await request.json()
    text, usage = await generate(body)
    return envelope("chat.completion", body, {"message": {"role": "assistant", "content": text}}, usage)


@app.get("/health")
async def health():
    return {"status": "healthy", "gpu_utilization": min(100.0, 100.0 * inflight / SLOTS)}


@app.get("/metrics")
async def metrics():
    return Response(generate_latest(), media_type=CONTENT_TYPE_LATEST)


if __name__ == "__main__":
    uvicorn.run(app, host="0.0.0.0", port=8000, access_log=False)
