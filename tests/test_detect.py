"""识别隔离：子进程超时 / 崩溃时退回纯文本。"""

from __future__ import annotations

import asyncio
import time

import httpx

import bfs.service as service_mod
from bfs.analyze import KIND_TEXT
from bfs.detect import analyze_file_isolated, analyze_isolated


def test_isolated_matches_in_process():
    analysis = analyze_isolated("def f():\n    return 1\n")
    assert analysis.kind == "code"
    assert analysis.language == "python"


def test_timeout_falls_back_to_raw_text():
    analysis = analyze_isolated("https://example.com\n", timeout=0.001)
    assert analysis.kind == KIND_TEXT
    assert analysis.confidence == 0.0


def test_binary_file_is_not_analyzed():
    assert (
        analyze_file_isolated(b"\x00\x01\x02", "firmware.bin", "application/octet-stream")
        is None
    )


def test_text_file_is_analyzed():
    analysis = analyze_file_isolated(b"# hi\n\n- a\n", "notes.md", "text/markdown")
    assert analysis is not None
    assert analysis.kind == "markdown"


def test_create_share_does_not_block_event_loop(app, monkeypatch):
    """识别慢的时候，别的请求（探活）必须还能立刻返回。"""
    original = service_mod.analyze_isolated

    def slow(text, **kwargs):
        time.sleep(0.5)
        return original(text, **kwargs)

    monkeypatch.setattr(service_mod, "analyze_isolated", slow)

    async def scenario():
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(transport=transport, base_url="http://test") as client:
            create = asyncio.create_task(
                client.post("/api/shares", json={"text": "hello", "no_code": True})
            )
            await asyncio.sleep(0.05)
            started = time.perf_counter()
            health = await client.get("/api/healthz")
            elapsed = time.perf_counter() - started
            created = await create
            return health, created, elapsed

    health, created, elapsed = asyncio.run(scenario())
    assert health.status_code == 200
    assert created.status_code == 201
    assert elapsed < 0.4
