#!/usr/bin/env python3
"""Model command for `remedy eval --model-cmd`: prompt on stdin, answer on stdout.

Calls an Ollama /api/chat endpoint (OLLAMA_URL, default http://localhost:11434).
Usage: ollama-model.py --model qwen3.6:35b [--system TEXT]
Env: OLLAMA_THINK=1 to enable thinking (default off), OLLAMA_NUM_CTX (default 32768).
"""
import argparse, json, os, sys, urllib.request

ap = argparse.ArgumentParser()
ap.add_argument("--model", required=True)
ap.add_argument("--system", default="")
a = ap.parse_args()
msgs = []
if a.system:
    msgs.append({"role": "system", "content": a.system})
msgs.append({"role": "user", "content": sys.stdin.read()})
body = {
    "model": a.model, "messages": msgs, "stream": False,
    "think": os.environ.get("OLLAMA_THINK") == "1",
    "options": {"num_ctx": int(os.environ.get("OLLAMA_NUM_CTX", "32768")), "temperature": 0.2},
}
url = os.environ.get("OLLAMA_URL", "http://localhost:11434").rstrip("/") + "/api/chat"
req = urllib.request.Request(url, json.dumps(body).encode(), {"Content-Type": "application/json"})
with urllib.request.urlopen(req, timeout=1800) as r:
    resp = json.load(r)
sys.stdout.write(resp["message"]["content"])
ev = resp.get("eval_count", 0); pe = resp.get("prompt_eval_count", 0)
sys.stderr.write(f"tokens prompt={pe} out={ev} secs={resp.get('total_duration',0)/1e9:.1f}\n")
