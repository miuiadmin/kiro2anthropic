#!/usr/bin/env python3
"""Benchmark every model of every DSH channel (not just kiro-local).

Reads the channel table from the composed DSH profile (``dsh --profile <p>
--dump-config``) and the API keys from ``~/.dsh/.credentials.yaml`` refs, then
speaks each channel's native protocol directly:

  anthropic-messages    POST {base}/v1/messages
  openai-responses      POST {base}/responses
  openai-completions    POST {base}/chat/completions
  google-generative-ai  POST {base}/models/{model}:streamGenerateContent?alt=sse

Per model it records TTFT (request -> first content delta) and steady-state TPS
(output tokens / first->last delta). Token counts come from each protocol's own
usage block. The API key value is never printed; only resolved in memory.

Usage:
    ./scripts/bench-dsh-channels.py                     # every channel, sequential
    ./scripts/bench-dsh-channels.py --channels shadow
    ./scripts/bench-dsh-channels.py --channels gateway,kiro-local --concurrency 2
    ./scripts/bench-dsh-channels.py --profile desktop   # read another profile
"""

import argparse
import json
import os
import re
import shutil
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor

PROMPT_TMPL = (
    "从 1 数到 %d，每行一个数字，只输出数字本身，不要任何标点、解释或标题。"
)
CRED_FILE = os.path.expanduser("~/.dsh/.credentials.yaml")


# ---------------------------------------------------------------- config / keys

def dump_profile(profile: str) -> str:
    exe = shutil.which("dsh") or "/usr/local/bin/dsh"
    out = subprocess.run(
        [exe, "--profile", profile, "--dump-config"],
        capture_output=True, text=True, timeout=120,
    )
    if out.returncode != 0:
        raise SystemExit("dsh --dump-config failed: " + out.stderr[:500])
    return out.stdout


def parse_providers(config: str) -> dict:
    lines = config.splitlines()
    try:
        start = next(i for i, l in enumerate(lines) if l.strip() == "providers:")
    except StopIteration:
        raise SystemExit("no providers: block in composed config")

    providers = {}
    cur = None
    for line in lines[start + 1:]:
        if line.startswith("- id:") or (line and not line.startswith(" ")):
            break
        m = re.match(r"^ {6}([A-Za-z0-9][\w-]*):\s*$", line)
        if m:
            cur = m.group(1)
            providers[cur] = {"models": [], "api": None, "baseURL": None,
                              "apiKeyEnv": None, "displayName": None}
            continue
        if cur is None:
            continue
        mm = re.match(r"^ {8}(api|baseURL|apiKeyEnv|displayName):\s*(.+?)\s*$", line)
        if mm:
            providers[cur][mm.group(1)] = mm.group(2).strip("\"'")
            continue
        mi = re.match(r"^ {10,14}-?\s*id:\s*([^\s]+)\s*$", line)
        if mi:
            model = mi.group(1).strip("\"'")
            if model not in providers[cur]["models"]:
                providers[cur]["models"].append(model)
    return providers


def load_refs() -> dict:
    refs = {}
    try:
        lines = open(CRED_FILE, encoding="utf-8").read().splitlines()
    except OSError:
        return refs
    in_refs = False
    for line in lines:
        if re.match(r"^refs:\s*$", line):
            in_refs = True
            continue
        if not in_refs:
            continue
        if line and not line.startswith(" "):
            break
        m = re.match(r"^ {2}([A-Za-z0-9_]+):\s*(.*)$", line)
        if m:
            refs[m.group(1)] = m.group(2).strip().strip("\"'")
    return refs


# ---------------------------------------------------------------- HTTP helpers

def request(url: str, payload: dict, headers: dict, timeout: float):
    body = json.dumps(payload).encode()
    req = urllib.request.Request(url, data=body, method="POST")
    req.add_header("Content-Type", "application/json")
    for k, v in headers.items():
        req.add_header(k, v)
    return urllib.request.urlopen(req, timeout=timeout)


def iter_sse(resp):
    for raw in resp:
        line = raw.decode("utf-8", "replace").strip()
        if not line.startswith("data:"):
            continue
        data = line[5:].strip()
        if not data or data == "[DONE]":
            continue
        try:
            yield json.loads(data)
        except json.JSONDecodeError:
            continue


# ---------------------------------------------------------------- protocols

def bench_anthropic(base, model, key, prompt, timeout):
    payload = {"model": model, "max_tokens": 1024, "stream": True,
               "messages": [{"role": "user", "content": prompt}]}
    headers = {"x-api-key": key, "anthropic-version": "2023-06-01"}
    first = last = None
    chars = 0
    out_tokens = 0
    stop = None
    with request(base.rstrip("/") + "/v1/messages", payload, headers, timeout) as resp:
        for ev in iter_sse(resp):
            t = ev.get("type")
            if t == "content_block_delta" and (ev.get("delta") or {}).get("type") in ("text_delta", "thinking_delta"):
                now = time.perf_counter()
                first = first or now
                last = now
                d = ev["delta"]
                chars += len(d.get("text") or d.get("thinking") or "")
            elif t == "message_delta":
                stop = (ev.get("delta") or {}).get("stop_reason")
                out_tokens = int((ev.get("usage") or {}).get("output_tokens") or 0)
            elif t == "error":
                raise RuntimeError(str((ev.get("error") or {}).get("message"))[:160])
    return first, last, out_tokens, chars, stop


def bench_openai_responses(base, model, key, prompt, timeout):
    payload = {"model": model, "input": prompt, "stream": True}
    headers = {"Authorization": "Bearer " + key}
    first = last = None
    chars = 0
    out_tokens = 0
    stop = None
    with request(base.rstrip("/") + "/responses", payload, headers, timeout) as resp:
        for ev in iter_sse(resp):
            t = ev.get("type", "")
            if t.endswith("output_text.delta"):
                now = time.perf_counter()
                first = first or now
                last = now
                chars += len(ev.get("delta") or "")
            elif t == "response.completed":
                r = ev.get("response") or {}
                u = r.get("usage") or {}
                out_tokens = int(u.get("output_tokens") or 0)
                stop = r.get("status")
            elif t in ("error", "response.failed"):
                raise RuntimeError(str(ev.get("error") or ev.get("response", {}).get("error"))[:160])
    return first, last, out_tokens, chars, stop


def bench_openai_chat(base, model, key, prompt, timeout):
    payload = {"model": model, "stream": True, "messages": [{"role": "user", "content": prompt}],
               "stream_options": {"include_usage": True}}
    headers = {"Authorization": "Bearer " + key}
    first = last = None
    chars = 0
    out_tokens = 0
    stop = None
    with request(base.rstrip("/") + "/chat/completions", payload, headers, timeout) as resp:
        for ev in iter_sse(resp):
            for ch in ev.get("choices") or []:
                d = ch.get("delta") or {}
                txt = d.get("content") or ""
                if txt:
                    now = time.perf_counter()
                    first = first or now
                    last = now
                    chars += len(txt)
                if ch.get("finish_reason"):
                    stop = ch["finish_reason"]
            u = ev.get("usage") or {}
            if u.get("completion_tokens"):
                out_tokens = int(u["completion_tokens"])
    return first, last, out_tokens, chars, stop


def bench_gemini(base, model, key, prompt, timeout):
    url = base.rstrip("/") + "/models/%s:streamGenerateContent?alt=sse" % model
    payload = {"contents": [{"role": "user", "parts": [{"text": prompt}]}]}
    headers = {"x-goog-api-key": key}
    first = last = None
    chars = 0
    out_tokens = 0
    stop = None
    with request(url, payload, headers, timeout) as resp:
        for ev in iter_sse(resp):
            for cand in ev.get("candidates") or []:
                for part in (cand.get("content") or {}).get("parts") or []:
                    txt = part.get("text") or ""
                    if txt:
                        now = time.perf_counter()
                        first = first or now
                        last = now
                        chars += len(txt)
                if cand.get("finishReason"):
                    stop = cand["finishReason"]
            meta = ev.get("usageMetadata") or {}
            if meta.get("candidatesTokenCount"):
                out_tokens = int(meta["candidatesTokenCount"])
    return first, last, out_tokens, chars, stop


RUNNERS = {
    "anthropic-messages": bench_anthropic,
    "openai-responses": bench_openai_responses,
    "openai-completions": bench_openai_chat,
    "google-generative-ai": bench_gemini,
}


def bench_one(channel, provider, model, key, prompt, timeout):
    runner = RUNNERS.get(provider["api"] or "")
    if runner is None:
        raise RuntimeError("unsupported api: %s" % provider["api"])
    started = time.perf_counter()
    first, last, out_tokens, chars, stop = runner(
        provider["baseURL"], model, key, prompt, timeout)
    finished = time.perf_counter()
    if first is None:
        raise RuntimeError("no content tokens (stop=%s)" % stop)

    estimated = False
    if chars > 0 and out_tokens * 6 < chars:
        out_tokens = max(1, round(chars / 4))
        estimated = True
    if out_tokens <= 0:
        out_tokens = max(1, round(chars / 4))
        estimated = True

    total_ms = (finished - started) * 1000.0
    gen_ms = (last - first) * 1000.0
    coarse = gen_ms < 100.0
    # A single SSE chunk (or a burst that lands inside one read) makes the
    # first->last delta window meaningless; fall back to the whole request so the
    # number stays comparable instead of exploding.
    basis_ms = total_ms if coarse else max(gen_ms, 1.0)
    return {
        "channel": channel,
        "model": model,
        "api": provider["api"],
        "ttft_ms": round((first - started) * 1000.0, 1),
        "gen_ms": round(max(gen_ms, 1.0), 1),
        "total_ms": round(total_ms, 1),
        "out_tokens": out_tokens,
        "chars": chars,
        "tps": round(out_tokens / (basis_ms / 1000.0), 1),
        "coarse_stream": coarse,
        "tokens_estimated": estimated,
        "stop": stop,
        "ok": True,
    }


# ---------------------------------------------------------------- main

def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--profile", default="headless")
    ap.add_argument("--channels", default="", help="comma separated provider ids")
    ap.add_argument("--models", default="", help="comma separated model ids")
    ap.add_argument("--limit", type=int, default=0, help="per channel")
    ap.add_argument("--concurrency", type=int, default=1)
    ap.add_argument("--prompt-words", type=int, default=200)
    ap.add_argument("--timeout", type=float, default=240.0)
    ap.add_argument("--json-out", default="")
    args = ap.parse_args()

    providers = parse_providers(dump_profile(args.profile))
    refs = load_refs()
    wanted = [c.strip() for c in args.channels.split(",") if c.strip()]
    only_models = {m.strip() for m in args.models.split(",") if m.strip()}

    jobs, missing = [], []
    for name, p in providers.items():
        if wanted and name not in wanted:
            continue
        key = refs.get(p.get("apiKeyEnv") or "", "") or os.environ.get(p.get("apiKeyEnv") or "", "")
        if not key:
            missing.append("%s (%s)" % (name, p.get("apiKeyEnv")))
            continue
        models = p["models"]
        if only_models:
            models = [m for m in models if m in only_models]
        if args.limit:
            models = models[: args.limit]
        for m in models:
            jobs.append((name, p, m, key))

    if missing:
        print("skipped channels without a key: " + ", ".join(missing), file=sys.stderr)
    if not jobs:
        print("no jobs", file=sys.stderr)
        return 2

    prompt = PROMPT_TMPL % args.prompt_words
    print("profile=%s channels=%d models=%d concurrency=%d"
          % (args.profile, len({j[0] for j in jobs}), len(jobs), args.concurrency), flush=True)
    print("%-24s %-26s %9s %9s %7s %8s  %s"
          % ("channel", "model", "ttft_ms", "gen_ms", "out", "tps", "note"), flush=True)
    print("-" * 100, flush=True)

    results, lock = [], threading.Lock()

    def run(job):
        name, p, model, key = job
        try:
            row = bench_one(name, p, model, key, prompt, args.timeout)
            note = (row.get("stop") or "")
            if row.get("coarse_stream"):
                note = (note + " ~粗粒度流(按总耗时算)").strip()
            if row["tokens_estimated"]:
                note = (note + " ~est").strip()
        except Exception as exc:  # noqa: BLE001
            row = {"channel": name, "model": model, "api": p["api"], "ok": False, "error": str(exc)[:180]}
            note = "ERROR " + str(exc)[:110]
        with lock:
            results.append(row)
            if row["ok"]:
                print("%-24s %-26s %9.0f %9.0f %7d %8.1f  %s"
                      % (name, model, row["ttft_ms"], row["gen_ms"], row["out_tokens"], row["tps"], note), flush=True)
            else:
                print("%-24s %-26s %9s %9s %7s %8s  %s" % (name, model, "-", "-", "-", "-", note), flush=True)

    with ThreadPoolExecutor(max_workers=max(1, args.concurrency)) as pool:
        list(pool.map(run, jobs))

    ok = [r for r in results if r.get("ok")]
    print("-" * 100)
    if ok:
        tps = [r["tps"] for r in ok]
        print("ok=%d fail=%d | tps median=%.1f max=%.1f(%s) min=%.1f(%s)"
              % (len(ok), len(results) - len(ok), statistics.median(tps),
                 max(tps), max(ok, key=lambda r: r["tps"])["model"],
                 min(tps), min(ok, key=lambda r: r["tps"])["model"]))
        print()
        print("per-channel:")
        by_channel = {}
        for r in ok:
            by_channel.setdefault(r["channel"], []).append(r)
        for name, rows in sorted(by_channel.items(), key=lambda kv: -statistics.median([r["tps"] for r in kv[1]])):
            vals = [r["tps"] for r in rows]
            ttfts = [r["ttft_ms"] for r in rows]
            print("  %-24s n=%-2d tps median=%6.1f  max=%6.1f  ttft median=%6.0fms"
                  % (name, len(rows), statistics.median(vals), max(vals), statistics.median(ttfts)))

    out = args.json_out or os.path.join("/tmp", "kiro-bench-all-%s.json" % time.strftime("%Y%m%d-%H%M%S"))
    with open(out, "w", encoding="utf-8") as fh:
        json.dump(sorted(results, key=lambda r: -(r.get("tps") or 0)), fh, ensure_ascii=False, indent=2)
    print("\nraw: " + out)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
