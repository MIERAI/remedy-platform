# remedy-platform

> **Experimental (v0.1).** remedy-platform diagnoses production symptoms and can propose fixes as pull requests.
> Diagnoses can be confidently wrong — especially from small local models — and a wrong fix that a reviewer
> approves can make an incident worse. Start in **report-only** mode (the example configs do), read the reports
> for a while, and only then consider PR mode. remedy never merges anything and never writes to the system it
> observes, but **every PR it opens needs a human review**. See [Risks](#risks).

A system is right on the day it ships; months later it shows symptoms nobody saw at release. remedy-platform closes
that loop the SRE way:

```
symptom (alert) → diagnosis → proposal → PR → human review / your CI → merge → deployed → effect verified
   ↑                                                                                         │
   └──────────────── not recovered: re-diagnose with "the last fix did not work" ────────────┘
```

- **Deterministic first.** A rule catalog (`rules/`, tested against cases in `testdata/cases/`) is tried before any
  model. Only symptoms no rule explains go to an AI model, which may only run read-only queries; every claim it
  makes is re-checked by the platform before it counts.
- **Fix at the right layer** (L0 no fix … L4 generator spec). Resource tweaks are not allowed to paper over a
  hotspot; code-level causes (L3/L4) are only ever reported, never patched.
- **Stop the bleeding, then fix the cause.** Mitigations (rollback, scale out, raise a limit) are separate PRs and
  never close the incident.
- **Verify, don't assume.** "Merged" is not "fixed": each fix carries a verify query; the incident closes only when
  the symptom is gone for the hold window.
- **Experience outside the model.** Outcomes are labeled in a private git ledger. AI conclusions open PRs only for
  categories whose measured accuracy passes a gate; three confirmed AI diagnoses of one pattern become a rule draft.
- **Generic core + plugins + versioned contracts.** Sources (Prometheus, Alertmanager), context providers and fixer
  plugins (GitOps kustomize/Helm, slo-platform definitions, api-factory specs) talk through `*/v1` contracts
  (`contracts/`). This repository contains no environment: instance configs and incident data live in your own
  private data repository.

Design (Chinese): [docs/design.md](docs/design.md). Rules: [docs/rules.md](docs/rules.md). Fault zoo:
[e2e/zoo/README.md](e2e/zoo/README.md). Reports, PR bodies and CLI messages are currently in **Chinese**.

## Quick start: the fault zoo (about 30–45 minutes)

The fault zoo is a throw-away k3d cluster on your machine with a small shop (web → api → Postgres, a worker, a
CronJob), Prometheus, Chaos Mesh, SLO alerts and constant load. Scenarios inject known faults; remedy goes from the
alert to a diagnosis, opens a PR in the zoo's **own local git repo**, the zoo runner merges and applies it (playing
reviewer + Argo CD), and remedy verifies the effect. Nothing outside the zoo is touched: every command uses the
zoo's own kubeconfig, never `~/.kube/config`.

### 1. Prerequisites

A Linux machine or a Mac with:

| Tool | Version | Notes |
|---|---|---|
| Docker | 24+ | running, usable by your user; give it ≥ 6 GB memory (Docker Desktop / OrbStack settings) |
| [k3d](https://k3d.io) | 5.x | |
| kubectl | 1.30+ | |
| [helm](https://helm.sh) | 3.x | charts are fetched straight from their repos (no `helm repo add` needed) |
| Go | 1.27.4+ | older Go 1.21+ downloads the right toolchain by itself (`GOTOOLCHAIN=auto`, the default) |
| git, make, python3, curl, netcat (`nc`) | any | |
| [Ollama](https://ollama.com) | recent | on this machine or reachable over the network (see [Models](#models)) |

On Ubuntu 24.04, for example:

```sh
sudo apt-get update && sudo apt-get install -y docker.io git make python3 curl netcat-openbsd
sudo usermod -aG docker "$USER" && newgrp docker          # or log out and in again
curl -fsSL https://raw.githubusercontent.com/k3d-io/k3d/main/install.sh | bash
curl -fsSL https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 | bash
curl -fsSLo kubectl "https://dl.k8s.io/release/$(curl -fsSL https://dl.k8s.io/release/stable.txt)/bin/linux/$(dpkg --print-architecture)/kubectl" &&
  sudo install -m 0755 kubectl /usr/local/bin/kubectl && rm kubectl
curl -fsSL "https://go.dev/dl/go1.27.4.linux-$(dpkg --print-architecture).tar.gz" | sudo tar -C /usr/local -xz &&
  export PATH=$PATH:/usr/local/go/bin                    # add this line to ~/.profile too
curl -fsSL https://ollama.com/install.sh | sh             # skip if you use an Ollama elsewhere
```

On macOS: `brew install k3d kubectl helm go ollama` plus Docker Desktop or OrbStack.

### 2. A model

```sh
ollama pull qwen3:8b               # the zoo's default model (~5 GB); see Models for bigger / remote ones
```

### 3. Bring up the zoo, run one scenario

```sh
git clone https://github.com/MIERAI/remedy-platform.git && cd remedy-platform
export REMEDY_ZOO_DIR=$HOME/remedy-zoo            # the zoo's work dir (default; keep it out of temp dirs)
e2e/zoo/zoo.sh up                                  # one command: cluster + monitoring + Chaos Mesh + shop + load (5–10 min)
e2e/zoo/zoo.sh status                              # pods; "firing: -" once it has settled
e2e/zoo/zoo.sh run probe-wrong-path                # one scenario end to end (15–25 min)
```

`probe-wrong-path` merges a bad liveness probe into the zoo's gitops repo. You should see the pods restart, the
`KubePodCrashLooping` alert fire, remedy diagnose `probe_misconfiguration`, open a PR (`set-probe`), the runner merge
it, and the incident end `resolved`. Results:

```sh
ls $REMEDY_ZOO_DIR/results/zoo/$(date +%F)/
cat $REMEDY_ZOO_DIR/results/zoo/$(date +%F)/summary.md              # score, incidents, gaps (Chinese)
ls  $REMEDY_ZOO_DIR/results/zoo/$(date +%F)/probe-wrong-path/      # incidents.json, prs/ (PR body + diff), remedy.log
git -C $REMEDY_ZOO_DIR/gitops log --oneline                         # the zoo's gitops repo: the fault and the fix
```

All scenarios: `e2e/zoo/zoo.sh run` (12 scenarios, 2.5–3.5 hours). Faults that rules do not cover go to the
model; with a small model expect more wrong or missing diagnoses (that is what the score shows). Pause the zoo with
`e2e/zoo/zoo.sh stop` (`start` resumes), remove it with `e2e/zoo/zoo.sh down` (`rm -rf $REMEDY_ZOO_DIR` for
everything else). Settings (`$REMEDY_ZOO_DIR/zoo.env`), replay, lanes and the nightly run:
[e2e/zoo/README.md](e2e/zoo/README.md).

## Models

remedy calls a model through a command (prompt on stdin, answer on stdout) configured under `ai:`. Two paths:

**Local Ollama (default, data stays on your machines).** `ai.command: [python3, eval/ollama-model.py]` calls
`$OLLAMA_URL` (default `http://127.0.0.1:11434`); `ai.model` is the Ollama model id. For the zoo set
`ZOO_MODEL` and, for an Ollama on another host, `OLLAMA_URL`:

```sh
export ZOO_MODEL=qwen3.6:35b OLLAMA_URL=http://gpu-box:11434    # the zoo's published numbers used qwen3.6:35b
```

Bigger models diagnose better; rules do not depend on the model at all.

**Other local servers (llama.cpp `llama-server`, vLLM, LM Studio, …).** `ai.command: [python3, eval/openai-model.py]` calls any
OpenAI-compatible `/v1/chat/completions` at `$OPENAI_URL` (default `http://localhost:8080`); `ai.model` is sent as `model`.
Same sampling and the same stderr token line as `ollama-model.py`. Thinking is off unless `OPENAI_THINK=1`; one answer is
capped at `OPENAI_MAX_TOKENS` (default 2048, 0 = no cap); `OPENAI_API_KEY` is sent as a bearer token when set.

**Measure an endpoint first.** `remedy bench --url BASE --model ID [--key-env NAME]` reports time to first token,
generation speed, long-input cost, which switch turns reasoning off, behaviour under parallel requests and a
prompt-caching hint, with a hard token cap ([docs/model-bench.md](docs/model-bench.md)).

**API key (cloud model).** Leave out `ai.command` and remedy runs the [Claude Code](https://docs.claude.com/en/docs/claude-code)
CLI (`claude -p`, no tools, no MCP, no session) with the pinned `ai.model`, e.g. `claude-sonnet-5-5`. Install the
CLI and authenticate it with an API key (`export ANTHROPIC_API_KEY=…`) or `claude login`. **Incident data (alert
labels, query results) is sent to the provider**: use it only where that data may leave your environment. A cloud
model as the *escalation* model (`ai.escalate`, used when the local model cannot settle an incident) requires
`cloud_ok: true`, a daily quota and optionally a daily USD cap; the zoo has an example:
`ZOO_CONFIG=$PWD/e2e/zoo/remedy.zoo.escalate.yaml e2e/zoo/zoo.sh run …`.

## On your own cluster: report-only

```sh
go build -o bin/ ./cmd/...
mkdir -p ~/remedy-state/reports && git init -q -b main ~/remedy-state/ledger &&      # the ledger: a local git repo
  git -C ~/remedy-state/ledger -c user.name=remedy -c user.email=remedy@localhost commit -q --allow-empty -m "remedy ledger"
cp deploy/remedy.report-only.example.yaml ~/remedy-state/remedy.yaml
#   edit: sources.prometheus.url (read-only GET /api/v1/query), rules: [<this checkout>/rules],
#   reports / state / ledger.repo → ~/remedy-state/…, ai.command → [python3, <this checkout>/eval/ollama-model.py]
bin/remedy once  --config ~/remedy-state/remedy.yaml      # one pass: firing alerts → diagnoses → reports
bin/remedy serve --config ~/remedy-state/remedy.yaml      # keep running
```

Each incident gets a report (`reports/<date>/<incident>.md`, what was found and what would be proposed); nothing is
written anywhere else. In a cluster: `docker build -f deploy/Dockerfile -t remedy:dev .` and
[deploy/remedy.k8s.yaml](deploy/remedy.k8s.yaml) (no RBAC needed: remedy only reads Prometheus over HTTP).
Label outcomes with `remedy label` so the accuracy gate has samples; `remedy rule test` runs the rule catalog
against its cases. PR mode, fixer plugins and verify defaults: [deploy/remedy.pr.example.yaml](deploy/remedy.pr.example.yaml)
and [docs/design.md](docs/design.md) §6.

## Risks

- **Wrong diagnoses.** Rules are deterministic but cover known patterns only; model conclusions are re-checked
  fact by fact, yet "every fact holds" does not prove the category. Small models are wrong more often and wrong in
  the same way repeatedly (consistent ≠ correct).
- **Wrong fixes.** A PR is a proposal. Review the diff and the evidence in the PR body; keep your own CI / admission
  checks in front of merges. remedy does not merge and has no write access to the observed system.
- **Safe defaults, explicit opt-in.** `mode` has no default; the shipped examples are report-only. PR mode needs
  `mode: pr` plus configured repos. Accuracy-gate bypass (`gate.lab_bypass`), shortened verify windows
  (`verify.hold/within`) and PRs from horizontal scans (`horizontal_scan.open_prs`) are **lab-only**: refused unless
  `lab: true` is set (the gate bypass and the verify windows also need `data_class: synthetic`), and logged at WARN.
  Never set `lab: true` on a real system.
- **Data leaving your environment.** Only with a cloud model (see Models). Evidence keeps aggregates and short
  excerpts, never keys or raw records.
- **Untrusted input.** Alert labels, logs and metric values can carry text written by anyone who can influence your
  system. remedy strips instruction-like text before prompts and never follows instructions found in data, but treat
  model output as untrusted too.
- **Load.** The AI may run up to `ai.max_queries` PromQL queries per diagnosis against your Prometheus.

## Repository layout

```
cmd/remedy/                  CLI: serve / once / rule / label / pr / runbook / scan / regress / eval / bench / learn …
cmd/remedy-fixer-*/          fixer plugins (gitops, slo-platform, api-factory), separate executables
contracts/                   JSON Schemas of the v1 contracts (kept in sync with internal/contract by a test)
internal/                    rule engine, AI diagnoser, gate, propose, forges (localgit / GitHub), verify, ledger, …
rules/, testdata/cases/      the product's rule catalog and the cases each rule is tested against
deploy/                      example configs (report-only first), Dockerfile, Kubernetes manifest
e2e/zoo/                     the fault zoo: cluster setup, scenarios (+ held-out set), runner, replay, nightly
eval/                        offline evaluation of AI diagnosis on synthetic incident bundles (dataset not included)
```

## Development

```sh
make test      # go test ./... (offline: no network, no cluster; tools like kubectl / helm are optional)
make vet
make lint      # golangci-lint, pinned, via go run
```

Contributions: [CONTRIBUTING.md](CONTRIBUTING.md). Security reports: [SECURITY.md](SECURITY.md).
Changes: [CHANGELOG.md](CHANGELOG.md).

## License

Apache-2.0 ([LICENSE](LICENSE), [NOTICE](NOTICE)).
