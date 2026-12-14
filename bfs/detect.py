"""内容识别的进程隔离。

识别器要处理的是**别人发来的任意文本**：一条正则写错就可能指数级回溯，
把整个进程卡死。这个服务是单进程 + SQLite，主进程卡住 = 所有分享都打不开，
内存里的请求状态也一起没了。

所以识别放到独立子进程里跑，带硬超时；超时 / 崩溃 / 输出不合法都退回纯文本
（raw）。主进程最多只等 ``ANALYZE_TIMEOUT_SECONDS``，不会无限期挂住。

为什么不用线程：回溯中的正则一直持有 GIL，线程既跑不动也杀不掉；只有进程
能被 ``subprocess`` 超时强杀。
"""

from __future__ import annotations

import json
import os
import subprocess
import sys
from pathlib import Path

from .analyze import Analysis, KIND_TEXT, decode_text

#: 识别子进程的硬超时（秒）。正常识别 < 200ms；4 MB 文本在慢机器上
#: 也要 2~3 秒，留足余量，但绝不无限期等。
ANALYZE_TIMEOUT_SECONDS = 5.0

#: ``python -m bfs.detect_worker`` 的工作目录 / PYTHONPATH 根。
_PACKAGE_ROOT = Path(__file__).resolve().parent.parent


def _fallback(reason: str) -> Analysis:
    return Analysis(KIND_TEXT, 0.0, [reason])


def _worker_env() -> dict[str, str]:
    env = os.environ.copy()
    root = str(_PACKAGE_ROOT)
    existing = env.get("PYTHONPATH")
    env["PYTHONPATH"] = root if not existing else root + os.pathsep + existing
    return env


def _run_worker(payload: dict[str, object], timeout: float) -> dict[str, object] | None:
    """跑一次识别子进程；超时 / 崩溃 / 输出不合法都返回 None。"""
    try:
        payload_bytes = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    except (TypeError, ValueError, UnicodeEncodeError):
        # 例如 JSON 里塞了孤立代理项（"\ud800"），编码不成 UTF-8
        return None
    # Windows 服务 / pythonw 下不要为每次识别闪一个控制台窗口。
    creationflags = subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0
    try:
        proc = subprocess.run(
            [sys.executable, "-m", "bfs.detect_worker"],
            input=payload_bytes,
            capture_output=True,
            timeout=timeout,
            cwd=str(_PACKAGE_ROOT),
            env=_worker_env(),
            creationflags=creationflags,
        )
    except (subprocess.TimeoutExpired, OSError):
        return None
    if proc.returncode != 0:
        return None
    try:
        data = json.loads(proc.stdout.decode("utf-8"))
    except (UnicodeDecodeError, ValueError):
        return None
    if not isinstance(data, dict) or not data.get("ok"):
        return None
    analysis = data.get("analysis")
    return analysis if isinstance(analysis, dict) else None


def _from_dict(data: dict[str, object]) -> Analysis:
    signals = data.get("signals")
    meta = data.get("meta")
    language = data.get("language")
    return Analysis(
        kind=str(data.get("kind") or KIND_TEXT),
        confidence=float(data.get("confidence") or 0.0),
        signals=[str(item) for item in signals] if isinstance(signals, list) else [],
        language=str(language) if language else None,
        meta=dict(meta) if isinstance(meta, dict) else {},
    )


def analyze_isolated(
    text: str,
    filename: str | None = None,
    force: str | None = None,
    *,
    timeout: float = ANALYZE_TIMEOUT_SECONDS,
) -> Analysis:
    """在子进程里识别；超时 / 崩溃 / 输出异常都退回纯文本（raw）。"""
    data = _run_worker({"text": text, "filename": filename, "force": force}, timeout)
    if data is None:
        return _fallback("识别超时或失败，按纯文本显示")
    try:
        return _from_dict(data)
    except (TypeError, ValueError):
        return _fallback("识别结果异常，按纯文本显示")


def analyze_file_isolated(
    head: bytes,
    filename: str | None,
    content_type: str | None,
    *,
    timeout: float = ANALYZE_TIMEOUT_SECONDS,
) -> Analysis | None:
    """文件识别：二进制判断留在本地（便宜且安全），文本识别进子进程。"""
    decoded = decode_text(head, content_type)
    if decoded is None:
        return None
    return analyze_isolated(decoded, filename, timeout=timeout)


__all__ = [
    "ANALYZE_TIMEOUT_SECONDS",
    "analyze_file_isolated",
    "analyze_isolated",
]
