"""识别子进程入口：stdin 读 JSON，stdout 写 JSON。

单独一个模块，``python -m bfs.detect_worker`` 就能跑。这里不要 import
Web / 数据库相关的东西 —— 子进程越轻，启动越快。

父进程（``bfs.detect``）只认 stdout 里的 JSON；任何异常都写回 ``ok: false``，
由父进程决定退回纯文本。
"""

from __future__ import annotations

import json
import sys


def main() -> int:
    try:
        payload = json.loads(sys.stdin.buffer.read().decode("utf-8"))
        from .analyze import analyze

        filename = payload.get("filename")
        force = payload.get("force")
        analysis = analyze(
            str(payload.get("text") or ""),
            filename if isinstance(filename, str) else None,
            force if isinstance(force, str) else None,
        )
        result = {"ok": True, "analysis": analysis.to_dict()}
    except BaseException as exc:  # noqa: BLE001 —— 任何异常都只影响这一次识别
        result = {"ok": False, "error": f"{type(exc).__name__}: {exc}"}
    sys.stdout.buffer.write(json.dumps(result).encode("utf-8"))
    sys.stdout.buffer.flush()
    return 0 if result["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
