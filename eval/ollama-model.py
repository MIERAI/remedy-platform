#!/usr/bin/env python3
"""Model command for `remedy eval --model-cmd`: prompt on stdin, answer on stdout.

Calls an Ollama /api/chat endpoint (OLLAMA_URL, default http://localhost:11434).
Usage: ollama-model.py --model qwen3.6:35b [--system TEXT]
Env: OLLAMA_THINK=1 to enable thinking (default off), OLLAMA_NUM_CTX (default 32768),
OLLAMA_SEED / OLLAMA_TEMPERATURE: A/B only (default: no seed, temperature 0.2 — unchanged). With a seed and
temperature 0 the same backend can answer the same prompt identically (to be verified per backend), so two versions
that send the same input get the same answer.
OLLAMA_NUM_PREDICT: the most tokens one answer may generate (default 2048; 0 = no cap). Without a cap a model that
loops keeps generating until the context is full (seen: 11k-21k tokens, 5-10 minutes for one call); a capped answer
is cut ("truncated" on stderr) and the diagnoser treats it like any malformed reply.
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
if os.environ.get("OLLAMA_TEMPERATURE", "") != "":
    body["options"]["temperature"] = float(os.environ["OLLAMA_TEMPERATURE"])
if os.environ.get("OLLAMA_SEED", "") != "":
    body["options"]["seed"] = int(os.environ["OLLAMA_SEED"])
num_predict = int(os.environ.get("OLLAMA_NUM_PREDICT", "2048"))
if num_predict > 0:
    body["options"]["num_predict"] = num_predict
url = os.environ.get("OLLAMA_URL", "http://localhost:11434").rstrip("/") + "/api/chat"
req = urllib.request.Request(url, json.dumps(body).encode(), {"Content-Type": "application/json"})
with urllib.request.urlopen(req, timeout=1800) as r:
    resp = json.load(r)
sys.stdout.write(resp["message"]["content"])
ev = resp.get("eval_count", 0); pe = resp.get("prompt_eval_count", 0)
trunc = " truncated" if resp.get("done_reason") == "length" else ""
sys.stderr.write(f"tokens prompt={pe} out={ev} secs={resp.get('total_duration',0)/1e9:.1f}{trunc}\n")
