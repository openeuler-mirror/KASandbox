"""Measure how long a sandbox stops answering, by polling its envd health endpoint from another process.

沙箱内部的时钟在快照期间是停的，在沙箱里记时间看不到中断，因此从外部持续访问沙箱的健康接口，
以相邻两次成功应答之间的最长间隔作为中断时间。轮询放在独立进程里，避免与发起请求的线程争用解释器锁。
"""

from __future__ import annotations

import multiprocessing
import threading
import time

# 每 INTERVAL 秒发出一次访问，与之前的访问是否返回无关：沙箱停住时已发出的访问会一直挂着，
# 若等它们返回再发，测到的就是访问超时而不是中断时间。LANES 条通路轮流发出，各自的超时略小于一轮的时长
INTERVAL = 0.002
LANES = 50
REQUEST_TIMEOUT = INTERVAL * LANES * 0.9
# 结束时若沙箱仍无应答，最多再等这么久
SETTLE_TIMEOUT = 10.0


def _poll(sandbox_id: str, ready, stop, results) -> None:
    from .common import connect_sdk

    try:
        sandbox = connect_sdk(sandbox_id)
        sandbox.is_running()
    except Exception as exc:
        ready.set()
        results.put(f"{type(exc).__name__}: {exc}")
        return
    answered: list[float] = []
    lock = threading.Lock()
    done = threading.Event()
    epoch = time.monotonic() + 0.05

    def _lane(index: int) -> None:
        due = epoch + index * INTERVAL
        while not done.is_set():
            delay = due - time.monotonic()
            if delay > 0:
                time.sleep(delay)
            try:
                ok = sandbox.is_running(request_timeout=REQUEST_TIMEOUT)
            except Exception:
                ok = False
            now = time.monotonic()
            if ok:
                with lock:
                    answered.append(now)
            due += INTERVAL * LANES
            while due < now:
                due += INTERVAL * LANES

    threads = [threading.Thread(target=_lane, args=(index,), daemon=True) for index in range(LANES)]
    for thread in threads:
        thread.start()
    ready.set()
    stop.wait()
    stopped = time.monotonic()
    while time.monotonic() - stopped < SETTLE_TIMEOUT:
        with lock:
            if answered and max(answered[-LANES:]) > stopped:
                break
        time.sleep(0.01)
    done.set()
    for thread in threads:
        thread.join(timeout=1)
    with lock:
        results.put(sorted(answered))


class InterruptionProbe:
    """Poll one sandbox while the block runs; gap_ms() then gives the longest silence around an operation."""

    def __init__(self, sandbox_id: str):
        context = multiprocessing.get_context("spawn")
        self._ready, self._stop = context.Event(), context.Event()
        self._results = context.Queue()
        self._process = context.Process(
            target=_poll, args=(sandbox_id, self._ready, self._stop, self._results), daemon=True
        )
        self._answered: list[float] = []
        self.error: str | None = None

    def __enter__(self) -> "InterruptionProbe":
        self._process.start()
        if not self._ready.wait(60):
            self.error = "probe did not start"
        time.sleep(0.3)
        return self

    def __exit__(self, *_exc_info) -> None:
        self._stop.set()
        try:
            value = self._results.get(timeout=30)
            if isinstance(value, str):
                self.error = value
            else:
                self._answered = value
        except Exception as exc:
            self.error = f"probe returned nothing: {type(exc).__name__}"
        self._process.join(timeout=10)
        if self._process.is_alive():
            self._process.terminate()

    def gap_ms(self, started: float, finished: float) -> float | None:
        """started 至 finished（time.monotonic 时刻）前后，相邻两次成功应答的最长间隔；没有应答时为 None。"""
        before = [value for value in self._answered if value <= started]
        after = [value for value in self._answered if value > started]
        if not before or not after or after[-1] < finished:
            return None
        points = [before[-1]]
        for value in after:
            points.append(value)
            if value >= finished:
                break
        return max(b - a for a, b in zip(points, points[1:])) * 1000

    def typical_ms(self, started: float) -> float | None:
        """操作之前相邻应答间隔的中位数，即测量的分辨率。"""
        before = [value for value in self._answered if value <= started]
        gaps = sorted(b - a for a, b in zip(before, before[1:]))
        return gaps[len(gaps) // 2] * 1000 if gaps else None
