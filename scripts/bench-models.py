#!/usr/bin/env python3
"""Measure per-model latency and generation throughput through kiro-anthropic-proxy.

For every model advertised by /v1/models it sends one streaming /v1/messages
request with a fixed-output prompt, then reports:
  ttft_ms  time to first content token (includes upstream thinking + queueing)
  gen_ms   time from first token to the last token
  out      output tokens reported by the upstream usage block
  tps      out / gen_ms * 1000  (steady-state generation speed)

Only stdlib. Token counts come from the upstream usage, not from an estimate, so
the numbers are comparable across models. Models that error out are reported with
their error instead of a speed.

Usage:
    ./scripts/bench-models.py                 # all models, sequential
    ./scripts/bench-models.py --limit 5       # first N models
    ./scripts/bench-models.py --concurrency 3
    ./scripts/bench-models.py --prompt-words 80
"""

import argparse
import json
import os
import statistics
import sys
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor

DEFAULT_BASE = os.environ.get("KIRO_PROXY_BASE", "http://127.0.0.1:18789")
KEY_FILE = os.path.expanduser("~/.config/kiro-anthropic-proxy/api-key")
PLIST = os.path.expanduser("~/Library/LaunchAgents/com.oppo.kiro-anthropic-proxy.plist")
FALLBACK_KEY = "kiro-local-dev"


def _read(path: str) -> str:
    try:
        with open(path, encoding="utf-8") as fh:
            return fh.read().strip()
    except OSError:
        return ""


def load_key() -> str:
    """Resolve the proxy key the same way ops.sh does: env, key file, installed
    plist, then the historical default. The value is never printed."""
    key = os.environ.get("KIRO_PROXY_API_KEY", "").strip()
    if key:
        return key
    key = _read(KEY_FILE)
    if key:
        return key
    key = _read_from_plist()
    if key:
        return key
    return FALLBACK_KEY


def _read_from_plist() -> str:
    if not os.path.exists(PLIST):
        return ""
    try:
        import plistlib

        with open(PLIST, "rb") as fh:
            data = plistlib.load(fh)
        return str((data.get("EnvironmentVariables") or {}).get("KIRO_PROXY_API_KEY") or "").strip()
    except Exception:  # noqa: BLE001 - a malformed plist should not kill the bench
        return ""


def post_json(url: str, payload: dict, key: str, timeout: float):
    body = json.dumps(payload).encode()
    req = urllib.request.Request(url, data=body, method="POST")
    req.add_header("Content-Type", "application/json")
    if key:
        req.add_header("x-api-key", key)
    return urllib.request.urlopen(req, timeout=timeout)


def bench_one(model: str, base: str, key: str, prompt: str, timeout: float) -> dict:
    payload = {
        "model": model,
        "max_tokens": 1024,
        "stream": True,
        "messages": [{"role": "user", "content": prompt}],
    }
    started = time.perf_counter()
    first_token = None
    last_token = None
    out_tokens = 0
    stop_reason = None
    chunks = 0
    chars = 0

    try:
        with post_json(base + "/v1/messages", payload, key, timeout) as resp:
            for raw in resp:
                line = raw.decode("utf-8", "replace").strip()
                if not line.startswith("data:"):
                    continue
                data = line[5:].strip()
                if not data or data == "[DONE]":
                    continue
                try:
                    ev = json.loads(data)
                except json.JSONDecodeError:
                    continue
                etype = ev.get("type")
                if etype == "content_block_delta" and ev.get("delta", {}).get("type") in (
                    "text_delta",
                    "thinking_delta",
                ):
                    now = time.perf_counter()
                    if first_token is None:
                        first_token = now
                    last_token = now
                    chunks += 1
                    chars += len(ev["delta"].get("text") or ev["delta"].get("thinking") or "")
                elif etype == "message_delta":
                    delta = ev.get("delta") or {}
                    stop_reason = delta.get("stop_reason")
                    usage = ev.get("usage") or {}
                    out_tokens = int(usage.get("output_tokens") or 0)
                elif etype == "error":
                    err = ev.get("error") or {}
                    raise RuntimeError(err.get("type", "error") + ": " + str(err.get("message"))[:160])
    except urllib.error.HTTPError as exc:
        body = exc.read().decode("utf-8", "replace")[:200]
        raise RuntimeError("HTTP %d %s" % (exc.code, body))
    except urllib.error.URLError as exc:
        raise RuntimeError("connect: %s" % exc.reason)
    except Exception as exc:  # noqa: BLE001 - surface anything as a failure row
        raise RuntimeError(str(exc)[:200])

    finished = time.perf_counter()
    if first_token is None:
        raise RuntimeError("no content tokens (stop=%s)" % stop_reason)
    estimated = False
    # Upstream usage occasionally under-reports short completions; when the
    # reported count is implausible for the text we received, fall back to a
    # 4-chars-per-token estimate and flag the row.
    if chars > 0 and out_tokens * 6 < chars:
        out_tokens = max(1, round(chars / 4))
        estimated = True
    if out_tokens <= 0:
        out_tokens = max(chunks, 1)
        estimated = True
    ttft_ms = (first_token - started) * 1000
    gen_ms = max((last_token - first_token) * 1000, 1.0)
    total_ms = (finished - started) * 1000
    return {
        "model": model,
        "ttft_ms": round(ttft_ms, 1),
        "gen_ms": round(gen_ms, 1),
        "total_ms": round(total_ms, 1),
        "out_tokens": out_tokens,
        "tps": round(out_tokens / (gen_ms / 1000.0), 1),
        "chunks": chunks,
        "chars": chars,
        "tokens_estimated": estimated,
        "stop_reason": stop_reason,
    }


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", default=DEFAULT_BASE)
    ap.add_argument("--limit", type=int, default=0)
    ap.add_argument("--concurrency", type=int, default=1)
    ap.add_argument("--prompt-words", type=int, default=80, help="count from 1 to N, one per line")
    ap.add_argument("--timeout", type=float, default=180.0)
    ap.add_argument("--models", default="", help="comma separated subset")
    args = ap.parse_args()

    key = load_key()
    catalog_req = urllib.request.Request(args.base + "/v1/models")
    if key:
        catalog_req.add_header("x-api-key", key)
    with urllib.request.urlopen(catalog_req, timeout=20) as resp:
        catalog = json.loads(resp.read().decode())
    models = [m["id"] for m in catalog.get("data", []) if m.get("id")]
    if args.models:
        wanted = [m.strip() for m in args.models.split(",") if m.strip()]
        models = [m for m in wanted if m in models] or wanted
    if args.limit:
        models = models[: args.limit]

    prompt = (
        "从 1 数到 %d，每行一个数字，只输出数字本身，不要任何标点、解释或标题。"
        % args.prompt_words
    )

    print("models=%d base=%s concurrency=%d" % (len(models), args.base, args.concurrency), flush=True)
    print("%-26s %9s %9s %7s %8s  %s" % ("model", "ttft_ms", "gen_ms", "out", "tps", "note"), flush=True)
    print("-" * 84, flush=True)

    results = []
    lock = threading.Lock()

    def run(model: str) -> None:
        try:
            row = bench_one(model, args.base, key, prompt, args.timeout)
            row["ok"] = True
            note = row.get("stop_reason") or ""
            if row.get("tokens_estimated"):
                note = (note + " ~est").strip()
        except Exception as exc:  # noqa: BLE001
            row = {"model": model, "ok": False, "error": str(exc)}
            note = "ERROR " + str(exc)
        with lock:
            results.append(row)
            if row["ok"]:
                print(
                    "%-26s %9.1f %9.1f %7d %8.1f  %s"
                    % (row["model"], row["ttft_ms"], row["gen_ms"], row["out_tokens"], row["tps"], note),
                    flush=True,
                )
            else:
                print("%-26s %9s %9s %7s %8s  %s" % (row["model"], "-", "-", "-", "-", note), flush=True)

    with ThreadPoolExecutor(max_workers=max(1, args.concurrency)) as pool:
        list(pool.map(run, models))

    ok = [r for r in results if r["ok"]]
    print("-" * 84)
    if ok:
        tps = [r["tps"] for r in ok]
        ttft = [r["ttft_ms"] for r in ok]
        print(
            "ok=%d fail=%d | tps median=%.1f max=%.1f min=%.1f | ttft median=%.0fms max=%.0fms"
            % (len(ok), len(results) - len(ok), statistics.median(tps), max(tps), min(tps),
               statistics.median(ttft), max(ttft))
        )
    else:
        print("no successful runs")

    out_path = os.path.join("/tmp", "kiro-model-bench-%s.json" % time.strftime("%Y%m%d-%H%M%S"))
    with open(out_path, "w", encoding="utf-8") as fh:
        json.dump(sorted(results, key=lambda r: -(r.get("tps") or 0)), fh, ensure_ascii=False, indent=2)
    print("raw: " + out_path)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
