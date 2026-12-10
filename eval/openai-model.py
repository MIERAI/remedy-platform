#!/usr/bin/env python3
"""Model command for `remedy eval --model-cmd` / `ai.command`: prompt on stdin, answer on stdout.

Calls an OpenAI-compatible /v1/chat/completions endpoint: llama.cpp's llama-server, vLLM, LM Studio, ... The twin of
ollama-model.py (same arguments, same sampling, same "tokens prompt=N out=M secs=S [truncated]" line on stderr).
Usage: openai-model.py --model NAME [--system TEXT]
Env: OPENAI_URL (base URL, default http://localhost:8080), OPENAI_API_KEY (sent as a bearer token when set; never printed),
OPENAI_THINK=1 to enable thinking (default off: sends chat_template_kwargs.enable_thinking=false; a server started with
llama.cpp's --reasoning off ignores it), OPENAI_MAX_TOKENS: the most tokens one answer may generate (default 2048;
0 = no cap), OPENAI_TEMPERATURE (default 0.2, as ollama-model.py). A reasoning_content field in the reply is ignored.
OPENAI_REASONING_EFFORT (unset = not sent): sent as "reasoning_effort" (e.g. none / low / high) for hosted APIs that reason by
default. OPENAI_RETRIES (default 5): a 429, a 5xx or a connection error is retried with exponential backoff (honours Retry-After,
2s, 4s, 8s ... capped at 60s); the number of retries is added to the stderr line (" retries=N") when it is not 0.
"""
import argparse, json, os, sys, time, urllib.error, urllib.request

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
if os.environ.get("OPENAI_REASONING_EFFORT"):
    body["reasoning_effort"] = os.environ["OPENAI_REASONING_EFFORT"]
if os.environ.get("OPENAI_API_KEY"):
    headers["Authorization"] = "Bearer " + os.environ["OPENAI_API_KEY"]
url = os.environ.get("OPENAI_URL", "http://localhost:8080").rstrip("/") + "/v1/chat/completions"
req = urllib.request.Request(url, json.dumps(body).encode(), headers)
t0 = time.time()
retries, max_retries = 0, int(os.environ.get("OPENAI_RETRIES", "5"))
while True:
    try:
        with urllib.request.urlopen(req, timeout=1800) as r:
            resp = json.load(r)
        break
    except (urllib.error.HTTPError, urllib.error.URLError, ConnectionError, TimeoutError) as e:
        code = getattr(e, "code", None)
        if (code is not None and code != 429 and code < 500) or retries >= max_retries:
            raise   # a 4xx other than 429 is the caller's bug; out of retries is an outage: exit non-zero, the stderr says which
        wait = min(60, 2 ** (retries + 1))
        try:
            wait = min(120, max(wait, float(e.headers.get("Retry-After", 0))))
        except Exception:
            pass
        retries += 1
        sys.stderr.write(f"retry {retries}/{max_retries} after {code or type(e).__name__}, waiting {wait:.0f}s\n")
        time.sleep(wait)
choice = resp["choices"][0]
sys.stdout.write(choice["message"].get("content") or "")
usage = resp.get("usage", {})
trunc = " truncated" if choice.get("finish_reason") == "length" else ""
sys.stderr.write(f"tokens prompt={usage.get('prompt_tokens', 0)} out={usage.get('completion_tokens', 0)} secs={time.time() - t0:.1f}{trunc}{f' retries={retries}' if retries else ''}\n")
