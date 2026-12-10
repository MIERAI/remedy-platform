#!/usr/bin/env python3
"""Model command for `remedy eval --model-cmd` / `ai.command`: prompt on stdin, answer on stdout.

Calls an OpenAI-compatible /v1/chat/completions endpoint: llama.cpp's llama-server, vLLM, LM Studio, ... The twin of
ollama-model.py (same arguments, same sampling, same "tokens prompt=N out=M secs=S [truncated]" line on stderr).
Usage: openai-model.py --model NAME [--system TEXT]
Env: OPENAI_URL (base URL, default http://localhost:8080), OPENAI_API_KEY (sent as a bearer token when set; never printed),
OPENAI_THINK=1 to enable thinking (default off: sends chat_template_kwargs.enable_thinking=false; a server started with
llama.cpp's --reasoning off ignores it), OPENAI_MAX_TOKENS: the most tokens one answer may generate (default 2048;
0 = no cap), OPENAI_TEMPERATURE (default 0.2, as ollama-model.py). A reasoning_content field in the reply is ignored.
"""
import argparse, json, os, sys, time, urllib.request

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
    "temperature": float(os.environ.get("OPENAI_TEMPERATURE", "0.2")),
    "chat_template_kwargs": {"enable_thinking": os.environ.get("OPENAI_THINK") == "1"},
}
max_tokens = int(os.environ.get("OPENAI_MAX_TOKENS", "2048"))
if max_tokens > 0:
    body["max_tokens"] = max_tokens
headers = {"Content-Type": "application/json"}
if os.environ.get("OPENAI_API_KEY"):
    headers["Authorization"] = "Bearer " + os.environ["OPENAI_API_KEY"]
url = os.environ.get("OPENAI_URL", "http://localhost:8080").rstrip("/") + "/v1/chat/completions"
req = urllib.request.Request(url, json.dumps(body).encode(), headers)
t0 = time.time()
with urllib.request.urlopen(req, timeout=1800) as r:
    resp = json.load(r)
choice = resp["choices"][0]
sys.stdout.write(choice["message"].get("content") or "")
usage = resp.get("usage", {})
trunc = " truncated" if choice.get("finish_reason") == "length" else ""
sys.stderr.write(f"tokens prompt={usage.get('prompt_tokens', 0)} out={usage.get('completion_tokens', 0)} secs={time.time() - t0:.1f}{trunc}\n")
