# `remedy bench`: measure a model endpoint

One command for the questions that come up whenever a model endpoint is picked or changed: how fast is the first
token, how fast does it generate, what do long inputs cost, can reasoning be switched off, how does it behave under a
few parallel requests, does it cache prompts. It works against any OpenAI-compatible `/chat/completions` endpoint
(llama.cpp `llama-server`, vLLM, LM Studio, a cloud provider). Code: `eval/modelbench`, CLI: `cmd/remedy/bench.go`.

```sh
export MY_API_KEY=...                       # the key lives in the environment only
remedy bench --url https://host/v1 --model MODEL --key-env MY_API_KEY --out ./bench-results
remedy bench --url http://localhost:8080 --model local --long 2000,8000,32000   # no auth
```

`--url` is the base: with a version segment (`.../v1`) `/chat/completions` is appended, otherwise
`/v1/chat/completions`. **The key is never passed on the command line**: `--key-env` takes the *name* of an environment
variable (a value that is not a plain variable name is refused). The key is sent only as a bearer token and is
removed from error text; it is not in the Markdown or the JSON, and the printed endpoint has no credentials or query.

## What is measured

All calls are streaming (`stream_options.include_usage`).

1. **Speed.** A short prompt asking for a long answer (`--gen-tokens`, default 256) and long inputs of synthetic
   log-like text (`--long`, default 2000,8000,20000 tokens; sizes are approximate and calibrated on the fly, the table
   reports the real `prompt_tokens`). Each is repeated `--repeats` times (default 3); cells are median (min–max).
   Time to first token (TTFT) is to the first reasoning or content delta. Generation tokens/s is the completion
   tokens (from `usage`; if the server sends none, counted stream chunks, flagged in the table) over the time after the
   first token; it is not reported for answers under 8 tokens. Prefill tokens/s is prompt tokens over TTFT, for
   prompts of at least 500 tokens. Every request carries a unique prefix so a cache does not flatter the numbers.
2. **Can thinking be turned off.** A baseline request, then one per known switch: `reasoning_effort=none`,
   `enable_thinking=false`, `chat_template_kwargs.enable_thinking=false`, `thinking.type=disabled`. A switch is
   `off` when the reply has zero reasoning: `usage.completion_tokens_details.reasoning_tokens` is 0 and no
   reasoning field (`reasoning_content` / `reasoning`) or inline `<think>` was streamed; `still-thinks` when
   reasoning remains (the server ignored the switch); `rejected` on an HTTP error. If the baseline already shows no
   reasoning there is nothing to turn off and the probe stops. Server start-up flags such as `--reasoning off` cannot
   be probed over HTTP and are skipped. With `--thinking auto` (default) the remaining measurements use the first
   working switch, and the report says so; `--thinking default` sends no switch.
3. **Concurrency.** 1, 2, 4, 8 parallel short requests (`--concurrency`, at most 32 per level). Reports status codes
   (429 / 5xx), `Retry-After` and latency growth against one request. The probe stops escalating after the first level
   that saw 429 or a 5xx.
4. **Prompt-caching hint.** The same long request twice (`--cache-tokens`, default 8000; 0 skips). `likely` when
   the second TTFT is under 60 % of the first or `usage.prompt_tokens_details.cached_tokens` is reported; it is a hint,
   not proof.

`--skip speed,long,think,conc,cache` leaves parts out.

## Cost control

`--max-tokens` (default 200000, input plus output) and `--max-requests` (default 60) are hard caps over the whole
run: each request reserves its estimated tokens before it is sent and is refused if the cap would be crossed;
refused measurements are marked skipped and the report says a cap was reached. The total is printed at the end
(stderr and the report). With the defaults one run is roughly 80k tokens at `--repeats 2` and 120k at 3.

## Output

Markdown (stdout, or `<out>/bench-<time>.md`) and JSON (`--json` for stdout, or `<out>/bench-<time>.json`). Reports
describe a point in time on one network path; repeat before drawing conclusions from small differences.
